package selfupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// release is a fake GitHub release: its assets by name, signed with key.
type release struct {
	tag    string
	assets map[string][]byte
}

func newKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub), priv
}

func sumLine(name string, data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]) + "  " + name + "\n"
}

// signedRelease builds a release whose SHA256SUMS lists binary and script and
// is signed by priv.
func signedRelease(tag string, script []byte, priv ed25519.PrivateKey) release {
	binary := []byte("binary for linux/amd64")
	sums := []byte(sumLine("payram-updater-linux-amd64", binary) + sumLine(ScriptAsset, script))
	return release{tag: tag, assets: map[string][]byte{
		"payram-updater-linux-amd64": binary,
		ScriptAsset:                  script,
		SumsAsset:                    sums,
		SignatureAsset:               []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, SignedMessage(tag, sums))) + "\n"),
	}}
}

func serve(t *testing.T, r release) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		name, ok := strings.CutPrefix(req.URL.Path, "/"+r.tag+"/")
		data, found := r.assets[name]
		if !ok || !found {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runNow is a Launcher that runs the wrapper itself, to the end.
type runNow struct {
	mu    sync.Mutex
	specs []LaunchSpec
}

func (l *runNow) Launch(ctx context.Context, spec LaunchSpec) error {
	l.mu.Lock()
	l.specs = append(l.specs, spec)
	l.mu.Unlock()
	args := wrapperArgs(spec)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = os.Environ()
	for k, v := range spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd.Run()
}

func (l *runNow) launched() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.specs)
}

func newManager(t *testing.T, srv *httptest.Server, publicKey, version string, launcher Launcher) *Manager {
	t.Helper()
	return &Manager{
		StateDir:       t.TempDir(),
		CurrentVersion: version,
		ReleaseBaseURL: srv.URL,
		PublicKey:      publicKey,
		HTTPClient:     srv.Client(),
		Launcher:       launcher,
		GOOS:           "linux",
		GOARCH:         "amd64",
		PollEvery:      10 * time.Millisecond,
		FinishWithin:   10 * time.Second,
	}
}

func waitFinished(t *testing.T, m *Manager) Record {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if r := m.Status(); r.State != StateRunning {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the self-update did not finish")
	return Record{}
}

func TestVerifySums(t *testing.T) {
	pub, priv := newKey(t)
	otherPub, otherPriv := newKey(t)
	sums := []byte(sumLine("payram-updater-linux-amd64", []byte("x")))
	sign := func(key ed25519.PrivateKey, message []byte) []byte {
		return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, message)))
	}
	good := sign(priv, SignedMessage("v0.4.0", sums))

	if err := VerifySums("v0.4.0", sums, good, pub); err != nil {
		t.Fatalf("good signature refused: %v", err)
	}
	tampered := append([]byte{}, sums...)
	tampered[0] ^= 1
	cases := map[string]struct {
		tag       string
		sums, sig []byte
		key       string
		want      error
	}{
		"bad signature (SHA256SUMS changed after signing)": {"v0.4.0", tampered, good, pub, ErrBadSignature},
		// An old, validly signed release published again under a newer tag.
		"signed for another tag":       {"v0.9.0", sums, good, pub, ErrBadSignature},
		"signed over SHA256SUMS alone": {"v0.4.0", sums, sign(priv, sums), pub, ErrBadSignature},
		"missing signature":            {"v0.4.0", sums, nil, pub, ErrBadSignature},
		"signature that is not base64": {"v0.4.0", sums, []byte("not a signature"), pub, ErrBadSignature},
		"signed by another key":        {"v0.4.0", sums, sign(otherPriv, SignedMessage("v0.4.0", sums)), pub, ErrBadSignature},
		"checked with another key":     {"v0.4.0", sums, good, otherPub, ErrBadSignature},
		"no key built in":              {"v0.4.0", sums, good, "", ErrNoSigningKey},
		"built-in key is not a key":    {"v0.4.0", sums, good, "c2hvcnQ=", ErrNoSigningKey},
		"tag with a suffix":            {"v0.4.0-rc1", sums, sign(priv, SignedMessage("v0.4.0-rc1", sums)), pub, ErrBadTag},
		"tag with a newline":           {"v0.4.0\nx", sums, good, pub, ErrBadTag},
	}
	for name, tc := range cases {
		if err := VerifySums(tc.tag, tc.sums, tc.sig, tc.key); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
}

