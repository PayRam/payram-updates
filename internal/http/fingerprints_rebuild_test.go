package http

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/backup"
	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/dbexec"
	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
)

const rebuildJSONLine = `{"ok":true,"command":"fingerprints rebuild","payoutsSealed":2,"spentLedger":"kept"}`

// fakeContainerTools stands in for docker in the PayRam container: it answers
// `/payram fingerprints rebuild` (exec) and supervisorctl (runner).
type fakeContainerTools struct {
	mu         sync.Mutex
	rebuildErr string // when set, the command exits 1 with this on stderr
	commands   []string
}

func (f *fakeContainerTools) record(args ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, strings.Join(args, " "))
}

func (f *fakeContainerTools) ExecStream(_ context.Context, container string, _ io.Reader, stdout io.Writer, argv ...string) (dockerexec.ExecResult, error) {
	f.record(append([]string{"exec", container}, argv...)...)
	if f.rebuildErr != "" {
		return dockerexec.ExecResult{ExitCode: 1, Stderr: []byte(f.rebuildErr)}, nil
	}
	io.WriteString(stdout, rebuildJSONLine+"\n")
	return dockerexec.ExecResult{}, nil
}

func (f *fakeContainerTools) Run(_ context.Context, cmd dbexec.Command, _ io.Reader, stdout io.Writer) ([]byte, error) {
	f.record(cmd.Args...)
	if stdout != nil && strings.Contains(strings.Join(cmd.Args, " "), "status") {
		io.WriteString(stdout, "account-processor  RUNNING  pid 3, uptime 0:01:00\n")
	}
	return nil, nil
}

func (f *fakeContainerTools) ran(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.commands {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func newRebuildServer(t *testing.T, tools *fakeContainerTools) *Server {
	t.Helper()
	stateDir := t.TempDir()
	cfg := &config.Config{StateDir: stateDir, TargetContainerName: "payram"}
	mgr := backup.NewManager(backup.Config{StateDir: stateDir, TargetContainerName: "payram"}, &backup.RealExecutor{}, logger.StdLogger())
	mgr.Runner = tools
	mgr.ContainerExec = tools
	return &Server{
		config: cfg, jobStore: jobs.NewStore(stateDir), backupManager: mgr,
		// The install key is read from the container; here it is a fixed one.
		installKey: func(context.Context) (string, error) { return testInstallKey, nil },
		now:        func() time.Time { return time.Unix(callTestTime, 0) },
	}
}

const (
	testInstallKey = "test-install-key-0123456789abcdef"
	callTestTime   = 1780000000
)

// deriveCallKey is the key core derives: HKDF-SHA256 of the install key (no salt),
// info "payram/updater-call/v1", 32 bytes. Computed here with the primitives
// directly, so a mistake in the updater's own derivation would show.
func deriveCallKey(t *testing.T, installKey string) []byte {
	t.Helper()
	key, err := hkdf.Key(sha256.New, []byte(installKey), nil, "payram/updater-call/v1", 32)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// sign is core's side: hex HMAC-SHA256 over METHOD, PATH, TIMESTAMP and the
// hex SHA-256 of the body, one per line.
func sign(t *testing.T, installKey, method, path string, timestamp int64, body []byte) string {
	t.Helper()
	sum := sha256.Sum256(body)
	mac := hmac.New(sha256.New, deriveCallKey(t, installKey))
	fmt.Fprintf(mac, "%s\n%s\n%d\n%s", method, path, timestamp, hex.EncodeToString(sum[:]))
	return hex.EncodeToString(mac.Sum(nil))
}

// signedRequest is a call as core sends it. body is what is sent; signedBody
// is what the signature covers (the same, unless a test tampers).
func signedRequest(t *testing.T, key string, timestamp int64, body, signedBody []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/upgrade/fingerprints-rebuild", bytes.NewReader(body))
	req.Header.Set("X-Payram-Call-Timestamp", fmt.Sprint(timestamp))
	req.Header.Set("X-Payram-Call-Signature", sign(t, key, http.MethodPost, "/upgrade/fingerprints-rebuild", timestamp, signedBody))
	return req
}

func validRequest(t *testing.T) *http.Request {
	return signedRequest(t, testInstallKey, callTestTime, []byte("{}"), []byte("{}"))
}

type rebuildAnswer struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
	Error  string `json:"error"`
}

func callRebuild(t *testing.T, srv *Server, req *http.Request) (int, rebuildAnswer) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.HandleUpgradeFingerprintsRebuild()(rec, req)
	var answer rebuildAnswer
	if rec.Code != http.StatusMethodNotAllowed {
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("the answer is not JSON (%d): %q", rec.Code, rec.Body.String())
		}
	}
	return rec.Code, answer
}

