package dbexec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/payram/payram-updater/internal/container"
)

// HostDatabaseCAFile is where, on this host, the CA certificate is that the
// PayRam container verifies its external database with (container.DatabaseCAPath,
// found through the container's mounts: the data folder is a bind mount), so
// the updater's pg_dump, psql and pg_restore check the server the same way.
// "" when the container has none; an error when docker cannot be asked or the
// container names a certificate the host cannot reach (a backup would then not
// check the server the way PayRam does). Works on a stopped container too.
func HostDatabaseCAFile(ctx context.Context, executor CommandExecutor, dockerBin, containerName string) (string, error) {
	if dockerBin == "" {
		dockerBin = "docker"
	}
	out, err := executor.Execute(ctx, dockerBin, []string{"inspect", "--format", "{{json .Config.Env}}\n{{json .Mounts}}", containerName}, nil)
	if err != nil {
		return "", fmt.Errorf("inspect %s for its database CA certificate: %w: %s", containerName, err, TruncateOutput(out))
	}
	envJSON, mountsJSON, ok := bytes.Cut(bytes.TrimSpace(out), []byte("\n"))
	if !ok {
		return "", fmt.Errorf("inspect %s: unexpected output", containerName)
	}
	var env []string
	if err := json.Unmarshal(envJSON, &env); err != nil {
		return "", fmt.Errorf("parse the environment of %s: %w", containerName, err)
	}
	mounts, err := container.ParseMounts(mountsJSON)
	if err != nil {
		return "", err
	}
	if container.EnvValue(env, "PGSSLROOTCERT") == "system" {
		return "", nil // the system's CAs: HostClientEnv names this host's bundle
	}
	inContainer := container.DatabaseCAPath(env)
	explicit := container.EnvValue(env, "PGSSLROOTCERT") != ""
	hostPath, onMount := container.HostPath(mounts, inContainer)
	if !onMount {
		if explicit {
			return "", fmt.Errorf("%s sets PGSSLROOTCERT=%s, which is not in a folder shared with this host; put the certificate in the data folder (%s)", containerName, inContainer, container.DatabaseCAFileName)
		}
		return "", nil
	}
	// PayRam ignores a linked tls folder, a link and a hard link (startup.sh
	// refuses them), so the backup must not verify with what PayRam does not use.
	if !explicit {
		if dir, err := os.Lstat(filepath.Dir(hostPath)); err == nil && !dir.IsDir() {
			return "", fmt.Errorf("the database CA certificate's folder %s is not a folder (a link?)", filepath.Dir(hostPath))
		}
	}
	info, err := os.Lstat(hostPath)
	switch {
	case os.IsNotExist(err) && !explicit:
		return "", nil
	case err != nil:
		return "", fmt.Errorf("the database CA certificate %s: %w", hostPath, err)
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("the database CA certificate %s is not a regular file (a link?)", hostPath)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return "", fmt.Errorf("the database CA certificate %s has more than one name (a hard link); copy the certificate itself there", hostPath)
	}
	return hostPath, nil
}
