package http

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/autoupdate"
	"github.com/payram/payram-updater/internal/backup"
	"github.com/payram/payram-updater/internal/cli"
	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
	"github.com/payram/payram-updater/internal/policy"
)

const autoPolicy = `{"sequence":5,"latest":"3.15.0","updater_api_init_version":"1.9.6","releases":["3.15.0","3.14.0"],
 "release_info":{"3.15.0":{"auto_update":"allowed","summary":"New.","notes_url":"https://docs.payram.com/n","published_at":"2027-01-20T10:00:00Z"}}}`

// autoUpdateRig is a server whose policy is served and signed by the test.
// Docker is missing, so an update that starts ends before it changes anything.
type autoUpdateRig struct {
	*Server
	policy  atomic.Value // string
	signed  atomic.Bool
	fetches atomic.Int32
	clock   time.Time
}

func newAutoUpdateRig(t *testing.T, enabled bool) *autoUpdateRig {
	t.Helper()
	public, private, _ := ed25519.GenerateKey(nil)
	rig := &autoUpdateRig{clock: time.Now().UTC()}
	rig.policy.Store(autoPolicy)
	rig.signed.Store(true)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := []byte(rig.policy.Load().(string))
		switch r.URL.Path {
		case "/policy.json":
			rig.fetches.Add(1)
			_, _ = w.Write(body)
		case "/policy.json.sig":
			if !rig.signed.Load() {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(base64.StdEncoding.EncodeToString(ed25519.Sign(private, policy.SignedMessage(body)))))
		case "/manifest.json":
			_, _ = w.Write([]byte(`{"image":{"repo":"payramapp/payram"}}`))
		}
	}))
	t.Cleanup(web.Close)

	stateDir := t.TempDir()
	if err := autoupdate.Save(filepath.Join(stateDir, autoupdate.SettingsFile), &autoupdate.Settings{AutoUpdateEnabled: enabled, Initialized: true}); err != nil {
		t.Fatal(err)
	}
	rig.Server = New(&config.Config{
		StateDir: stateDir, PolicyURL: web.URL + "/policy.json", RuntimeManifestURL: web.URL + "/manifest.json",
		FetchTimeoutSeconds: 5, DockerBin: filepath.Join(stateDir, "no-docker"), ExecutionMode: "execute", UpdaterVersion: "v0.5.0",
		TargetContainerName: "payram",
	}, jobs.NewStore(stateDir))
	rig.policySigningKey = base64.StdEncoding.EncodeToString(public)
	rig.versionLookup = func(context.Context) string { return "3.14.0" }
	rig.now = func() time.Time { return rig.clock }
	rig.installKey = func(context.Context) (string, error) { return testInstallKey, nil }
	return rig
}

func (r *autoUpdateRig) check(t *testing.T) *jobs.Job {
	t.Helper()
	r.runAutoUpdateCheck(context.Background())
	r.upgradeWg.Wait()
	job, err := r.jobStore.LoadLatest()
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func (r *autoUpdateRig) get(t *testing.T, path string, into any) {
	t.Helper()
	w := httptest.NewRecorder()
	handlers := map[string]http.HandlerFunc{"/auto-update": r.HandleAutoUpdate(), "/releases": r.HandleReleases(), "/history": r.HandleHistory()}
	handlers[path](w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), into) != nil {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
	}
}