func TestHandleUpgradeFingerprintsRebuild_RunsTheCommandAndReturnsItsLine(t *testing.T) {
	tools := &fakeContainerTools{}
	srv := newRebuildServer(t, tools)

	code, answer := callRebuild(t, srv, validRequest(t))
	if code != http.StatusOK || !answer.OK || answer.Error != "" {
		t.Fatalf("answer = %d %+v", code, answer)
	}
	if !strings.HasPrefix(answer.Output, rebuildJSONLine) {
		t.Errorf("output = %q, want core's JSON line", answer.Output)
	}
	if !tools.ran("exec payram /payram fingerprints rebuild") || !tools.ran("supervisorctl restart account-processor") {
		t.Errorf("commands = %v", tools.commands)
	}
	if tools.ran("docker restart") || tools.ran(" restart payram") {
		t.Errorf("the container must not be restarted: %v", tools.commands)
	}
	if srv.upgradeRunning.Load() {
		t.Error("the update slot must be free again")
	}
}

func TestHandleUpgradeFingerprintsRebuild_AFailedCommandIsAnErrorAnswer(t *testing.T) {
	tools := &fakeContainerTools{rebuildErr: "rebuild: database is read-only"}
	srv := newRebuildServer(t, tools)

	code, answer := callRebuild(t, srv, validRequest(t))
	if code != http.StatusInternalServerError || answer.OK || !strings.Contains(answer.Error, "database is read-only") {
		t.Fatalf("answer = %d %+v", code, answer)
	}
	if tools.ran("supervisorctl") {
		t.Errorf("no program is restarted after a failed rebuild: %v", tools.commands)
	}
}

func TestHandleUpgradeFingerprintsRebuild_RefusesWhileAJobRuns(t *testing.T) {
	t.Run("an update holds the slot", func(t *testing.T) {
		tools := &fakeContainerTools{}
		srv := newRebuildServer(t, tools)
		if err := srv.claimUpgradeSlot(); err != nil {
			t.Fatal(err)
		}
		code, answer := callRebuild(t, srv, validRequest(t))
		if code != http.StatusConflict || answer.OK || answer.Error == "" || len(tools.commands) != 0 {
			t.Fatalf("answer = %d %+v, commands %v", code, answer, tools.commands)
		}
		if !srv.upgradeRunning.Load() {
			t.Error("a refusal must not free the slot of the update that holds it")
		}
	})
	t.Run("a job is still active on disk", func(t *testing.T) {
		tools := &fakeContainerTools{}
		srv := newRebuildServer(t, tools)
		job := jobs.NewJob("job-active", jobs.JobModeDashboard, "3.13.0")
		job.State = jobs.JobStateExecuting
		if err := srv.jobStore.Save(job); err != nil {
			t.Fatal(err)
		}
		code, answer := callRebuild(t, srv, validRequest(t))
		if code != http.StatusConflict || answer.OK || !strings.Contains(answer.Error, "job-active") || len(tools.commands) != 0 {
			t.Fatalf("answer = %d %+v, commands %v", code, answer, tools.commands)
		}
		if srv.upgradeRunning.Load() {
			t.Error("the slot taken for the check must be freed")
		}
	})
	t.Run("a rollback or restore from the command line holds the container", func(t *testing.T) {
		tools := &fakeContainerTools{}
		srv := newRebuildServer(t, tools)
		release, err := jobs.AcquireContainerLock(srv.config.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		code, answer := callRebuild(t, srv, validRequest(t))
		if code != http.StatusConflict || answer.OK || answer.Error == "" || len(tools.commands) != 0 {
			t.Fatalf("answer = %d %+v, commands %v", code, answer, tools.commands)
		}
	})
}

func TestHandleUpgradeFingerprintsRebuild_OnlyPost(t *testing.T) {
	srv := newRebuildServer(t, &fakeContainerTools{})
	if code, _ := callRebuild(t, srv, httptest.NewRequest(http.MethodGet, "/upgrade/fingerprints-rebuild", nil)); code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", code)
	}
}

