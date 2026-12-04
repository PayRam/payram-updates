package container

import (
	"context"
	"fmt"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// From v3.13 PayRam keeps its install key (the AES key that seals hot-wallet
// keys and API keys) in a file in a keys folder under its data directory,
// not in the container's environment, where `docker inspect` and every
// process would show it. The updater has to know this in three places: it
// must not copy the key back into the environment of a container it creates
// from such a container, it must back the keys folder up, and it must put
// the key back in the environment when it rolls back to a version that still
// reads it from there.
const (
	// DataDirEnv names the environment variable that moves PayRam's data
	// directory (payram-core: constants.PAYRAM_DATA_DIR_ENV).
	DataDirEnv = "PAYRAM_DATA_DIR"
	// DefaultDataDir is the data directory inside the container when
	// DataDirEnv is not set.
	DefaultDataDir = "/root/payram"
	// KeysFolderName is the keys folder's name inside the data directory.
	KeysFolderName = "keys"
	// InstallKeyFileName holds the install key, the same value and format
	// the AES_KEY variable had.
	InstallKeyFileName = "install.key"
	// InstallKeyMarkerName is an empty file the container's startup script
	// writes once the install key is safely in InstallKeyFileName. Only
	// when it exists may a container be created without AES_KEY.
	InstallKeyMarkerName = ".install-key-in-file"
	// InstallKeyEnv is the variable that carried the install key up to v3.12.
	InstallKeyEnv = "AES_KEY"

	// KeysInFileVersion is the first version that keeps its keys in files.
	KeysInFileVersion = "3.13.0"
)

// EnvValue returns the value of key in a KEY=VALUE list, or "".
func EnvValue(env []string, key string) string {
	for _, pair := range env {
		if k, v, ok := strings.Cut(pair, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// DataDir is PayRam's data directory inside a container with this environment.
func DataDir(env []string) string {
	if dir := EnvValue(env, DataDirEnv); dir != "" {
		return path.Clean(dir)
	}
	return DefaultDataDir
}

// KeysDir is the keys folder inside a container with this environment.
func KeysDir(env []string) string { return path.Join(DataDir(env), KeysFolderName) }

// InstallKeyMarkerPath is where the container's startup script leaves the marker.
func InstallKeyMarkerPath(env []string) string {
	return path.Join(KeysDir(env), InstallKeyMarkerName)
}

// InstallKeyPath is the install key's file.
func InstallKeyPath(env []string) string { return path.Join(KeysDir(env), InstallKeyFileName) }

// KeysOnMount reports whether dir lies inside one of the container's mounts,
// that is, whether what is written there survives the container being
// replaced. A keys folder in the container's own writable layer would be
// gone with the old container, so the key must keep travelling in the
// environment then.
func KeysOnMount(state *RuntimeState, dir string) bool {
	dir = path.Clean(dir)
	for _, mount := range state.Mounts {
		dest := path.Clean(mount.Destination)
		if mount.Destination == "" || dest == "/" {
			continue
		}
		if dir == dest || strings.HasPrefix(dir, dest+"/") {
			return true
		}
	}
	return false
}

// CheckInstallKeyInFile sets state.InstallKeyInFile: true only when the
// container is running, its keys folder is on a persistent mount and the
// startup script's marker file exists inside it (`docker exec <name> test -f
// <marker>`, so the answer comes from the running container itself, never
// from its version). Any doubt (not running, no marker, docker failing)
// leaves it false, which keeps the key in the environment, the behaviour of
// every release before v3.13: an update from v3.12 must still start.
func (i *Inspector) CheckInstallKeyInFile(ctx context.Context, state *RuntimeState) {
	state.InstallKeyInFile = false
	if !KeysOnMount(state, KeysDir(state.Env)) {
		i.logger.Printf("Install key: the keys folder %s is not on a mount of %s; the key stays in the environment", KeysDir(state.Env), ContainerName(state.Name))
		return
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := exec.CommandContext(cmdCtx, i.dockerBin, "exec", ContainerName(state.Name), "test", "-f", InstallKeyMarkerPath(state.Env)).Run()
	if err != nil {
		i.logger.Printf("Install key: no marker file in the running container; the key stays in the environment")
		return
	}
	state.InstallKeyInFile = true
	i.logger.Printf("Install key: %s keeps it in a file; it is not passed to the new container's environment", ContainerName(state.Name))
}

// ReadInstallKey reads the install key from the running container's key
// file, for a rollback to a version that reads it from the environment. The
// value goes straight into the caller's hands: it is never logged, and the
// error never contains it.
func (i *Inspector) ReadInstallKey(ctx context.Context, state *RuntimeState) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, i.dockerBin, "exec", ContainerName(state.Name), "cat", InstallKeyPath(state.Env)).Output()
	if err != nil {
		return "", fmt.Errorf("could not read the install key file %s in %s", InstallKeyPath(state.Env), ContainerName(state.Name))
	}
	key := strings.TrimSpace(string(out))
	if key == "" {
		return "", fmt.Errorf("the install key file %s in %s is empty", InstallKeyPath(state.Env), ContainerName(state.Name))
	}
	return key, nil
}

var leadingVersion = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)

// BelowKeysInFileVersion reports whether an image tag is an older release
// than KeysInFileVersion. known is false for a tag that is no release number
// (develop, sha-abc123): such a tag is never judged. A pre-release or
// architecture suffix is ignored, so 3.13.0-rc1 and 3.12.0-arm64 compare as
// 3.13.0 and 3.12.0.
func BelowKeysInFileVersion(tag string) (below, known bool) {
	m := leadingVersion.FindStringSubmatch(tag)
	if m == nil {
		return false, false
	}
	want := leadingVersion.FindStringSubmatch(KeysInFileVersion)
	for n := 1; n <= 3; n++ {
		got, _ := strconv.Atoi(m[n])
		min, _ := strconv.Atoi(want[n])
		if got != min {
			return got < min, true
		}
	}
	return false, true
}

// RollsBackPastKeysInFile reports whether going from the version running
// (currentTag) to targetTag leaves the release line that keeps its keys in
// files and talks to a password-protected database, for one that does not.
// Both tags must be known release numbers; anything else is never judged.
func RollsBackPastKeysInFile(currentTag, targetTag string) bool {
	currentBelow, currentKnown := BelowKeysInFileVersion(currentTag)
	targetBelow, targetKnown := BelowKeysInFileVersion(targetTag)
	return currentKnown && targetKnown && !currentBelow && targetBelow
}
