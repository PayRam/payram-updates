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
// host through the bind mount. No file, no CA. What PayRam ignores (a link, a
// hard link, a linked folder) the backup ignores too, with a note; it never
// stops the update over it.
func TestHostDatabaseCAFile(t *testing.T) {
	ctx := context.Background()
	hostData := t.TempDir()
	env := `["POSTGRES_HOST=db.example.com","PAYRAM_DATA_DIR=/root/payram"]`

	got, note := HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram")
	if got != "" || note != "" {
		t.Fatalf("no CA file: got %q, note %q", got, note)
	}

	caFile := filepath.Join(hostData, "tls", "db-ca.crt")
	if err := os.MkdirAll(filepath.Dir(caFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, []byte("-----BEGIN CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, note = HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram"); got != caFile || note != "" {
		t.Fatalf("CA file: got %q, note %q; want %q", got, note, caFile)
	}
	// The default data folder when the image sets no PAYRAM_DATA_DIR.
	if got, _ = HostDatabaseCAFile(ctx, caInspect(`["POSTGRES_HOST=db.example.com"]`, hostData), "docker", "payram"); got != caFile {
		t.Fatalf("default data folder: got %q", got)
	}
	// An explicit PGSSLROOTCERT in the data folder is mapped too.
	other := filepath.Join(hostData, "rds-bundle.pem")
	if err := os.WriteFile(other, []byte("pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _ = HostDatabaseCAFile(ctx, caInspect(`["PGSSLROOTCERT=/root/payram/rds-bundle.pem"]`, hostData), "docker", "payram"); got != other {
		t.Fatalf("explicit PGSSLROOTCERT: got %q", got)
	}
	// Outside every mount: a note, no file, no stop.
	got, note = HostDatabaseCAFile(ctx, caInspect(`["PGSSLROOTCERT=/etc/ssl/private-ca.pem"]`, hostData), "docker", "payram")
	if got != "" || !strings.Contains(note, "not in a folder shared with this host") {
		t.Fatalf("PGSSLROOTCERT outside every mount: %q, %q", got, note)
	}
	// PGSSLROOTCERT=system: the host's own bundle, no note.
	if got, note = HostDatabaseCAFile(ctx, caInspect(`["PGSSLROOTCERT=system"]`, hostData), "docker", "payram"); got != "" || note != "" {
		t.Fatalf("PGSSLROOTCERT=system: %q, %q", got, note)
	}
	// A docker error: a note, no stop.
	failing := &mockExecutor{executeFunc: func(context.Context, string, []string, []string) ([]byte, error) {
		return []byte("Cannot connect to the Docker daemon"), os.ErrPermission
	}}
	if got, note = HostDatabaseCAFile(ctx, failing, "docker", "payram"); got != "" || !strings.Contains(note, "could not inspect") {
		t.Fatalf("docker error: %q, %q", got, note)
	}

	// A hard link, a link and a linked folder: ignored, as PayRam does, with a note.
	if err := os.Remove(caFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, caFile); err != nil {
		t.Fatal(err)
	}
	if got, note = HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram"); got != "" || !strings.Contains(note, "hard link") {
		t.Fatalf("a hard-linked CA file: %q, %q", got, note)
	}
	if err := os.Remove(caFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, caFile); err != nil {
		t.Fatal(err)
	}
	if got, note = HostDatabaseCAFile(ctx, caInspect(env, hostData), "docker", "payram"); got != "" || !strings.Contains(note, "is a link") {
		t.Fatalf("a linked CA file: %q, %q", got, note)
	}
	linkedData := t.TempDir()
	if err := os.Symlink(filepath.Dir(caFile), filepath.Join(linkedData, "tls")); err != nil {
		t.Fatal(err)
	}
	if got, note = HostDatabaseCAFile(ctx, caInspect(env, linkedData), "docker", "payram"); got != "" || !strings.Contains(note, "folder") {
		t.Fatalf("a linked tls folder: %q, %q", got, note)
	}
}

// The lookup is skipped when the updater has its own PGSSLROOTCERT (the
// installer's line in updater.env) or the mode does not verify.
func TestResolveHostSSLRootCert(t *testing.T) {
	ctx := context.Background()
	hostData := t.TempDir()
	caFile := filepath.Join(hostData, "tls", "db-ca.crt")
	if err := os.MkdirAll(filepath.Dir(caFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, []byte("pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := `["POSTGRES_HOST=db.example.com"]`
	os.Unsetenv("PGSSLROOTCERT")
	for mode, want := range map[string]string{"require": caFile, "verify-full": caFile, "prefer": "", "disable": "", "": ""} {
		if got, _ := ResolveHostSSLRootCert(ctx, caInspect(env, hostData), "docker", "payram", mode); got != want {
			t.Errorf("mode %q: got %q, want %q", mode, got, want)
		}
	}
	t.Setenv("PGSSLROOTCERT", "/etc/payram/my-ca.pem")
	executor := caInspect(env, hostData)
	if got, _ := ResolveHostSSLRootCert(ctx, executor, "docker", "payram", "verify-full"); got != "" || len(executor.calls) != 0 {
		t.Errorf("an updater PGSSLROOTCERT must skip the lookup, got %q after %d calls", got, len(executor.calls))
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
	for _, mode := range []string{"prefer", "allow", "disable", ""} {
		if _, found := envValue(HostClientEnv(DBCreds{SSLMode: mode, SSLRootCert: "/host/ca.pem"}), "PGSSLROOTCERT"); found {
			t.Errorf("%q must never name the CA file (libpq would verify and fall back to plain text)", mode)
		}
	}

	bundle := systemCABundle()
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
