package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/cli"
	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/selfupdate"
)

// selfUpdateServer is a Server whose policy names updaterLatest and whose
// self-update downloads from an address that does not answer (so a started
// self-update fails at once, before anything runs).
func selfUpdateServer(t *testing.T, version, updaterLatest string) *Server {
	t.Helper()
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "policy.json")
	body := `{"latest":"3.14.0","releases":["3.14.0"]` + `,"updater_latest":"` + updaterLatest + `"}`
	if err := os.WriteFile(policyPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m := selfupdate.NewManager(filepath.Join(dir, "state"), version)
	m.ReleaseBaseURL = "http://127.0.0.1:1"
	m.PublicKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	m.PollEvery = 10 * time.Millisecond
	return &Server{
		config:     &config.Config{PolicyURL: policyPath, FetchTimeoutSeconds: 5, UpdaterVersion: version},
		jobStore:   jobs.NewStore(filepath.Join(dir, "jobs")),
		selfUpdate: m,
		installKey: func(context.Context) (string, error) { return testInstallKey, nil },
		now:        func() time.Time { return time.Unix(callTestTime, 0) },
	}
}

func markSelfUpdateRunning(t *testing.T, s *Server) {
	t.Helper()
	now := time.Now().UTC()
	data, _ := json.Marshal(selfupdate.Record{State: selfupdate.StateRunning, FromVersion: "v0.3.1", ToVersion: "v0.4.0", StartedAt: &now})
	if err := os.MkdirAll(s.selfUpdate.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.selfUpdate.StateDir, "self-update.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// postUpdaterUpdate makes core's call: body {} signed with the install key.
func postUpdaterUpdate(t *testing.T, s *Server) (int, map[string]string) {
	t.Helper()
	body := []byte("{}")
	r := httptest.NewRequest(http.MethodPost, "/updater/update", bytes.NewReader(body))
	r.Header.Set(callTimestampHeader, strconv.FormatInt(callTestTime, 10))
	r.Header.Set(callSignatureHeader, sign(t, testInstallKey, http.MethodPost, "/updater/update", callTestTime, body))
	return sendUpdaterUpdate(s, r)
}

func sendUpdaterUpdate(s *Server, r *http.Request) (int, map[string]string) {
	w := httptest.NewRecorder()
	s.HandleUpdaterUpdate()(w, r)
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

// Only core (signed with the install key) or root's CLI (its token) may make
// the updater replace itself; an unsigned call from an allowed address may not.
func TestHandleUpdaterUpdate_OnlyCoreOrRootsCLI(t *testing.T) {
	refused := map[string]func(*http.Request){
		"unsigned": func(*http.Request) {},
		"signed with another key": func(r *http.Request) {
			r.Header.Set(callTimestampHeader, strconv.FormatInt(callTestTime, 10))
			r.Header.Set(callSignatureHeader, sign(t, "another-install-key", http.MethodPost, "/updater/update", callTestTime, []byte("{}")))
		},
		"signed for another path": func(r *http.Request) {
			r.Header.Set(callTimestampHeader, strconv.FormatInt(callTestTime, 10))
			r.Header.Set(callSignatureHeader, sign(t, testInstallKey, http.MethodPost, "/upgrade/fingerprints-rebuild", callTestTime, []byte("{}")))
		},
		"wrong CLI token": func(r *http.Request) { r.Header.Set(cli.TokenHeader, "not-the-token") },
	}
	for name, prepare := range refused {
		s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
		s.cliToken = "root-token"
		r := httptest.NewRequest(http.MethodPost, "/updater/update", strings.NewReader("{}"))
		r.RemoteAddr = "127.0.0.1:5000"
		prepare(r)
		if code, body := sendUpdaterUpdate(s, r); code != http.StatusUnauthorized || body["error"] != callRefused {
			t.Errorf("%s: got %d %v", name, code, body)
		}
		if s.selfUpdate.Status().State != selfupdate.StateIdle {
			t.Errorf("%s: a refused call started a self-update", name)
		}
	}

	s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
	s.cliToken = "root-token"
	r := httptest.NewRequest(http.MethodPost, "/updater/update", strings.NewReader("{}"))
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set(cli.TokenHeader, "root-token")
	if code, body := sendUpdaterUpdate(s, r); code != http.StatusAccepted || body["toVersion"] != "v0.4.0" {
		t.Fatalf("root's CLI: got %d %v", code, body)
	}
	waitSelfUpdateDone(t, s)
}

// waitSelfUpdateDone waits for a started self-update to end, so it does not
// outlive the test's temporary folder.
func waitSelfUpdateDone(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for s.selfUpdate.IsRunning() {
		if time.Now().After(deadline) {
			t.Fatal("the self-update did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHandleUpdaterStatus(t *testing.T) {
	s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
	w := httptest.NewRecorder()
	s.HandleUpdaterStatus()(w, httptest.NewRequest(http.MethodGet, "/updater/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// Core and the dashboard read these names.
	if got["version"] != "v0.3.1" || got["latest"] != "v0.4.0" || got["updateAvailable"] != true {
		t.Fatalf("got %s", w.Body)
	}
	self, _ := got["selfUpdate"].(map[string]any)
	if self["state"] != "idle" {
		t.Fatalf("selfUpdate = %v", got["selfUpdate"])
	}

	upToDate := selfUpdateServer(t, "v0.4.0", "v0.4.0")
	w = httptest.NewRecorder()
	upToDate.HandleUpdaterStatus()(w, httptest.NewRequest(http.MethodGet, "/updater/status", nil))
	if !strings.Contains(w.Body.String(), `"updateAvailable":false`) {
		t.Fatalf("up to date: %s", w.Body)
	}
}

func TestHandleUpdaterUpdate_Starts(t *testing.T) {
	s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
	code, body := postUpdaterUpdate(t, s)
	if code != http.StatusAccepted || body["state"] != "running" || body["toVersion"] != "v0.4.0" {
		t.Fatalf("got %d %v", code, body)
	}
	if s.upgradeRunning.Load() {
		t.Fatal("the update slot was kept after the self-update was recorded")
	}
	// The download address does not answer: it fails before running anything.
	waitSelfUpdateDone(t, s)
	if r := s.selfUpdate.Status(); r.State != selfupdate.StateFailed || !strings.Contains(r.Error, "Nothing was changed") {
		t.Fatalf("got %+v", r)
	}
}

func TestHandleUpdaterUpdate_Refuses(t *testing.T) {
	t.Run("while a PayRam update runs", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
		if err := s.claimUpgradeSlot(); err != nil {
			t.Fatal(err)
		}
		if code, body := postUpdaterUpdate(t, s); code != http.StatusConflict || body["code"] != "UPDATE_RUNNING" || body["error"] == "" {
			t.Fatalf("got %d %v", code, body)
		}
		if s.selfUpdate.Status().State != selfupdate.StateIdle {
			t.Fatal("a refused request changed the self-update state")
		}
	})
	t.Run("while an interrupted update waits for its repair", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
		job := jobs.NewJob("job-1", jobs.JobModeDashboard, "3.14.0")
		job.State = jobs.JobStateExecuting
		if err := s.jobStore.Save(job); err != nil {
			t.Fatal(err)
		}
		if code, body := postUpdaterUpdate(t, s); code != http.StatusConflict || body["code"] != "UPDATE_RUNNING" || body["error"] == "" {
			t.Fatalf("got %d %v", code, body)
		}
		if s.upgradeRunning.Load() {
			t.Fatal("the slot was kept")
		}
	})
	t.Run("while a self-update runs", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
		markSelfUpdateRunning(t, s)
		if code, body := postUpdaterUpdate(t, s); code != http.StatusConflict || body["code"] != "SELF_UPDATE_RUNNING" {
			t.Fatalf("got %d %v", code, body)
		}
	})
	t.Run("when already on the latest release", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.4.0", "v0.4.0")
		if code, body := postUpdaterUpdate(t, s); code != http.StatusConflict || body["code"] != "UP_TO_DATE" || !strings.Contains(body["error"], "No newer updater release") {
			t.Fatalf("got %d %v", code, body)
		}
	})
	t.Run("when the policy names no updater release", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.3.1", "")
		if code, body := postUpdaterUpdate(t, s); code != http.StatusConflict || body["code"] != "UP_TO_DATE" || !strings.Contains(body["error"], "No newer updater release") {
			t.Fatalf("got %d %v", code, body)
		}
	})
	t.Run("GET is not allowed", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
		w := httptest.NewRecorder()
		s.HandleUpdaterUpdate()(w, httptest.NewRequest(http.MethodGet, "/updater/update", nil))
		if w.Code != http.StatusMethodNotAllowed || !strings.Contains(w.Body.String(), `"code":"METHOD_NOT_ALLOWED"`) {
			t.Fatalf("got %d %s", w.Code, w.Body)
		}
		w = httptest.NewRecorder()
		s.HandleUpdaterStatus()(w, httptest.NewRequest(http.MethodPost, "/updater/status", nil))
		if w.Code != http.StatusMethodNotAllowed || !strings.Contains(w.Body.String(), `"code":"METHOD_NOT_ALLOWED"`) {
			t.Fatalf("status: got %d %s", w.Code, w.Body)
		}
	})
	t.Run("when the policy names a tag that is not a release", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.3.1", "v0.4.0-test")
		if code, body := postUpdaterUpdate(t, s); code != http.StatusBadGateway || body["code"] != "POLICY_UNAVAILABLE" || !strings.Contains(body["error"], "vMAJOR.MINOR.PATCH") {
			t.Fatalf("got %d %v", code, body)
		}
		if s.selfUpdate.Status().State != selfupdate.StateIdle {
			t.Fatal("a refused request changed the self-update state")
		}
	})
	t.Run("when the state cannot be saved", func(t *testing.T) {
		s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
		// The state folder is a file, so nothing can be written in it.
		if err := os.WriteFile(s.selfUpdate.StateDir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, body := postUpdaterUpdate(t, s); code != http.StatusInternalServerError || body["code"] != "STATE_UNAVAILABLE" || !strings.Contains(body["error"], "did not start") {
			t.Fatalf("got %d %v", code, body)
		}
		if s.upgradeRunning.Load() {
			t.Fatal("the slot was kept")
		}
	})
}

// During a policy outage a status poll reuses the failure for a minute
// instead of fetching again; starting a self-update always fetches.
func TestUpdaterLatestRelease_CachesFailures(t *testing.T) {
	hits := 0
	policySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer policySrv.Close()
	s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
	s.config.PolicyURL = policySrv.URL + "/policy.json"
	for i := 0; i < 3; i++ {
		if _, err := s.updaterLatestRelease(context.Background(), false); err == nil {
			t.Fatal("a failed fetch was not reported")
		}
	}
	if hits != 1 {
		t.Fatalf("status polls fetched the policy %d times during an outage, want 1", hits)
	}
	if _, err := s.updaterLatestRelease(context.Background(), true); err == nil || hits != 2 {
		t.Fatalf("a fresh read must fetch: err %v, hits %d", err, hits)
	}
}

// No PayRam update (dashboard, CLI, auto-update or repair) starts while the
// updater is replacing itself.
func TestClaimUpgradeSlot_RefusedWhileTheUpdaterUpdatesItself(t *testing.T) {
	s := selfUpdateServer(t, "v0.3.1", "v0.4.0")
	markSelfUpdateRunning(t, s)
	if err := s.claimUpgradeSlot(); !errors.Is(err, errSelfUpdating) {
		t.Fatalf("claimUpgradeSlot = %v, want errSelfUpdating", err)
	}
	if s.upgradeRunning.Load() {
		t.Fatal("the refused claim kept the slot")
	}
}