func TestAutoUpdate_WaitsThenStartsOnceAndSaysSo(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	if job := rig.check(t); job != nil {
		t.Fatalf("started at first sight: %+v", job)
	}
	var status AutoUpdateResponse
	rig.get(t, "/auto-update", &status)
	if !status.Enabled || status.Status != autoupdate.StatusWaiting || status.Target != "3.15.0" || status.InstallAt.Before(rig.clock.Add(24*time.Hour)) {
		t.Fatalf("status %+v", status)
	}

	// Another updater process (a restart) keeps the time.
	restarted := New(rig.config, rig.jobStore)
	restarted.policySigningKey, restarted.versionLookup, restarted.now = rig.policySigningKey, rig.versionLookup, rig.now
	restarted.runAutoUpdateCheck(context.Background())
	restarted.upgradeWg.Wait()
	if job, _ := rig.jobStore.LoadLatest(); job != nil {
		t.Fatalf("a restart started it early: %+v", job)
	}

	rig.clock = status.InstallAt
	job := rig.check(t)
	if job == nil || job.Source != jobs.SourceAutomatic || job.ResolvedTarget != "3.15.0" || job.Mode != jobs.JobModeDashboard {
		t.Fatalf("at the time: %+v", job)
	}
	var history HistoryResponse
	rig.get(t, "/history", &history)
	if history.Count != 2 || history.Events[0].Status != "failed" || history.Events[0].Data["source"] != "automatic" {
		t.Fatalf("history %+v", history)
	}

	// Docker is missing: that fails before anything changed. Checks right
	// after do not start it again; a day later it is tried once more, and
	// then never again. (Jobs are stamped by the real clock, not the test's.)
	first := job.JobID
	for i, want := range []struct {
		after  time.Duration
		starts bool
	}{{time.Hour, false}, {25 * time.Hour, true}, {99 * time.Hour, false}} {
		job.UpdatedAt = rig.clock
		if err := rig.jobStore.Save(job); err != nil {
			t.Fatal(err)
		}
		before := job.JobID
		rig.clock = rig.clock.Add(want.after)
		if job = rig.check(t); (job.JobID != before) != want.starts {
			t.Fatalf("check %d: started %v, want %v", i, job.JobID != before, want.starts)
		}
	}
	if job.JobID == first {
		t.Fatal("it was never tried again")
	}
}

func TestAutoUpdate_NeverFromAPolicyThatIsNotSigned(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	rig.clock = rig.clock.Add(48 * time.Hour)

	rig.signed.Store(false)
	if job := rig.check(t); job != nil {
		t.Fatalf("no signature: %+v", job)
	}
	var status AutoUpdateResponse
	rig.get(t, "/auto-update", &status)
	if status.Status != autoupdate.StatusUntrusted || strings.Contains(status.Reason, "policy") {
		t.Fatalf("status %+v", status)
	}

	rig.signed.Store(true)
	rig.policySigningKey = ""
	if policy.SigningPublicKey == "" {
		if job := rig.check(t); job != nil {
			t.Fatalf("no key built in: %+v", job)
		}
	}
	// The dashboard's button does not need the signature.
	if plan := rig.PlanUpgrade(context.Background(), jobs.JobModeDashboard, "latest", "3.14.0"); plan.State != jobs.JobStateReady {
		t.Fatalf("the button: %+v", plan)
	}
}

func TestAutoUpdate_OlderSignedPolicyIsRefused(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	rig.policy.Store(strings.Replace(autoPolicy, `"sequence":5`, `"sequence":4`, 1))
	rig.clock = rig.clock.Add(48 * time.Hour)
	if job := rig.check(t); job != nil {
		t.Fatalf("started from an older policy: %+v", job)
	}
}

func TestAutoUpdate_NotWhilePayRamIsDown(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	rig.clock = rig.clock.Add(48 * time.Hour)
	rig.versionLookup = func(context.Context) string { return "" }
	if job := rig.check(t); job != nil {
		t.Fatalf("started with PayRam down: %+v", job)
	}
}

func TestAutoUpdate_NeverOverAnActiveJobOrAHeldSlot(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	rig.clock = rig.clock.Add(48 * time.Hour)

	if err := rig.claimUpgradeSlot(); err != nil {
		t.Fatal(err)
	}
	if job := rig.check(t); job != nil {
		t.Fatalf("started while the slot was held: %+v", job)
	}
	rig.releaseUpgradeSlot()

	interrupted := jobs.NewJob("job-interrupted", jobs.JobModeDashboard, "3.10.0")
	interrupted.State = jobs.JobStateVerifying
	if err := rig.jobStore.Save(interrupted); err != nil {
		t.Fatal(err)
	}
	if job := rig.check(t); job.JobID != "job-interrupted" {
		t.Fatalf("started %s over the interrupted update", job.JobID)
	}
	if rig.upgradeRunning.Load() {
		t.Fatal("the update slot was kept after skipping")
	}
}

