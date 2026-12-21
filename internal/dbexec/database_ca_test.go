package dbexec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// caInspect answers the docker inspect of HostDatabaseCAFile with this
// environment and one bind mount of hostData at /root/payram (the installer's).
func caInspect(env, hostData string) *mockExecutor {
	return &mockExecutor{executeFunc: func(ctx context.Context, name string, args []string, _ []string) ([]byte, error) {
		mounts := `[{"Type":"bind","Source":"` + hostData + `","Destination":"/root/payram","Mode":"","RW":true}]`
		return []byte(env + "\n" + mounts + "\n"), nil
	}}
}

// The updater's tools on the host verify an external database with the CA
// certificate the container uses: the data folder's tls/db-ca.crt, found on the
// host through the bind mount. No file, no CA; a link is refused (PayRam does
// not follow one either); an explicit PGSSLROOTCERT outside every mount is an
// error, never a silent fall back.
func TestHostDatabaseCAFile(t *testing.T) {
	ctx := context.Background()
	hostData := t.TempDir()
	env := `["POSTGRES_HOST=db.example.com","PAYRAM_DATA_DIR=/root/payram"]`

	got, err := HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram")
	if err != nil || got != "" {
		t.Fatalf("no CA file: got %q, %v", got, err)
	}

	caFile := filepath.Join(hostData, "tls", "db-ca.crt")
	if err := os.MkdirAll(filepath.Dir(caFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, []byte("-----BEGIN CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram")
	if err != nil || got != caFile {
		t.Fatalf("CA file: got %q, %v; want %q", got, err, caFile)
	}

	// The default data folder when the image sets no PAYRAM_DATA_DIR.
	got, err = HostDatabaseCAFile(ctx, caInspect(`["POSTGRES_HOST=db.example.com"]`, hostData), "docker", "payram")
	if err != nil || got != caFile {
		t.Fatalf("default data folder: got %q, %v", got, err)
	}

	// An explicit PGSSLROOTCERT in the data folder is mapped too.
	other := filepath.Join(hostData, "rds-bundle.pem")
	if err := os.WriteFile(other, []byte("pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = HostDatabaseCAFile(ctx, caInspect(`["PGSSLROOTCERT=/root/payram/rds-bundle.pem"]`, hostData), "docker", "payram")
	if err != nil || got != other {
		t.Fatalf("explicit PGSSLROOTCERT: got %q, %v", got, err)
	}

	_, err = HostDatabaseCAFile(ctx, caInspect(`["PGSSLROOTCERT=/etc/ssl/private-ca.pem"]`, hostData), "docker", "payram")
	if err == nil || !strings.Contains(err.Error(), "not in a folder shared with this host") {
		t.Fatalf("PGSSLROOTCERT outside every mount: %v", err)
	}

	// PGSSLROOTCERT=system: the host's own bundle, no error.
	got, err = HostDatabaseCAFile(ctx, caInspect(`["PGSSLROOTCERT=system"]`, hostData), "docker", "payram")
	if err != nil || got != "" {
		t.Fatalf("PGSSLROOTCERT=system: got %q, %v", got, err)
	}

	// A hard link is refused, like PayRam's start-up does.
	if err := os.Remove(caFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, caFile); err != nil {
		t.Fatal(err)
	}
	_, err = HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram")
	if err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("a hard-linked CA file: %v", err)
	}

	if err := os.Remove(caFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, caFile); err != nil {
		t.Fatal(err)
	}
	_, err = HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram")
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a linked CA file: %v", err)
	}

	// A linked tls folder is refused too.
	linkedData := t.TempDir()
	if err := os.Symlink(filepath.Dir(caFile), filepath.Join(linkedData, "tls")); err != nil {
		t.Fatal(err)
	}
	_, err = HostDatabaseCAFile(ctx, caInspect(env, linkedData), "docker", "payram")
	if err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Fatalf("a linked tls folder: %v", err)
	}
}

func envValue(env []string, key string) (string, bool) {
	value, found := "", false
	for _, pair := range env {
		if k, v, ok := strings.Cut(pair, "="); ok && k == key {
			value, found = v, true // the last one wins, as in os/exec
		}
	}
	return value, found
}

// The host tools get the CA certificate, or for verify-full with none the
// system's CA bundle (libpq before 16 has no "system"), and nothing else adds
// a trust root. A PGSSLROOTCERT the operator gave the updater wins.
func TestHostClientEnv(t *testing.T) {
	t.Setenv("PGSSLROOTCERT", "")
	os.Unsetenv("PGSSLROOTCERT")

	env := HostClientEnv(DBCreds{Password: "pw", SSLMode: "require", SSLRootCert: "/host/payram/tls/db-ca.crt"})
	if v, _ := envValue(env, "PGSSLROOTCERT"); v != "/host/payram/tls/db-ca.crt" {
		t.Errorf("PGSSLROOTCERT = %q", v)
	}
	if v, _ := envValue(env, "PGSSLMODE"); v != "require" {
		t.Errorf("PGSSLMODE = %q", v)
	}

	if _, found := envValue(HostClientEnv(DBCreds{SSLMode: "require"}), "PGSSLROOTCERT"); found {
		t.Error("require with no CA file must not name a trust root")
	}

	bundle := ""
	for _, b := range systemCABundles {
		if _, err := os.Stat(b); err == nil {
			bundle = b
			break
		}
	}
	if bundle != "" {
		for _, mode := range []string{"verify-full", "verify-ca"} {
			if v, _ := envValue(HostClientEnv(DBCreds{SSLMode: mode}), "PGSSLROOTCERT"); v != bundle {
				t.Errorf("%s with no CA file: PGSSLROOTCERT = %q, want the system bundle %q", mode, v, bundle)
			}
		}
	}

	t.Setenv("PGSSLROOTCERT", "/operator/ca.pem")
	if v, _ := envValue(HostClientEnv(DBCreds{SSLMode: "verify-full", SSLRootCert: "/host/x"}), "PGSSLROOTCERT"); v != "/operator/ca.pem" {
		t.Errorf("the operator's PGSSLROOTCERT must win, got %q", v)
	}
}