func TestValidTag(t *testing.T) {
	for tag, want := range map[string]bool{
		"v0.4.0": true, "v10.20.300": true,
		"": false, "0.4.0": false, "v0.4": false, "v0.4.0-test": false, "v0.4.0 ": false, "V0.4.0": false, "v0.4.0/../x": false,
	} {
		if ValidTag(tag) != want {
			t.Errorf("ValidTag(%q) = %v, want %v", tag, !want, want)
		}
	}
}

// An empty or mistyped key would let the release build, then refuse every
// self-update. A signature it did not make must fail on the signature, not the key.
func TestReleasePublicKey_IsUsable(t *testing.T) {
	_, priv := newKey(t)
	r := signedRelease("v0.4.0", []byte("true\n"), priv)
	if err := VerifySums("v0.4.0", r.assets[SumsAsset], r.assets[SignatureAsset], ReleasePublicKey); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("VerifySums with the built-in key = %v, want ErrBadSignature", err)
	}
}

func TestParseSums(t *testing.T) {
	got, err := ParseSums([]byte(sumLine("a", []byte("1")) + "\n" + strings.Replace(sumLine("b", []byte("2")), "  b", " *b", 1)))
	if err != nil || len(got) != 2 || got["b"] == "" {
		t.Fatalf("ParseSums = %v, %v", got, err)
	}
	if _, err := ParseSums([]byte(sumLine("a", nil) + sumLine("a", nil))); err == nil {
		t.Error("a name listed twice must be refused")
	}
	if _, err := ParseSums([]byte("deadbeef  a\n")); err == nil {
		t.Error("a short checksum must be refused")
	}
}

// The release's script runs pinned to its tag and binary checksum; a restart
// into the new release records success.
func TestSelfUpdate_RunsTheSignedScriptPinnedToTheRelease(t *testing.T) {
	pub, priv := newKey(t)
	script := []byte(`echo "installing $PAYRAM_UPDATER_VERSION sha=$PAYRAM_UPDATER_SHA256 from=$PAYRAM_UPDATER_DOWNLOAD_URL force=$FORCE_REINSTALL busy-wait=$SETUP_BUSY_WAIT_SECONDS"` + "\n")
	r := signedRelease("v0.4.0", script, priv)
	srv := serve(t, r)
	launcher := &runNow{}
	m := newManager(t, srv, pub, "v0.3.1", launcher)

	record, err := m.Begin("v0.4.0")
	if err != nil || record.State != StateRunning || record.FromVersion != "v0.3.1" || record.ToVersion != "v0.4.0" {
		t.Fatalf("Begin = %+v, %v", record, err)
	}
	// The script finished, but this process is still the old release: the
	// real script would have restarted it.
	if got := waitFinished(t, m); got.State != StateFailed || !strings.Contains(got.Error, "still v0.3.1") {
		t.Fatalf("old process after exit 0 = %+v", got)
	}
	out, _ := os.ReadFile(filepath.Join(m.StateDir, workDir, "output.log"))
	binarySum := sha256.Sum256(r.assets["payram-updater-linux-amd64"])
	want := fmt.Sprintf("installing v0.4.0 sha=%s from=%s/v0.4.0/payram-updater-linux-amd64 force=true busy-wait=300", hex.EncodeToString(binarySum[:]), srv.URL)
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("script ran with %q, want %q", out, want)
	}

	// The same run as seen by the new release after the restart.
	started := time.Now().UTC()
	restarted := &Manager{StateDir: m.StateDir, CurrentVersion: "v0.4.0", PollEvery: 10 * time.Millisecond, FinishWithin: time.Minute}
	restarted.mu.Lock()
	if err := restarted.save(Record{State: StateRunning, FromVersion: "v0.3.1", ToVersion: "v0.4.0", StartedAt: &started}); err != nil {
		t.Fatal(err)
	}
	restarted.mu.Unlock()
	restarted.Resume()
	if got := waitFinished(t, restarted); got.State != StateSucceeded || got.Error != "" || got.FinishedAt == nil {
		t.Fatalf("new process = %+v", got)
	}
}

