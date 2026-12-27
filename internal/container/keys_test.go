package container

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/manifest"
)

func keysState(env []string, mounts ...Mount) *RuntimeState {
	return &RuntimeState{Name: "/payram", Image: "payramapp/payram:3.14.0", Env: env, Mounts: mounts}
}

var dataMount = Mount{Type: "bind", Source: "/home/me/.payraminfo", Destination: "/root/payram", RW: true}

// fakeDockerExec writes a docker that answers `exec <c> test -f <path>` with
// exitCode and `exec <c> cat <path>` with catOutput, and records its arguments.
func fakeDockerExec(t *testing.T, testExit int, catOutput string) (bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	bin = filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\n" +
		"if [ \"$3\" = test ]; then exit " + itoa(testExit) + "; fi\n" +
		"if [ \"$3\" = cat ]; then printf '%s\\n' '" + catOutput + "'; fi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func itoa(n int) string { return string(rune('0' + n)) }

// fakeDockerFiles is like fakeDockerExec for `test -f` (the marker) and
// `test -s` (the key file is not empty), each with its own answer.
func fakeDockerFiles(t *testing.T, markerExit, keyExit int) (bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	bin = filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\n" +
		"if [ \"$3\" = test ] && [ \"$4\" = -f ]; then exit " + itoa(markerExit) + "; fi\n" +
		"if [ \"$3\" = test ] && [ \"$4\" = -s ]; then exit " + itoa(keyExit) + "; fi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func TestKeysPaths_FollowPayramDataDir(t *testing.T) {
	if got := KeysDir(nil); got != "/root/payram/keys" {
		t.Errorf("default keys dir = %s", got)
	}
	env := []string{"PAYRAM_DATA_DIR=/srv/payram/"}
	if got := KeysDir(env); got != "/srv/payram/keys" {
		t.Errorf("keys dir = %s, want it taken from PAYRAM_DATA_DIR", got)
	}
	if got := InstallKeyMarkerPath(env); got != "/srv/payram/keys/.install-key-in-file" {
		t.Errorf("marker = %s", got)
	}
	if got := InstallKeyPath(env); got != "/srv/payram/keys/install.key" {
		t.Errorf("install key = %s", got)
	}
}

func TestCheckInstallKeyInFile_MarkerPresentOnAMount(t *testing.T) {
	bin, calls := fakeDockerFiles(t, 0, 0)
	state := keysState([]string{"AES_KEY=k"}, dataMount)
	NewInspector(bin, &mockLogger{}).CheckInstallKeyInFile(context.Background(), state, "3.14.0")
	if !state.InstallKeyInFile {
		t.Fatal("a marker inside a mounted data directory means the key lives in a file")
	}
	got, _ := os.ReadFile(calls)
	want := "exec payram test -f /root/payram/keys/.install-key-in-file\nexec payram test -s /root/payram/keys/install.key"
	if strings.TrimSpace(string(got)) != want {
		t.Errorf("docker was called with %q, want %q", got, want)
	}
}

func TestCheckInstallKeyInFile_OnlyForATargetKnownToReadTheFile(t *testing.T) {
	// 3.13.x is the Smart Bridge hotfix: it reads AES_KEY from the environment,
	// so a 3.13.0 target must be handed the key.
	for _, tc := range []struct{ target string }{{"3.12.0"}, {"3.12.1-arm64"}, {"3.13.0"}, {"3.13.0-arm64"}, {"v3.13.4"}, {"3.8.1"}, {"develop"}, {"sha-abc123"}, {""}} {
		t.Run(tc.target, func(t *testing.T) {
			bin, calls := fakeDockerFiles(t, 0, 0)
			state := keysState([]string{"AES_KEY=k"}, dataMount)
			NewInspector(bin, &mockLogger{}).CheckInstallKeyInFile(context.Background(), state, tc.target)
			if state.InstallKeyInFile {
				t.Fatalf("target %q is not known to read its key from a file: AES_KEY must stay in the environment, a stale marker or not", tc.target)
			}
			if _, err := os.Stat(calls); err == nil {
				t.Error("nothing needs asking the container when the target decides it")
			}
		})
	}
}

func TestCheckInstallKeyInFile_EmptyOrMissingKeyFileKeepsTheKey(t *testing.T) {
	// The marker is there but the key file is not (or is empty): a stale
	// marker. Dropping AES_KEY now would start the new container with no key.
	bin, _ := fakeDockerFiles(t, 0, 1)
	state := keysState([]string{"AES_KEY=k"}, dataMount)
	NewInspector(bin, &mockLogger{}).CheckInstallKeyInFile(context.Background(), state, "3.14.1")
	if state.InstallKeyInFile {
		t.Fatal("a marker without a non-empty install.key is stale; the key must stay in the environment")
	}
}

func TestInstallKeyFileHeld_NeedsTheMarkerAndANonEmptyKey(t *testing.T) {
	for _, tc := range []struct {
		name              string
		markerExit, keyOK int
		want              bool
	}{{"both", 0, 0, true}, {"no marker", 1, 0, false}, {"empty key", 0, 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			bin, _ := fakeDockerFiles(t, tc.markerExit, tc.keyOK)
			got := NewInspector(bin, &mockLogger{}).InstallKeyFileHeld(context.Background(), keysState(nil, dataMount))
			if got != tc.want {
				t.Errorf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestCheckInstallKeyInFile_MarkerMissingKeepsTheKeyInTheEnvironment(t *testing.T) {
	bin, _ := fakeDockerFiles(t, 1, 0)
	state := keysState([]string{"AES_KEY=k"}, dataMount)
	state.InstallKeyInFile = true // a stale answer must be cleared
	NewInspector(bin, &mockLogger{}).CheckInstallKeyInFile(context.Background(), state, "3.14.0")
	if state.InstallKeyInFile {
		t.Fatal("no marker (a v3.12 container): the key must keep travelling in the environment")
	}
}

func TestCheckInstallKeyInFile_KeysFolderOutsideEveryMountIsNotTrusted(t *testing.T) {
	// A key file in the container's own writable layer is lost with the old
	// container. The marker is there, but the update must not rely on it.
	bin, calls := fakeDockerFiles(t, 0, 0)
	state := keysState([]string{"AES_KEY=k"}, Mount{Type: "volume", Source: "pg", Destination: "/var/lib/payram"})
	NewInspector(bin, &mockLogger{}).CheckInstallKeyInFile(context.Background(), state, "3.14.0")
	if state.InstallKeyInFile {
		t.Fatal("keys that are not on a mount would be lost; the key must stay in the environment")
	}
	if _, err := os.Stat(calls); err == nil {
		t.Error("nothing should be asked of the container when the folder cannot be trusted anyway")
	}
}

func TestCheckInstallKeyInFile_DockerFailureIsNotAYes(t *testing.T) {
	state := keysState(nil, dataMount)
	NewInspector(filepath.Join(t.TempDir(), "no-such-docker"), &mockLogger{}).CheckInstallKeyInFile(context.Background(), state, "3.14.0")
	if state.InstallKeyInFile {
		t.Fatal("when the marker cannot be checked the key stays in the environment")
	}
}

func TestKeysOnMount(t *testing.T) {
	cases := []struct {
		name   string
		mounts []Mount
		want   bool
	}{
		{"data dir mounted", []Mount{dataMount}, true},
		{"keys folder mounted on its own", []Mount{{Destination: "/root/payram/keys"}}, true},
		{"a sibling of the data dir", []Mount{{Destination: "/root/payram2"}}, false},
		{"only the database volume", []Mount{{Destination: "/var/lib/payram"}}, false},
		{"root mount is not a data mount", []Mount{{Destination: "/"}}, false},
		{"empty destination", []Mount{{Destination: ""}}, false},
		{"no mounts", nil, false},
	}
	for _, tc := range cases {
		if got := KeysOnMount(keysState(nil, tc.mounts...), "/root/payram/keys"); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReadInstallKey_ReturnsTheKeyAndNeverPutsItInAnError(t *testing.T) {
	bin, calls := fakeDockerExec(t, 0, "  s3cr3t-aes-key  ")
	state := keysState(nil, dataMount)
	key, err := NewInspector(bin, &mockLogger{}).ReadInstallKey(context.Background(), state)
	if err != nil || key != "s3cr3t-aes-key" {
		t.Fatalf("key = %q, err = %v", key, err)
	}
	got, _ := os.ReadFile(calls)
	if strings.Contains(string(got), "s3cr3t") {
		t.Error("the key must never be on a command line")
	}

	_, err = NewInspector(filepath.Join(t.TempDir(), "nope"), &mockLogger{}).ReadInstallKey(context.Background(), state)
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("a failed read must say so without any key text: %v", err)
	}
}

func TestBuildContainerSpec_InstallKeyInFileIsNotPassedAsAnEnvironmentVariable(t *testing.T) {
	m := &manifest.Manifest{Image: manifest.Image{Repo: "payramapp/payram"}}
	for _, inFile := range []bool{false, true} {
		state := keysState([]string{"AES_KEY=secret-aes", "POSTGRES_HOST=db.example.com", "POSTGRES_PASSWORD=ext-pw", "CUSTOM=1"}, dataMount)
		state.InstallKeyInFile = inFile
		spec, err := NewDockerRunBuilder(&mockLogger{}).BuildContainerSpec(state, m, "3.14.1")
		if err != nil {
			t.Fatal(err)
		}
		hasEnv := func(prefix string) bool {
			for _, e := range spec.Env {
				if strings.HasPrefix(e, prefix) {
					return true
				}
			}
			return false
		}
		hasOption := func(opt string) bool {
			for _, o := range spec.Options {
				if o == opt {
					return true
				}
			}
			return false
		}
		if inFile {
			if hasEnv("AES_KEY=") || hasOption("AES_KEY") {
				t.Errorf("AES_KEY must not reach the new container when its key is in a file: %v %v", spec.Options, spec.Env)
			}
		} else if !hasEnv("AES_KEY=secret-aes") || !hasOption("AES_KEY") {
			t.Errorf("without the marker the key keeps travelling exactly as today: %v %v", spec.Options, spec.Env)
		}
		// Everything else, an external database's password included, is untouched.
		if !hasEnv("POSTGRES_PASSWORD=ext-pw") || !hasEnv("CUSTOM=1") {
			t.Errorf("other variables must be carried over unchanged: %v", spec.Env)
		}
		for _, o := range spec.Options {
			if strings.Contains(o, "secret-aes") {
				t.Errorf("a secret value in the create arguments: %q", o)
			}
		}
	}
}

func TestBelowKeysInFileVersion(t *testing.T) {
	cases := []struct {
		tag          string
		below, known bool
	}{
		{"3.12.0", true, true},
		{"3.12.9-arm64", true, true},
		// 3.13.x is the Smart Bridge hotfix, released from 3.12: it has none of
		// the security release (no key file, old database login, no
		// prepare-rollback), so every 3.13.x is below the line.
		{"3.13.0", true, true},
		{"3.13.0-arm64", true, true},
		{"v3.13.9", true, true},
		{"v3.12.0", true, true},
		{"2.0.0", true, true},
		{"3.14.0", false, true},
		{"3.14.0-rc1", false, true},
		{"3.14.2-arm64", false, true},
		{"3.15.0", false, true},
		{"4.0.0", false, true},
		{"develop", false, false},
		{"sha-abc123", false, false},
		{"latest", false, false},
		{"latest-arm64", false, false},
		{"", false, false},
		{"20261105", false, false}, // a date is no release number
		{"3.14", false, false},     // a release number has three parts
	}
	for _, tc := range cases {
		below, known := BelowKeysInFileVersion(tc.tag)
		if below != tc.below || known != tc.known {
			t.Errorf("%q: got below=%v known=%v, want %v/%v", tc.tag, below, known, tc.below, tc.known)
		}
	}
}

func TestRollsBackPastKeysInFile(t *testing.T) {
	cases := []struct {
		current, target string
		want            bool
	}{
		{"3.14.0", "3.12.0", true},
		{"3.14.0", "3.13.0", true}, // the hotfix has none of the security release
		{"3.15.1-arm64", "3.12.4-arm64", true},
		{"3.13.0", "3.12.4", false}, // the hotfix has nothing to undo
		{"3.12.4", "3.13.0", false},
		{"3.14.0", "3.14.1", false},
		{"3.12.0", "3.11.0", false}, // never had keys in files: nothing to undo
		{"3.12.0", "3.14.0", false}, // a forward update
		{"develop", "3.12.0", false},
		{"3.14.0", "develop", false},
	}
	for _, tc := range cases {
		if got := RollsBackPastKeysInFile(tc.current, tc.target); got != tc.want {
			t.Errorf("%s -> %s: got %v, want %v", tc.current, tc.target, got, tc.want)
		}
	}
}

// One rule says which release an image is: its version label first, then its
// tag, then what the job recorded. The first that reads as a release number wins.
func TestReleaseVersion(t *testing.T) {
	label := func(v string) map[string]string { return map[string]string{VersionLabel: v} }
	cases := []struct {
		name      string
		labels    map[string]string
		tag       string
		fallbacks []string
		want      string
	}{
		{"label beats tag", label("3.12.4"), "latest", nil, "3.12.4"},
		{"label beats a different numeric tag", label("3.14.0"), "3.12.0", nil, "3.14.0"},
		{"no label: the tag", nil, "3.12.4-arm64", nil, "3.12.4-arm64"},
		{"label that is no release: the tag", label("develop-abc"), "3.12.4", nil, "3.12.4"},
		{"latest tag, no label: what the job recorded", nil, "latest", []string{"3.12.4"}, "3.12.4"},
		{"latest-arm64 and an empty label", label(""), "latest-arm64", []string{"junk", "3.12.4"}, "3.12.4"},
		{"nothing reads as a release", nil, "latest", []string{"develop"}, ""},
		{"v prefix", label("v3.14.1"), "latest", nil, "v3.14.1"},
	}
	for _, tc := range cases {
		if got := ReleaseVersion(tc.labels, tc.tag, tc.fallbacks...); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The prepare-rollback decision: a rollback from a known v3.14 or later to
// anything not known to be v3.14 or later. An older version that cannot be
// told is treated as old, like the installer does, so a "latest" image never
// skips the command.
func TestMustPrepareRollback(t *testing.T) {
	cases := []struct {
		current, older string
		want           bool
	}{
		{"3.14.0", "3.12.4", true},
		{"3.14.0", "3.13.0", true},  // 3.14 to the hotfix prepares in the 3.14 container first
		{"3.13.0", "3.12.4", false}, // the hotfix has no prepare-rollback: an unknown command answers exit 0
		{"3.13.2", "3.12.0", false},
		{"3.13.0", "", false},
		{"3.14.0", "", true}, // unknown older = old
		{"3.15.0", "", true}, // unknown older = old
		{"3.14.0", "3.14.0", false},
		{"3.14.0", "3.15.0", false},
		{"3.12.0", "3.11.0", false}, // never had keys in files
		{"", "3.12.0", false},       // the running one cannot be told: not judged
		{"", "", false},
	}
	for _, tc := range cases {
		if got := MustPrepareRollback(tc.current, tc.older); got != tc.want {
			t.Errorf("%q -> %q: got %v, want %v", tc.current, tc.older, got, tc.want)
		}
	}
}

// BundledDatabase is the updater's one answer to "is this the PostgreSQL
// inside the PayRam container", and it must match payram-core's
// keyfiles.BundledDatabase row for row. Before, four copies disagreed: one had
// no ::1, one did not lowercase, two said an empty host was external, and none
// trimmed. A host core calls bundled but the updater calls external sends the
// backup looking for POSTGRES_PASSWORD, which 3.14 no longer sets.
func TestBundledDatabase_MatchesCore(t *testing.T) {
	for _, c := range []struct {
		host    string
		bundled bool
	}{
		{"", true},
		{"   ", true},
		{"localhost", true},
		{"Localhost", true},
		{"LOCALHOST", true},
		{" localhost ", true},
		{"\tlocalhost\n", true},
		{"127.0.0.1", true},
		{" 127.0.0.1", true},
		{"::1", true},
		{"db.example.com", false},
		{"192.168.1.100", false},
		{"postgres", false},
		{"localhost.example.com", false},
		{"127.0.0.2", false},
		{"[::1]", false},
	} {
		if got := BundledDatabase(c.host); got != c.bundled {
			t.Errorf("BundledDatabase(%q) = %v, want %v", c.host, got, c.bundled)
		}
	}
}

// A container path is found on the host through the deepest mount it lies in.
func TestHostPath(t *testing.T) {
	mounts := []Mount{
		{Type: "bind", Source: "/home/op/.payram-core", Destination: "/root/payram"},
		{Type: "bind", Source: "/srv/logs", Destination: "/root/payram/log"},
		{Type: "volume", Destination: "/var/lib/payram/db/postgres"},
	}
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"/root/payram/tls/db-ca.crt", "/home/op/.payram-core/tls/db-ca.crt", true},
		{"/root/payram", "/home/op/.payram-core", true},
		{"/root/payram/log/app.log", "/srv/logs/app.log", true},
		{"/root/payram-other/x", "", false},
		{"/etc/ssl/cert.pem", "", false},
		{"/var/lib/payram/db/postgres/x", "", false}, // a volume with no host path
	}
	for _, tc := range cases {
		got, ok := HostPath(mounts, tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("HostPath(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// The database CA certificate: the container's PGSSLROOTCERT, else the data
// folder's tls/db-ca.crt (payram-core's rule).
func TestDatabaseCAPath(t *testing.T) {
	if got := DatabaseCAPath(nil); got != "/root/payram/tls/db-ca.crt" {
		t.Errorf("default: %q", got)
	}
	if got := DatabaseCAPath([]string{"PAYRAM_DATA_DIR=/data/payram/"}); got != "/data/payram/tls/db-ca.crt" {
		t.Errorf("data dir: %q", got)
	}
	if got := DatabaseCAPath([]string{"PAYRAM_DATA_DIR=/data", "PGSSLROOTCERT=/data/rds.pem"}); got != "/data/rds.pem" {
		t.Errorf("PGSSLROOTCERT: %q", got)
	}
}