func TestAutoUpdate_OffFetchesNothing(t *testing.T) {
	rig := newAutoUpdateRig(t, false)
	rig.check(t)
	var status AutoUpdateResponse
	rig.get(t, "/auto-update", &status)
	if status.Enabled || status.Status != autoupdate.StatusOff || rig.fetches.Load() != 0 {
		t.Fatalf("status %+v after %d fetches", status, rig.fetches.Load())
	}
}

func (r *autoUpdateRig) postSettings(body string, prepare func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/auto-update/settings", strings.NewReader(body))
	prepare(req)
	w := httptest.NewRecorder()
	r.HandleAutoUpdateSettings()(w, req)
	return w
}

func TestAutoUpdateSettings_OnlyCoreOrRootMayChangeThem(t *testing.T) {
	rig := newAutoUpdateRig(t, false)
	rig.cliToken = "root-token"
	signed := func(body, key string) func(*http.Request) {
		return func(r *http.Request) {
			at := rig.clock.Unix()
			r.Header.Set(callTimestampHeader, strconv.FormatInt(at, 10))
			r.Header.Set(callSignatureHeader, sign(t, key, http.MethodPost, "/auto-update/settings", at, []byte(body)))
		}
	}
	on, off := `{"enabled":true}`, `{"enabled":false}`
	for name, prepare := range map[string]func(*http.Request){
		"unsigned":                func(*http.Request) {},
		"signed with another key": signed(on, "other"),
		"signed for another body": signed(off, testInstallKey),
		"wrong token":             func(r *http.Request) { r.RemoteAddr = "127.0.0.1:4000"; r.Header.Set(cli.TokenHeader, "x") },
	} {
		if w := rig.postSettings(on, prepare); w.Code != http.StatusUnauthorized || rig.autoUpdateEnabled() {
			t.Fatalf("%s: %d, enabled %v", name, w.Code, rig.autoUpdateEnabled())
		}
	}

	w := rig.postSettings(on, signed(on, testInstallKey))
	var status AutoUpdateResponse
	if json.Unmarshal(w.Body.Bytes(), &status) != nil || w.Code != http.StatusOK || !status.Enabled || status.Status != autoupdate.StatusWaiting {
		t.Fatalf("core turns it on: %d %s", w.Code, w.Body)
	}
	root := func(r *http.Request) {
		r.RemoteAddr = "127.0.0.1:4000"
		r.Header.Set(cli.TokenHeader, "root-token")
	}
	if w := rig.postSettings(`{}`, root); w.Code != http.StatusBadRequest || !rig.autoUpdateEnabled() {
		t.Fatalf("no value: %d", w.Code)
	}
	if w := rig.postSettings(off, root); w.Code != http.StatusOK || rig.autoUpdateEnabled() {
		t.Fatalf("root turns it off: %d", w.Code)
	}
	// Off, the wait is forgotten but the policy's sequence is not.
	state, err := autoupdate.LoadState(autoupdate.StatePath(rig.config.StateDir))
	if err != nil || !state.AllowedSince.IsZero() || state.Target != "" || state.Sequence != 5 {
		t.Fatalf("state after off: %+v", state)
	}
	var history HistoryResponse
	rig.get(t, "/history", &history)
	if history.Count != 2 || history.Events[1].Message != "Automatic updates turned on" {
		t.Fatalf("history %+v", history)
	}
}

