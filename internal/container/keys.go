package container

import (
	"context"
	"fmt"
	"path"
	"runtime"
	"strings"
	"time"

	goversion "github.com/hashicorp/go-version"

	"github.com/payram/payram-updater/internal/dockerexec"
)

// BundledDatabase reports whether host names the PostgreSQL inside the PayRam
// container rather than an external database: trimmed and lowercased, it is
// empty, localhost, 127.0.0.1 or ::1. It is the same rule as payram-core's
// keyfiles.BundledDatabase, which decides whether PayRam 3.14+ owns the
// database login (keys/db.password); the updater must agree with it, or it
// asks for POSTGRES_* settings that a bundled database no longer has.
func BundledDatabase(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "", "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// DatabaseLoginAdvice says what to check when the updater cannot log in to
// PayRam's database at host. For the bundled database the container's
// POSTGRES_PASSWORD is not the fix on v3.14 and later: PayRam sets that login
// itself (keys/db.password) and the updater logs in as the postgres user
// inside the container. The POSTGRES_* advice is for external databases only.
func DatabaseLoginAdvice(host, containerName string) string {
	if BundledDatabase(host) {
		return fmt.Sprintf("This is PayRam's bundled database. On v3.14 and later PayRam sets its login itself (keys/db.password) and the updater logs in as the postgres user inside the container, so the container's POSTGRES_PASSWORD is not the fix. Check that PayRam and its database are running (docker logs %s) and retry", containerName)
	}
	return "This is an external database: check that it is running and reachable from this server, and that the container's POSTGRES_* settings are right"
}

// From v3.14 PayRam keeps its install key (the AES key that seals hot-wallet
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
	// SignedPayoutsLogName is core's append-only record of the payouts it has
	// signed, kept in the keys folder and owned by the signing user. It is the
	// replay ledger: an older copy would let a payout be signed twice, so no
	// restore ever overwrites it.
	SignedPayoutsLogName = "signed-payouts.log"
	// SignedPayoutsSizeName is core's record of the ledger's length, the floor
	// that catches a truncated or swapped ledger. It belongs with the ledger:
	// the two are never rolled back, or restored, apart.
	SignedPayoutsSizeName = "signed-payouts.size"
	// InstallKeyEnv is the variable that carried the install key up to v3.12.
	InstallKeyEnv = "AES_KEY"

	// KeysInFileVersion is the first version that keeps its keys in files: the
	// security release. 3.13.x is the Smart Bridge hotfix, released from 3.12;
	// it has none of it (the install key stays in AES_KEY, the database login
	// is the old one, there is no prepare-rollback), so it is below this line.
	// This is the one place the number is written.
	KeysInFileVersion = "3.14.0"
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
	return mountHolding(state.Mounts, dir) != nil
}

// mountHolding is the mount a container path lies in (the deepest one when
// mounts nest), nil when it is in the container's own writable layer.
func mountHolding(mounts []Mount, p string) *Mount {
	p = path.Clean(p)
	var found *Mount
	for i, mount := range mounts {
		dest := path.Clean(mount.Destination)
		if mount.Destination == "" || dest == "/" {
			continue
		}
		if p == dest || strings.HasPrefix(p, dest+"/") {
			if found == nil || len(dest) > len(path.Clean(found.Destination)) {
				found = &mounts[i]
			}
		}
	}
	return found
}

// HostPath is where a container path is on the host, through the mount it
// lies in. false when it is in no mount, or the mount has no host path.
func HostPath(mounts []Mount, p string) (string, bool) {
	mount := mountHolding(mounts, p)
	if mount == nil || mount.Source == "" {
		return "", false
	}
	source := mount.Source
	if runtime.GOOS == "darwin" {
		// Docker Desktop may name the folder as its virtual machine sees it.
		source = strings.TrimPrefix(source, "/host_mnt")
	}
	rest := strings.TrimPrefix(path.Clean(p), path.Clean(mount.Destination))
	return path.Join(source, rest), true
}

// keysExecTimeout bounds each command run in the container to look at its keys.
const keysExecTimeout = 15 * time.Second

// execIn runs a command in the container with the updater's one docker-exec
// runner (dockerexec.Runner). Its output may hold the install key: it is
// returned to the caller and never logged (the command line is, and carries
// only a path).
func (i *Inspector) execIn(ctx context.Context, state *RuntimeState, argv ...string) (dockerexec.ExecResult, error) {
	ctx, cancel := context.WithTimeout(ctx, keysExecTimeout)
	defer cancel()
	runner := &dockerexec.Runner{DockerBin: i.dockerBin, Logger: i.logger}
	return runner.Exec(ctx, ContainerName(state.Name), argv...)
}

// InstallKeyFileHeld reports whether the running container holds its install
// key in a file: its keys folder is on a persistent mount, the startup
// script's marker exists in it (`docker exec <name> test -f <marker>`) and
// install.key is not empty (`test -s`). The answer comes from the running
// container itself, never from its version. Any doubt (not running, no
// marker, an empty or missing key file, docker failing) is false. The key
// file is part of the proof because a marker can outlive its key (the
// container was rolled back, its keys folder cleaned): dropping AES_KEY on a
// stale marker would start the next container with no key at all.
func (i *Inspector) InstallKeyFileHeld(ctx context.Context, state *RuntimeState) bool {
	if !KeysOnMount(state, KeysDir(state.Env)) {
		i.logger.Printf("Install key: the keys folder %s is not on a mount of %s; the key stays in the environment", KeysDir(state.Env), ContainerName(state.Name))
		return false
	}
	for _, check := range []struct{ flag, path, missing string }{
		{"-f", InstallKeyMarkerPath(state.Env), "no marker file in the running container"},
		{"-s", InstallKeyPath(state.Env), "the install key file is missing or empty"},
	} {
		result, err := i.execIn(ctx, state, "test", check.flag, check.path)
		if err != nil || result.ExitCode != 0 {
			i.logger.Printf("Install key: %s; the key stays in the environment", check.missing)
			return false
		}
	}
	return true
}