// The route changes what PayRam trusts, and anything in the container or on
// the host's loopback can reach it: only a call signed with a key derived from
// the install key is accepted (X-Payram-Call-Signature, X-Payram-Call-Timestamp).
func TestHandleUpgradeFingerprintsRebuild_SignatureTestVector(t *testing.T) {
	// The same vector is in the report for core's sender to reproduce.
	sig := sign(t, testInstallKey, http.MethodPost, "/upgrade/fingerprints-rebuild", callTestTime, []byte("{}"))
	if sig != "28cca1c06fc9b546b643962bacf9dc9646a1c34edd9edf509fe1c9e97053af8b" {
		t.Fatalf("signature = %s", sig)
	}
}

func TestHandleUpgradeFingerprintsRebuild_OnlyASignedCallIsAccepted(t *testing.T) {
	body := []byte("{}")
	tests := []struct {
		name    string
		req     func() *http.Request
		install func(context.Context) (string, error) // nil keeps the right key
	}{
		{"no headers", func() *http.Request {
			return httptest.NewRequest(http.MethodPost, "/upgrade/fingerprints-rebuild", bytes.NewReader(body))
		}, nil},
		{"no signature", func() *http.Request {
			r := validRequest(t)
			r.Header.Del("X-Payram-Call-Signature")
			return r
		}, nil},
		{"no timestamp", func() *http.Request {
			r := validRequest(t)
			r.Header.Del("X-Payram-Call-Timestamp")
			return r
		}, nil},
		{"signature that is not hex", func() *http.Request {
			r := validRequest(t)
			r.Header.Set("X-Payram-Call-Signature", "not-hex")
			return r
		}, nil},
		{"body other than the one signed", func() *http.Request {
			return signedRequest(t, testInstallKey, callTestTime, []byte(`{"all":true}`), body)
		}, nil},
		{"another path", func() *http.Request {
			r := validRequest(t)
			r.URL.Path = "/upgrade/run"
			return r
		}, nil},
		{"older than the window", func() *http.Request {
			return signedRequest(t, testInstallKey, callTestTime-61, body, body)
		}, nil},
		{"further ahead than the window", func() *http.Request {
			return signedRequest(t, testInstallKey, callTestTime+61, body, body)
		}, nil},
		{"signed with another key", func() *http.Request {
			return signedRequest(t, "some-other-install-key-abcdef012345", callTestTime, body, body)
		}, nil},
		{"the install key cannot be read", validRequestFunc(t), func(context.Context) (string, error) {
			return "", errors.New("exec failed: " + testInstallKey)
		}},
		{"the install key file is empty", validRequestFunc(t), func(context.Context) (string, error) { return "", nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tools := &fakeContainerTools{}
			srv := newRebuildServer(t, tools)
			if tc.install != nil {
				srv.installKey = tc.install
			}
			rec := httptest.NewRecorder()
			srv.HandleUpgradeFingerprintsRebuild()(rec, tc.req())
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			var answer rebuildAnswer
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || answer.OK || answer.Error != "The call was not accepted." {
				t.Errorf("the answer must be the same generic words every time: %q", rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), testInstallKey) {
				t.Error("the key must never be in an answer")
			}
			if len(tools.commands) != 0 {
				t.Errorf("nothing may run for an unsigned call: %v", tools.commands)
			}
			if srv.upgradeRunning.Load() {
				t.Error("a refused call must not hold the update slot")
			}
		})
	}
}