func TestSelfUpdate_ScriptFailureIsReported(t *testing.T) {
	pub, priv := newKey(t)
	script := []byte("echo '[x] ERROR: The downloaded updater does not run on this server' >&2\nexit 3\n")
	srv := serve(t, signedRelease("v0.4.0", script, priv))
	m := newManager(t, srv, pub, "v0.3.1", &runNow{})
	if _, err := m.Begin("v0.4.0"); err != nil {
		t.Fatal(err)
	}
	got := waitFinished(t, m)
	if got.State != StateFailed || !strings.Contains(got.Error, "exit code 3") || !strings.Contains(got.Error, "Installer: The downloaded updater does not run on this server") || strings.Contains(got.Error, "  ") {
		t.Fatalf("got %+v", got)
	}
}

// Nothing from a release runs unless its signature and checksums check out.
func TestSelfUpdate_RefusesBeforeRunningAnything(t *testing.T) {
	pub, priv := newKey(t)
	otherPub, _ := newKey(t)
	script := []byte("touch \"$0.ran\"\n")
	cases := map[string]struct {
		edit func(*release)
		key  string
		want string
	}{
		"missing signature": {func(r *release) { delete(r.assets, SignatureAsset) }, pub, "not signed"},
		"bad signature": {func(r *release) {
			r.assets[SumsAsset] = append([]byte(sumLine("extra", nil)), r.assets[SumsAsset]...)
		}, pub, "not signed"},
		"wrong key":                  {func(*release) {}, otherPub, "not signed"},
		"unusable key built in":      {func(*release) {}, "not a key", "no release signing key"},
		"script not what was signed": {func(r *release) { r.assets[ScriptAsset] = []byte("echo changed\n") }, pub, "does not match"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := signedRelease("v0.4.0", script, priv)
			tc.edit(&r)
			launcher := &runNow{}
			m := newManager(t, serve(t, r), tc.key, "v0.3.1", launcher)
			if _, err := m.Begin("v0.4.0"); err != nil {
				t.Fatal(err)
			}
			got := waitFinished(t, m)
			if got.State != StateFailed || !strings.Contains(got.Error, tc.want) || !strings.Contains(got.Error, "Nothing was changed") {
				t.Fatalf("got %+v, want failed with %q", got, tc.want)
			}
			if launcher.launched() != 0 {
				t.Fatal("the script was launched")
			}
			if _, err := os.Stat(filepath.Join(m.StateDir, workDir, ScriptAsset)); err == nil {
				t.Fatal("an unchecked script was written to disk")
			}
		})
	}
}

func TestSelfUpdate_Begin_RefusesWhatItCannotDo(t *testing.T) {
	pub, priv := newKey(t)
	srv := serve(t, signedRelease("v0.4.0", []byte("sleep 1\n"), priv))
	m := newManager(t, srv, pub, "v0.3.1", &runNow{})
	if _, err := m.Begin("v0.4.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Begin("v0.4.0"); !errors.Is(err, ErrRunning) {
		t.Errorf("second Begin = %v, want ErrRunning", err)
	}
	waitFinished(t, m)

	for _, tc := range []struct{ current, target string }{
		{"v0.4.0", "v0.4.0"}, {"v0.4.0", "v0.3.1"}, {"dev", "v0.4.0"},
		{"v0.3.1", ""}, {"v0.3.1", "v0.4.0-test"}, {"v0.3.1", "0.4.0"}, {"v0.3.1", "v0.4.0/../../x"},
	} {
		m2 := newManager(t, srv, pub, tc.current, &runNow{})
		want := ErrNotNewer
		if tc.target != "" && !ValidTag(tc.target) {
			want = ErrBadTag
		}
		if _, err := m2.Begin(tc.target); !errors.Is(err, want) {
			t.Errorf("Begin(%q) on %s = %v, want %v", tc.target, tc.current, err, want)
		}
		if m2.Status().State != StateIdle {
			t.Errorf("a refused Begin changed the state")
		}
	}
}

type launchOnly struct{}

func (launchOnly) Launch(context.Context, LaunchSpec) error { return nil }