// CheckInstallKeyInFile sets state.InstallKeyInFile for a container about to
// be replaced by one running targetTag: true only when the target is known
// to be v3.14 or later (the first release that reads the key from the file)
// and InstallKeyFileHeld says the key is in the file. A target that is no
// release number (develop, sha-abc123) or is older keeps the key in the
// environment, as every release before v3.14 needs: an update from v3.12
// must still start, and so must a rollback.
func (i *Inspector) CheckInstallKeyInFile(ctx context.Context, state *RuntimeState, targetTag string) {
	state.InstallKeyInFile = false
	if below, known := BelowKeysInFileVersion(targetTag); !known || below {
		i.logger.Printf("Install key: %q is not known to read its key from a file; the key stays in the environment", targetTag)
		return
	}
	if !i.InstallKeyFileHeld(ctx, state) {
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
	result, err := i.execIn(ctx, state, "cat", InstallKeyPath(state.Env))
	if err != nil || result.ExitCode != 0 {
		return "", fmt.Errorf("could not read the install key file %s in %s", InstallKeyPath(state.Env), ContainerName(state.Name))
	}
	key := strings.TrimSpace(string(result.Stdout))
	if key == "" {
		return "", fmt.Errorf("the install key file %s in %s is empty", InstallKeyPath(state.Env), ContainerName(state.Name))
	}
	return key, nil
}

// SigningPrograms are the supervisord programs that sign or broadcast
// transactions with the keys in the keys folder. They must not run while the
// folder's files are replaced.
var SigningPrograms = []string{
	"account-processor",
	"erc20-sweep-approval-processor",
	"broadcast-scw-deposit-wallet-processor",
}

// SealedMarkNames are the files PayRam writes in the keys folder once v3.14 has
// converted a database: with them there it refuses every older secret. They
// must go when that database is an older one again.
var SealedMarkNames = []string{".cutover-done", ".payouts-sealed", ".power-sealed"}

// PayoutLedgerFiles are the files of the replay ledger, one unit: the log and
// its length record.
var PayoutLedgerFiles = []string{SignedPayoutsLogName, SignedPayoutsSizeName}

// SignedPayoutsLogPath is the replay ledger's file.
func SignedPayoutsLogPath(env []string) string {
	return path.Join(KeysDir(env), SignedPayoutsLogName)
}

// VersionLabel is the image label that says which release an image is.
const VersionLabel = "org.opencontainers.image.version"

// ParseRelease reads a release number: three numeric parts, an optional leading
// v, and any pre-release or architecture suffix ignored (3.14.0-rc1 and
// 3.12.0-arm64 read as 3.14.0 and 3.12.0). It is false for anything else
// (latest, develop, sha-abc123, a date, 3.14).
func ParseRelease(version string) (*goversion.Version, bool) {
	core := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core = core[:i]
	}
	if strings.Count(core, ".") != 2 {
		return nil, false
	}
	parsed, err := goversion.NewVersion(core)
	if err != nil {
		return nil, false
	}
	return parsed, true
}

// ReleaseVersion says which release an image is: the one rule every decision
// about a version uses. The image's version label comes first, then its tag,
// then each fallback (the version the job recorded); the first that reads as a
// release number wins. "" when none does.
func ReleaseVersion(labels map[string]string, tag string, fallbacks ...string) string {
	candidates := append([]string{labels[VersionLabel], tag}, fallbacks...)
	for _, candidate := range candidates {
		if _, ok := ParseRelease(candidate); ok {
			return strings.TrimSpace(candidate)
		}
	}
	return ""
}

// BelowKeysInFileVersion reports whether a version is an older release than
// KeysInFileVersion. known is false for one that is no release number
// (see ParseRelease).
func BelowKeysInFileVersion(version string) (below, known bool) {
	parsed, ok := ParseRelease(version)
	if !ok {
		return false, false
	}
	want, _ := ParseRelease(KeysInFileVersion)
	return parsed.LessThan(want), true
}

// MustPrepareRollback reports whether going back from the version running to
// an older one needs `payram prepare-rollback` first: the one running is a
// known release that keeps its keys in files, and the older one is not known
// to. An older version that cannot be told (an image with no label and a tag
// that is no number) counts as old, as in the installer, so a "latest" image
// never skips the command. A running version that cannot be told is not judged.
func MustPrepareRollback(currentVersion, olderVersion string) bool {
	currentBelow, currentKnown := BelowKeysInFileVersion(currentVersion)
	if !currentKnown || currentBelow {
		return false
	}
	olderBelow, olderKnown := BelowKeysInFileVersion(olderVersion)
	return !olderKnown || olderBelow
}

// RollsBackPastKeysInFile is the strict form of MustPrepareRollback, for
// recognising a rollback from a job's record: both versions must be known
// release numbers, anything else is never judged.
func RollsBackPastKeysInFile(currentVersion, targetVersion string) bool {
	currentBelow, currentKnown := BelowKeysInFileVersion(currentVersion)
	targetBelow, targetKnown := BelowKeysInFileVersion(targetVersion)
	return currentKnown && targetKnown && !currentBelow && targetBelow
}