func validRequestFunc(t *testing.T) func() *http.Request {
	return func() *http.Request { return validRequest(t) }
}

func TestHandleUpgradeFingerprintsRebuild_ASignedCallWorksOnceInsideTheWindow(t *testing.T) {
	tools := &fakeContainerTools{}
	srv := newRebuildServer(t, tools)

	if code, answer := callRebuild(t, srv, validRequest(t)); code != http.StatusOK || !answer.OK {
		t.Fatalf("the signed call = %d %+v", code, answer)
	}
	// The same signature again, inside the window, is a replay.
	if code, answer := callRebuild(t, srv, validRequest(t)); code != http.StatusUnauthorized || answer.OK {
		t.Fatalf("the replay = %d %+v", code, answer)
	}
	rebuilds := 0
	for _, c := range tools.commands {
		if strings.Contains(c, "fingerprints rebuild") {
			rebuilds++
		}
	}
	if rebuilds != 1 {
		t.Errorf("the command ran %d times, want 1", rebuilds)
	}
	// A new signature (another second) is a new call.
	srv.now = func() time.Time { return time.Unix(callTestTime+1, 0) }
	next := signedRequest(t, testInstallKey, callTestTime+1, []byte("{}"), []byte("{}"))
	if code, answer := callRebuild(t, srv, next); code != http.StatusOK || !answer.OK {
		t.Fatalf("a fresh signed call = %d %+v", code, answer)
	}
	// Once the window has passed, the first signature is stale, not a replay.
	srv.now = func() time.Time { return time.Unix(callTestTime+200, 0) }
	if code, _ := callRebuild(t, srv, validRequest(t)); code != http.StatusUnauthorized {
		t.Fatalf("a signature older than the window = %d, want 401", code)
	}
}

func TestHandleUpgradeFingerprintsRebuild_AWrongSignatureIsNotRememberedAsAReplay(t *testing.T) {
	// A forged call must not be able to use up the real call's signature.
	srv := newRebuildServer(t, &fakeContainerTools{})
	forged := validRequest(t)
	forged.Body = io.NopCloser(strings.NewReader(`{"tampered":true}`))
	if code, _ := callRebuild(t, srv, forged); code != http.StatusUnauthorized {
		t.Fatalf("forged = %d", code)
	}
	if code, answer := callRebuild(t, srv, validRequest(t)); code != http.StatusOK || !answer.OK {
		t.Fatalf("the real call after a forged one = %d %+v", code, answer)
	}
}

// An install key that is empty, or cannot be read, must never be a key: a
// caller who signs with the key derived from "" (anyone can) would otherwise
// be accepted. Each case signs with the key the broken reader would give.
func TestHandleUpgradeFingerprintsRebuild_AnEmptyOrUnreadableKeyIsNeverAKey(t *testing.T) {
	body := []byte("{}")
	tests := []struct {
		name      string
		installer func(context.Context) (string, error)
		signedBy  string // the install key the caller signs with
	}{
		{"empty key, signed with the key derived from the empty key", func(context.Context) (string, error) { return "", nil }, ""},
		{"read error with no key", func(context.Context) (string, error) { return "", errors.New("exec failed") }, ""},
		{"read error with a key that would match", func(context.Context) (string, error) { return testInstallKey, errors.New("exec failed") }, testInstallKey},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tools := &fakeContainerTools{}
			srv := newRebuildServer(t, tools)
			srv.installKey = tc.installer
			code, answer := callRebuild(t, srv, signedRequest(t, tc.signedBy, callTestTime, body, body))
			if code != http.StatusUnauthorized || answer.OK || answer.Error != "The call was not accepted." {
				t.Fatalf("answer = %d %+v, want the generic 401", code, answer)
			}
			if len(tools.commands) != 0 {
				t.Errorf("the command must never run: %v", tools.commands)
			}
		})
	}
}