func TestSelfUpdate_NoResultInTimeIsAFailure(t *testing.T) {
	pub, priv := newKey(t)
	m := newManager(t, serve(t, signedRelease("v0.4.0", []byte("true\n"), priv)), pub, "v0.3.1", launchOnly{})
	m.FinishWithin = 50 * time.Millisecond
	if _, err := m.Begin("v0.4.0"); err != nil {
		t.Fatal(err)
	}
	if got := waitFinished(t, m); got.State != StateFailed || !strings.Contains(got.Error, "did not finish") {
		t.Fatalf("got %+v", got)
	}
}

// saveRunning saves a running self-update from v0.3.1 to v0.4.0, as the
// process that called Begin leaves it when the installer restarts it.
func saveRunning(t *testing.T, m *Manager, launched bool) {
	t.Helper()
	started := time.Now().UTC()
	m.mu.Lock()
	err := m.save(Record{State: StateRunning, FromVersion: "v0.3.1", ToVersion: "v0.4.0", StartedAt: &started})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if launched {
		if err := os.MkdirAll(filepath.Join(m.StateDir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.workFile(launchedFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The updater restarted between Begin and the launch: nothing will ever
// write an exit code, so it is failed at once, not after FinishWithin.
func TestSelfUpdate_ResumeOfOneThatNeverLaunchedFailsAtOnce(t *testing.T) {
	m := &Manager{StateDir: t.TempDir(), CurrentVersion: "v0.3.1", PollEvery: 10 * time.Millisecond, FinishWithin: time.Hour}
	saveRunning(t, m, false)
	m.Resume()
	if got := m.Status(); got.State != StateFailed || !strings.Contains(got.Error, "restarted before the update to v0.4.0 started") || got.ToVersion != "v0.4.0" {
		t.Fatalf("got %+v", got)
	}
}

// The new release is running but the exit code never came (the wrapper was
// lost): it records success after TargetGrace, not failure after FinishWithin.
func TestSelfUpdate_TargetVersionWithoutAnExitCodeSucceeds(t *testing.T) {
	m := &Manager{StateDir: t.TempDir(), CurrentVersion: "v0.4.0", PollEvery: 10 * time.Millisecond, FinishWithin: time.Hour, TargetGrace: 50 * time.Millisecond}
	saveRunning(t, m, true)
	m.Resume()
	if got := waitFinished(t, m); got.State != StateSucceeded {
		t.Fatalf("got %+v", got)
	}
	// The previous release, put back by the installer, still waits for it.
	old := &Manager{StateDir: t.TempDir(), CurrentVersion: "v0.3.1", PollEvery: 10 * time.Millisecond, FinishWithin: 100 * time.Millisecond, TargetGrace: time.Millisecond}
	saveRunning(t, old, true)
	old.Resume()
	if got := waitFinished(t, old); got.State != StateFailed || !strings.Contains(got.Error, "did not finish") {
		t.Fatalf("previous release: %+v", got)
	}
}

// An exit code left by an earlier self-update is never read as a new one's.
func TestSelfUpdate_BeginClearsAnEarlierResult(t *testing.T) {
	pub, priv := newKey(t)
	m := newManager(t, serve(t, signedRelease("v0.4.0", []byte("true\n"), priv)), pub, "v0.3.1", launchOnly{})
	m.FinishWithin = 200 * time.Millisecond
	if err := os.MkdirAll(filepath.Join(m.StateDir, workDir), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{exitFileName, launchedFile} {
		if err := os.WriteFile(m.workFile(name), []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Begin("v0.4.0"); err != nil {
		t.Fatal(err)
	}
	if got := waitFinished(t, m); got.State != StateFailed || !strings.Contains(got.Error, "did not finish") {
		t.Fatalf("the stale exit code was read: %+v", got)
	}
}

// Only a missing state file is idle; a damaged one says so and never hides
// a self-update that ran.
func TestSelfUpdate_DamagedStateIsFailedNotIdle(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "not JSON": "{", "unknown state": `{"state":"paused"}`} {
		m := &Manager{StateDir: t.TempDir(), CurrentVersion: "v0.3.1"}
		if err := os.WriteFile(filepath.Join(m.StateDir, stateFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := m.Status(); got.State != StateFailed || !strings.Contains(got.Error, "damaged") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := (&Manager{StateDir: t.TempDir()}).Status(); got.State != StateIdle {
		t.Errorf("missing file: %+v", got)
	}
}

func TestSelfUpdate_StateDirIsTightened(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := &Manager{StateDir: dir}
	m.mu.Lock()
	err := m.save(Record{State: StateIdle})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Errorf("state folder is %v, want 0700", info.Mode().Perm())
	}
}

func TestSystemdRunArgs_RunOutsideTheUpdaterService(t *testing.T) {
	spec := LaunchSpec{Name: "payram-updater-self-update", Script: "/s/x.sh", LogFile: "/s/log", ExitFile: "/s/exit",
		Env: map[string]string{"PAYRAM_UPDATER_VERSION": "v0.4.0", "PAYRAM_UPDATER_SHA256": "ab"}}
	got := strings.Join(systemdRunArgs(spec), " ")
	for _, want := range []string{"--unit=payram-updater-self-update", "--collect", "--setenv=PAYRAM_UPDATER_SHA256=ab", "--setenv=PAYRAM_UPDATER_VERSION=v0.4.0", "/bin/bash -c", "/s/x.sh /s/log /s/exit"} {
		if !strings.Contains(got, want) {
			t.Errorf("systemd-run args %q lack %q", got, want)
		}
	}
	plist := string(launchdPlist(LaunchSpec{Script: "/s/a&b.sh", Env: map[string]string{"K": "<v>"}}))
	for _, want := range []string{"<string>/s/a&amp;b.sh</string>", "<string>&lt;v&gt;</string>", "<key>KeepAlive</key>\n  <false/>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}
}

// The release workflow signs with `make sign-release` (openssl); the updater
// must accept exactly what it produces, and the target must refuse a key
// that is not the built-in one.
func TestMakeSignRelease_ProducesWhatTheUpdaterAccepts(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not installed")
	}
	if out, err := exec.Command("openssl", "genpkey", "-algorithm", "ed25519").Output(); err != nil || len(out) == 0 {
		t.Skip("openssl with Ed25519 not installed")
	}
	newPEM := func() (string, string) {
		pem, err := exec.Command("openssl", "genpkey", "-algorithm", "ed25519").Output()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", `openssl pkey -pubout -outform DER | tail -c 32 | openssl base64 -A`)
		cmd.Stdin = strings.NewReader(string(pem))
		pub, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(pem), strings.TrimSpace(string(pub))
	}
	pem, pub := newPEM()
	_, otherPub := newPEM()

	build := t.TempDir()
	if err := os.MkdirAll(filepath.Join(build, "release"), 0o755); err != nil {
		t.Fatal(err)
	}
	sums := []byte(sumLine("payram-updater-linux-amd64", []byte("bin")) + sumLine(ScriptAsset, []byte("script")))
	if err := os.WriteFile(filepath.Join(build, "release", SumsAsset), sums, 0o644); err != nil {
		t.Fatal(err)
	}
	version := "v0.4.0"
	sign := func(builtIn string) ([]byte, error) {
		cmd := exec.Command("make", "-s", "-C", "../..", "sign-release", "BUILD_DIR="+build, "RELEASE_PUBLIC_KEY="+builtIn, "VERSION="+version)
		cmd.Env = append(os.Environ(), "RELEASE_SIGNING_KEY="+pem)
		return cmd.CombinedOutput()
	}

	if out, err := sign(otherPub); err == nil || !strings.Contains(string(out), "is not the ReleasePublicKey") {
		t.Fatalf("signing with a key that is not the built-in one: %v\n%s", err, out)
	}
	version = "dev"
	if out, err := sign(pub); err == nil || !strings.Contains(string(out), "vMAJOR.MINOR.PATCH") {
		t.Fatalf("signing a build that is not a release tag: %v\n%s", err, out)
	}
	version = "v0.4.0"
	if out, err := sign(pub); err != nil {
		t.Fatalf("make sign-release: %v\n%s", err, out)
	}
	sig, err := os.ReadFile(filepath.Join(build, "release", SignatureAsset))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySums("v0.4.0", sums, sig, pub); err != nil {
		t.Fatalf("the updater refuses what make sign-release signed: %v", err)
	}
	if err := VerifySums("v0.4.0", sums, sig, otherPub); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("another key accepted the signature: %v", err)
	}
	if err := VerifySums("v0.9.0", sums, sig, pub); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("the signature for v0.4.0 was accepted for v0.9.0: %v", err)
	}
}
