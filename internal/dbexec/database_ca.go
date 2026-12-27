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

// sslModeVerifies reports whether a libpq sslmode encrypts and can check the
// server against a CA file (require does, verify-ca with the file, when there
// is one). Under disable, allow and prefer PayRam never verifies, and libpq
// would verify against a file and fall back to plain text on a mismatch, so
// no trust root is given then.
func sslModeVerifies(mode string) bool {
	switch mode {
	case "require", "verify-ca", "verify-full":
		return true
	}
	return false
}

// ResolveHostSSLRootCert is the CA certificate the host's PostgreSQL tools
// check an external database with, the one PayRam uses (HostDatabaseCAFile),
// or "" for none. A PGSSLROOTCERT the operator gave the updater (its
// updater.env: the installer writes one there for every updater version)
// wins, and HostClientEnv passes that. A note, when there is one, says why a
// certificate PayRam would use cannot be used here; the backup then goes on,
// as PayRam does, rather than stopping every update.
func ResolveHostSSLRootCert(ctx context.Context, executor CommandExecutor, dockerBin, containerName, sslMode string) (caFile, note string) {
	if os.Getenv("PGSSLROOTCERT") != "" || !sslModeVerifies(sslMode) {
		return "", ""
	}
	return HostDatabaseCAFile(ctx, executor, dockerBin, containerName)
}

// HostDatabaseCAFile is where, on this host, the CA certificate is that the
// PayRam container verifies its external database with (container.DatabaseCAPath,
// found through the container's mounts: the data folder is a bind mount), so
// the updater's pg_dump, psql and pg_restore check the server the same way.
// "" when the container has none, or has one this host cannot use, with a
// note saying why: a linked file or folder and a second name (PayRam ignores
// those too), a PGSSLROOTCERT outside every shared folder, a docker error.
// Works on a stopped container too.
func HostDatabaseCAFile(ctx context.Context, executor CommandExecutor, dockerBin, containerName string) (caFile, note string) {
	if dockerBin == "" {
		dockerBin = "docker"
	}
	out, err := executor.Execute(ctx, dockerBin, []string{"inspect", "--format", "{{json .Config.Env}}\n{{json .Mounts}}", containerName}, nil)
	if err != nil {
		return "", fmt.Sprintf("could not inspect %s for its database CA certificate: %v: %s", containerName, err, TruncateOutput(out))
	}
	envJSON, mountsJSON, ok := bytes.Cut(bytes.TrimSpace(out), []byte("\n"))
	if !ok {
		return "", fmt.Sprintf("could not read %s's settings for its database CA certificate", containerName)
	}
	var env []string
	if err := json.Unmarshal(envJSON, &env); err != nil {
		return "", fmt.Sprintf("could not read the environment of %s: %v", containerName, err)
	}
	mounts, err := container.ParseMounts(mountsJSON)
	if err != nil {
		return "", err.Error()
	}
	if container.EnvValue(env, "PGSSLROOTCERT") == "system" {
		return "", "" // the system's CAs: HostClientEnv names this host's bundle
	}
	inContainer := container.DatabaseCAPath(env)
	explicit := container.EnvValue(env, "PGSSLROOTCERT") != ""
	hostPath, onMount := container.HostPath(mounts, inContainer)
	if !onMount {
		if explicit {
			return "", fmt.Sprintf("%s sets PGSSLROOTCERT=%s, which is not in a folder shared with this host: the backup cannot check the server with it (put the certificate in the data folder, %s, or set PGSSLROOTCERT in the updater's environment)", containerName, inContainer, container.DatabaseCAFileName)
		}
		return "", ""
	}
	// PayRam ignores a linked tls folder, a link and a hard link (startup.sh
	// refuses them): so does the backup.
	if !explicit {
		if dir, err := os.Lstat(filepath.Dir(hostPath)); err == nil && !dir.IsDir() {
			return "", fmt.Sprintf("the database CA certificate's folder %s is a link, which PayRam ignores; copy the folder itself there", filepath.Dir(hostPath))
		}
	}
	info, err := os.Lstat(hostPath)
	switch {
	case os.IsNotExist(err) && !explicit:
		return "", ""
	case err != nil:
		return "", fmt.Sprintf("the database CA certificate %s cannot be read: %v", hostPath, err)
	case !info.Mode().IsRegular():
		return "", fmt.Sprintf("the database CA certificate %s is a link, which PayRam ignores; copy the certificate itself there", hostPath)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return "", fmt.Sprintf("the database CA certificate %s has a second name (a hard link), which PayRam ignores; copy the certificate itself there", hostPath)
	}
	return hostPath, ""
}