// A state that cannot be saved could not keep the wait or count attempts.
func TestAutoUpdate_NothingStartsWhenItsStateCannotBeSaved(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	if err := os.Mkdir(autoupdate.StatePath(rig.config.StateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		rig.clock = rig.clock.Add(48 * time.Hour)
		if job := rig.check(t); job != nil {
			t.Fatalf("started: %+v", job)
		}
	}
}

func TestReleases(t *testing.T) {
	rig := newAutoUpdateRig(t, false)
	var got ReleasesResponse
	rig.get(t, "/releases", &got)
	if got.CurrentVersion != "3.14.0" || got.Latest != "3.15.0" || len(got.Releases) != 1 {
		t.Fatalf("%+v", got)
	}
	if r := got.Releases[0]; !r.IsNewer || !r.AutoUpdate || r.Summary != "New." || r.NotesURL != "https://docs.payram.com/n" {
		t.Fatalf("%+v", r)
	}
	// Once installed it stays listed: the history links to its notes.
	rig.versionLookup = func(context.Context) string { return "3.15.0" }
	rig.get(t, "/releases", &got)
	if len(got.Releases) != 1 || got.Releases[0].IsNewer {
		t.Fatalf("%+v", got)
	}
}

// What an update's end means outlives the job record, which the next job (or
// `payram-updater sync`) overwrites.
func TestAutoUpdate_APauseOutlivesTheNextJob(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	failed := &jobs.Job{JobID: "job-1", Source: jobs.SourceAutomatic, State: jobs.JobStateFailed, RequestedTarget: "3.15.0", ResolvedTarget: "3.15.0",
		FailureCode: jobs.FailureUpgradeMoneyMoved, CauseCode: "HEALTHCHECK_FAILED"}
	rig.noteUpdateEnded(failed)
	for name, job := range map[string]*jobs.Job{
		"sync":               {JobID: "job-2", State: jobs.JobStateReady, ResolvedTarget: "3.14.0"},
		"a failed owner try": {JobID: "job-3", State: jobs.JobStateFailed, ResolvedTarget: "3.15.0", FailureCode: "DISK_SPACE_LOW", UpdatedAt: rig.clock},
	} {
		if err := rig.jobStore.Save(job); err != nil {
			t.Fatal(err)
		}
		rig.clock = rig.clock.Add(72 * time.Hour)
		if got := rig.check(t); got.JobID != job.JobID {
			t.Fatalf("%s: started %+v", name, got)
		}
	}
	rig.noteUpdateEnded(&jobs.Job{State: jobs.JobStateReady, Source: jobs.SourceOwner, ResolvedTarget: "3.14.0"})
	if state, err := autoupdate.LoadState(autoupdate.StatePath(rig.config.StateDir)); err != nil || state.NeedsPerson {
		t.Fatal("an update the owner started succeeded, and it is still blocked")
	}
}

func TestAutoUpdate_SaysWhyItCouldNotStart(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	rig.clock = rig.clock.Add(48 * time.Hour)
	rig.config.RuntimeManifestURL = "http://127.0.0.1:1/manifest.json"
	if job := rig.check(t); job != nil {
		t.Fatalf("started without a manifest: %+v", job)
	}
	var status AutoUpdateResponse
	rig.get(t, "/auto-update", &status)
	if status.Status != autoupdate.StatusCheckFailed || !strings.Contains(status.Reason, "could not be prepared") {
		t.Fatalf("%+v", status)
	}
}

func TestAutoUpdate_ACancelledLookIsNotRemembered(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	rig.autoUpdateStatus(gone)
	var status AutoUpdateResponse
	rig.get(t, "/auto-update", &status)
	if status.Status != autoupdate.StatusWaiting {
		t.Fatalf("the next one sees %+v", status)
	}
}

// A damaged state may have held a pause: it blocks, is not written over, and
// the setting can still be turned off.
func TestAutoUpdate_ADamagedStateBlocks(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	path := autoupdate.StatePath(rig.config.StateDir)
	if err := os.WriteFile(path, []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rig.clock = rig.clock.Add(72 * time.Hour)
		if job := rig.check(t); job != nil {
			t.Fatalf("started: %+v", job)
		}
	}
	rig.noteUpdateEnded(&jobs.Job{State: jobs.JobStateReady, ResolvedTarget: "3.14.0"})
	if err := rig.setAutoUpdateEnabled(false); err != nil || rig.autoUpdateEnabled() {
		t.Fatalf("could not be turned off: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "{half" {
		t.Fatalf("written over: %s", data)
	}
}

// setup_payram.sh leaves a marker while it moves PayRam's data back; as long
// as it is there the data is in two places.
func TestInstallerIsPuttingDataBack(t *testing.T) {
	home := t.TempDir()
	state := &container.RuntimeState{Mounts: []container.Mount{{Type: "bind", Source: filepath.Join(home, ".payram-core"), Destination: "/root/payram"}}}
	if installerIsPuttingDataBack(state) {
		t.Fatal("no marker")
	}
	if err := os.MkdirAll(filepath.Join(home, ".payraminfo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, installerPuttingBackMarker), []byte("/backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !installerIsPuttingDataBack(state) {
		t.Fatal("the marker was not seen")
	}
	if installerIsPuttingDataBack(&container.RuntimeState{}) {
		t.Fatal("a container without a data mount has no installer folder")
	}
}

// "Installs now" was shown for up to an hour, because the loop looked on the
// hour and not at the time the merchant was told.
func TestAutoUpdate_LooksAtThePromisedTime(t *testing.T) {
	now := time.Now().UTC()
	for name, c := range map[string]struct {
		decision autoupdate.Decision
		want     time.Duration
	}{
		"far away":        {autoupdate.Decision{Status: autoupdate.StatusWaiting, InstallAt: now.Add(20 * time.Hour)}, autoupdate.CheckEvery},
		"within the hour": {autoupdate.Decision{Status: autoupdate.StatusWaiting, InstallAt: now.Add(7 * time.Minute)}, 7 * time.Minute},
		"just passed":     {autoupdate.Decision{Status: autoupdate.StatusRetryScheduled, InstallAt: now.Add(-time.Minute)}, time.Second},
		"could not look":  {autoupdate.Decision{Status: autoupdate.StatusCheckFailed}, autoUpdateDecisionFor},
		"nothing to do":   {autoupdate.Decision{Status: autoupdate.StatusUpToDate}, autoupdate.CheckEvery},
		"off":             {autoupdate.Decision{Status: autoupdate.StatusOff}, autoupdate.CheckEvery},
	} {
		if got := nextAutoUpdateCheck(c.decision, now); got != c.want {
			t.Errorf("%s: next check in %s, want %s", name, got, c.want)
		}
	}
}

// An update that ended wakes the loop once; a start that failed does not, or
// the loop would try without a pause.
func TestAutoUpdate_AnEndedUpdateWakesTheLoop(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	rig.clock = rig.clock.Add(48 * time.Hour)
	if job := rig.check(t); job == nil {
		t.Fatal("the update did not start")
	}
	if len(rig.autoUpdate.wake) != 1 {
		t.Fatal("the ended update did not wake the loop")
	}

	rig = newAutoUpdateRig(t, true)
	rig.check(t)
	rig.clock = rig.clock.Add(48 * time.Hour)
	rig.config.RuntimeManifestURL = "http://127.0.0.1:1/manifest.json"
	if next := rig.runAutoUpdateCheck(context.Background()); next != autoUpdateDecisionFor || len(rig.autoUpdate.wake) != 0 {
		t.Fatalf("next check in %s, woken %d times", next, len(rig.autoUpdate.wake))
	}
}

// After a reboot the first look comes before PayRam answers; the dashboard
// must not go on saying so once it does.
func TestAutoUpdate_NotAnsweringIsNotRemembered(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.versionLookup = func(context.Context) string { return "" }
	rig.check(t)
	var status AutoUpdateResponse
	rig.get(t, "/auto-update", &status)
	if status.Status != autoupdate.StatusCheckFailed || !strings.Contains(status.Reason, "not answering") {
		t.Fatalf("%+v", status)
	}
	rig.versionLookup = func(context.Context) string { return "3.14.0" }
	status = AutoUpdateResponse{}
	rig.get(t, "/auto-update", &status)
	if status.Status != autoupdate.StatusWaiting {
		t.Fatalf("%+v", status)
	}
}

// After a failed backup PayRam's programs were started in the order of their
// names, so before Redis, and ended FATAL while /health said ok.
func TestSupervisorctlStart_RedisFirstAndAllMustStayUp(t *testing.T) {
	dir := t.TempDir()
	log, docker := filepath.Join(dir, "log"), filepath.Join(dir, "docker")
	script := func(processor, core string) {
		body := "#!/bin/sh\nshift 2\necho \"$*\" >> " + log + "\n[ \"$2\" = status ] && printf 'account-processor " + processor + "\\npayram-core " + core + "\\nredis-server RUNNING\\n'\nexit 0\n"
		if err := os.WriteFile(docker, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s := New(&config.Config{StateDir: dir, DockerBin: docker}, jobs.NewStore(dir))
	s.programsWait = backup.ProgramsWait{RunningWithin: 50 * time.Millisecond, PollEvery: 5 * time.Millisecond}
	programs := []string{"account-processor", "payram-core", "redis-server"}

	script("RUNNING", "RUNNING")
	if err := s.supervisorctlStart(context.Background(), "payram", programs); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if !strings.HasPrefix(string(calls), "supervisorctl start redis-server\nsupervisorctl start account-processor payram-core\nsupervisorctl status\n") {
		t.Fatalf("calls:\n%s", calls)
	}

	// One worker that keeps stopping is started once more and said, but
	// PayRam is not taken offline for it.
	os.Remove(log)
	script("FATAL", "RUNNING")
	if err := s.supervisorctlStart(context.Background(), "payram", programs); err != nil {
		t.Fatalf("one worker took PayRam down: %v", err)
	}
	if calls, _ := os.ReadFile(log); strings.Count(string(calls), "supervisorctl start account-processor\n") != 1 {
		t.Fatalf("the worker was not started once more:\n%s", calls)
	}

	script("RUNNING", "FATAL")
	var down *backup.ProgramsNotRunningError
	if err := s.supervisorctlStart(context.Background(), "payram", programs); !errors.As(err, &down) || down.States["payram-core"] != "FATAL" {
		t.Fatalf("PayRam down must be an error, so that the container is restarted: %v", err)
	}
}

// The updater was killed in the middle of an automatic update and starts again.
// In the backup nothing had changed yet: tried once more. After the switch
// began, a person looks.
func TestAutoUpdate_AfterARestartInTheMiddleOfAnUpdate(t *testing.T) {
	for stage, want := range map[jobs.SwitchStage]struct {
		code   string
		status autoupdate.Status
	}{
		jobs.SwitchStageNone:     {jobs.FailureUpgradeInterrupted, autoupdate.StatusRetryScheduled},
		jobs.SwitchStagePrepared: {jobs.FailureUpgradeInterrupted, autoupdate.StatusRetryScheduled},
		jobs.SwitchStageQuiesced: {jobs.FailureUpgradeInterrupted, autoupdate.StatusRetryScheduled},
		jobs.SwitchStageStopped:  {jobs.FailureUpgradeRolledBack, autoupdate.StatusPaused},
		jobs.SwitchStageSwitched: {jobs.FailureUpgradeRolledBack, autoupdate.StatusPaused},
	} {
		t.Run("stage "+string(stage), func(t *testing.T) {
			rig := newAutoUpdateRig(t, true)
			rig.check(t)
			failed, docker, job := failedUpdateServer(t, &switchBackDatabase{now: stateAtBackup()}, "exited")
			if stage != jobs.SwitchStageSwitched {
				delete(docker.containers, "payram-previous")
				docker.containers["payram"] = &dockerContainer{image: "payramapp/payram:3.14.0", status: "running", restart: "unless-stopped"}
			}
			if stage == jobs.SwitchStageStopped {
				docker.containers["payram"].status = "exited"
			}
			rig.config.DockerBin = "true" // Docker answers
			rig.dockerRunner = &dockerexec.Runner{DockerBin: "true", Logger: logger.StdLogger()}
			rig.switchTiming, rig.switchWiring, rig.versionLabel = failed.switchTiming, failed.switchWiring, failed.versionLabel
			job.Source, job.State, job.SwitchStage = jobs.SourceAutomatic, jobs.JobStateBackingUp, stage
			job.ResolvedTarget, job.FromVersion = "3.15.0", "3.14.0"
			job.SwitchedAt = time.Time{}
			if err := rig.jobStore.Save(job); err != nil {
				t.Fatal(err)
			}

			rig.repairInterruptedUpgrade(context.Background())

			ended, _ := rig.jobStore.LoadLatest()
			var status AutoUpdateResponse
			rig.get(t, "/auto-update", &status)
			if ended.FailureCode != want.code || status.Status != want.status {
				t.Fatalf("job %s (%s), automatic updates %+v", ended.FailureCode, ended.Message, status)
			}
		})
	}
}

// A check that waits for a slow server must not hold up the switch, and must
// obey it: it looks at the setting again before it starts anything.
func TestAutoUpdateSettings_DoNotWaitForARunningCheck(t *testing.T) {
	root := func(r *http.Request) {
		r.RemoteAddr = "127.0.0.1:4000"
		r.Header.Set(cli.TokenHeader, "root-token")
	}
	for _, slow := range []string{"PayRam's version", "the update's preparation"} {
		for _, presses := range [][]bool{{false}, {false, true}} {
			t.Run(fmt.Sprintf("%s, %v", slow, presses), func(t *testing.T) {
				rig := newAutoUpdateRig(t, true)
				rig.cliToken = "root-token"
				rig.check(t)
				rig.clock = rig.clock.Add(48 * time.Hour) // due

				reached, release := make(chan struct{}), make(chan struct{})
				var once sync.Once
				wait := func() { once.Do(func() { close(reached); <-release }) }
				if slow == "PayRam's version" {
					rig.versionLookup = func(context.Context) string { wait(); return "3.14.0" }
				} else {
					web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						wait()
						_, _ = w.Write([]byte(`{"image":{"repo":"payramapp/payram"}}`))
					}))
					t.Cleanup(web.Close)
					rig.config.RuntimeManifestURL = web.URL
				}
				checked := make(chan struct{})
				go func() { defer close(checked); rig.runAutoUpdateCheck(context.Background()) }()
				<-reached

				answered := make(chan struct{})
				go func() {
					defer close(answered)
					for _, on := range presses {
						w := rig.postSettings(fmt.Sprintf(`{"enabled":%v}`, on), root)
						var status AutoUpdateResponse
						if json.Unmarshal(w.Body.Bytes(), &status) != nil || w.Code != http.StatusOK || status.Enabled != on ||
							(status.Status == autoupdate.StatusOff) == on || (on && status.Reason == "") || rig.autoUpdateEnabled() != on {
							t.Errorf("enabled %v: %d %s", on, w.Code, w.Body)
						}
					}
				}()
				select {
				case <-answered:
				case <-time.After(3 * time.Second):
					t.Error("the answer waited for the running check")
				}
				close(release)
				<-answered
				<-checked
				rig.upgradeWg.Wait()

				if job, _ := rig.jobStore.LoadLatest(); job != nil {
					t.Fatalf("started after it was turned off: %+v", job)
				}
				// Turned off, the wait is forgotten; on again, it starts anew.
				var status AutoUpdateResponse
				rig.get(t, "/auto-update", &status)
				on := presses[len(presses)-1]
				if status.Enabled != on || (on && (status.Status != autoupdate.StatusWaiting || status.InstallAt.Before(rig.clock.Add(24*time.Hour)))) {
					t.Fatalf("afterwards: %+v", status)
				}
				state, err := autoupdate.LoadState(autoupdate.StatePath(rig.config.StateDir))
				if err != nil || state.AllowedSince.IsZero() == on || state.Sequence != 5 || state.Attempts != 0 {
					t.Fatalf("state %+v, %v", state, err)
				}
			})
		}
	}
}

// The job of an update in two steps that was cut off in the second: PayRam
// already runs the release in between, so "not changed" would be untrue.
func TestRepair_ATwoStepUpdateSaysWhichStepItReached(t *testing.T) {
	for startedFrom, want := range map[string]string{
		"3.0.9": "The updater was restarted in the middle of the update. The update's first step is finished: PayRam went from 3.0.9 to 3.1.3 and keeps running 3.1.3.",
		"3.1.3": "The updater was restarted in the middle of the update. PayRam was not changed and keeps running 3.1.3.",
	} {
		srv, docker, job := failedUpdateServer(t, &switchBackDatabase{now: stateAtBackup()}, "exited")
		delete(docker.containers, "payram-previous")
		docker.containers["payram"] = &dockerContainer{image: "payramapp/payram:3.1.3", status: "running", restart: "unless-stopped"}
		srv.config.DockerBin, srv.config.StateDir = "true", t.TempDir() // Docker answers
		srv.dockerRunner = &dockerexec.Runner{DockerBin: "true", Logger: logger.StdLogger()}
		job.State, job.SwitchStage, job.StartedFrom = jobs.JobStateExecuting, jobs.SwitchStageNone, startedFrom
		if err := srv.jobStore.Save(job); err != nil {
			t.Fatal(err)
		}
		srv.repairInterruptedUpgrade(context.Background())
		if ended, _ := srv.jobStore.LoadLatest(); ended.FailureCode != jobs.FailureUpgradeInterrupted || ended.Message != want {
			t.Errorf("%s: %q, want %q", ended.FailureCode, ended.Message, want)
		}

		srv.failBeforeChange(job, "RUNTIME_INSPECTION_FAILED", "Docker did not answer")
		if ended, _ := srv.jobStore.LoadLatest(); strings.Contains(ended.Message, "Nothing was changed") != (startedFrom == "3.1.3") {
			t.Errorf("started from %s: %q", startedFrom, ended.Message)
		}
	}
}

// Off could not note that the wait starts again (a full disk). On does it
// again, or stays off: the release never installs sooner than its full wait.
func TestAutoUpdateSettings_OnAgainAlwaysWaitsTheFullTime(t *testing.T) {
	rig := newAutoUpdateRig(t, true)
	rig.check(t)
	rig.clock = rig.clock.Add(48 * time.Hour) // due
	path := autoupdate.StatePath(rig.config.StateDir)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.setAutoUpdateEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, old, 0o600); err != nil { // as if that save had failed
		t.Fatal(err)
	}

	if err := os.Chmod(rig.config.StateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rig.config.StateDir, 0o700) })
	rig.cliToken = "root-token"
	w := rig.postSettings(`{"enabled":true}`, func(r *http.Request) {
		r.RemoteAddr = "127.0.0.1:4000"
		r.Header.Set(cli.TokenHeader, "root-token")
	})
	if os.Geteuid() != 0 && (w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "STATE_UNAVAILABLE") || rig.autoUpdateEnabled()) {
		t.Fatalf("nothing can be saved: %d %s, enabled %v", w.Code, w.Body, rig.autoUpdateEnabled())
	}

	if err := os.Chmod(rig.config.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rig.setAutoUpdateEnabled(true); err != nil || !rig.autoUpdateEnabled() {
		t.Fatalf("not turned on: %v", err)
	}
	if job := rig.check(t); job != nil {
		t.Fatalf("started without its wait: %+v", job)
	}
	var status AutoUpdateResponse
	rig.get(t, "/auto-update", &status)
	if status.Status != autoupdate.StatusWaiting || status.InstallAt.Before(rig.clock.Add(24*time.Hour)) {
		t.Fatalf("%+v", status)
	}
}

// Only the wait's file cannot be written: the setting stays off too.
func TestAutoUpdateSettings_StayOffWhenTheWaitCannotBeSaved(t *testing.T) {
	rig := newAutoUpdateRig(t, false)
	path := autoupdate.StatePath(rig.config.StateDir)
	if err := os.WriteFile(path, []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rig.setAutoUpdateEnabled(true); err == nil || rig.autoUpdateEnabled() {
		t.Fatalf("turned on over a wait it could not clear: %v", err)
	}
}

// The answer names what stands in the way: a full disk and a damaged file need
// different things from the merchant.
func TestAutoUpdateSettings_SayWhyTheyWereNotSaved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only folder")
	}
	for name, tc := range map[string]struct {
		state   string
		mode    os.FileMode
		damaged bool
	}{
		"nothing can be saved":      {`{}`, 0o500, false},
		"the state file is damaged": {`{half`, 0o700, true},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newAutoUpdateRig(t, false)
			rig.cliToken = "root-token"
			path := autoupdate.StatePath(rig.config.StateDir)
			if err := os.WriteFile(path, []byte(tc.state), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(rig.config.StateDir, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(rig.config.StateDir, 0o700) })
			w := rig.postSettings(`{"enabled":true}`, func(r *http.Request) {
				r.RemoteAddr = "127.0.0.1:4000"
				r.Header.Set(cli.TokenHeader, "root-token")
			})
			var answer struct{ Error, Code string }
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusInternalServerError || answer.Code != "STATE_UNAVAILABLE" || rig.autoUpdateEnabled() {
				t.Fatalf("%d %s, enabled %v", w.Code, w.Body, rig.autoUpdateEnabled())
			}
			if strings.Contains(answer.Error, "disk") == tc.damaged || strings.Contains(answer.Error, "delete "+path) != tc.damaged {
				t.Errorf("error = %q", answer.Error)
			}
		})
	}
}
