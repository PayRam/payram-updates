package autoupdate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/policy"
)

var start = time.Date(2027, 1, 20, 10, 0, 0, 0, time.UTC)

const allowed = `{"auto_update":"allowed"}`

// readPolicy builds a policy the way a server reads it, from JSON.
func readPolicy(t *testing.T, latest string, info map[string]string, extra string) *policy.Policy {
	t.Helper()
	entries := make([]string, 0, len(info))
	for version, entry := range info {
		entries = append(entries, `"`+version+`":`+entry)
	}
	body := `{"sequence":7,"latest":"` + latest + `","releases":["3.16.0","3.15.1","3.15.0","3.14.0","3.13.0"],
		"release_info":{` + strings.Join(entries, ",") + `}` + extra + `}`
	var p policy.Policy
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return &p
}

func input(p *policy.Policy) Input {
	return Input{Enabled: true, Policy: p, CurrentVersion: "3.14.0", UpdaterVersion: "v0.5.0", Now: start}
}

func fixedShare(t *testing.T, share float64) {
	t.Helper()
	old := randomShare
	randomShare = func() float64 { return share }
	t.Cleanup(func() { randomShare = old })
}

func failedJob(target, code, cause string, at time.Time) *jobs.Job {
	return &jobs.Job{JobID: "job-1", State: jobs.JobStateFailed, RequestedTarget: target, ResolvedTarget: target, FailureCode: code, CauseCode: cause, UpdatedAt: at}
}

func TestDecide_WaitsADayFromWhenThisServerFirstSawIt(t *testing.T) {
	fixedShare(t, 0.5)
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))

	first := Decide(in)
	want := start.Add(24*time.Hour + 3*time.Hour) // half of the 6 h extra delay
	if first.Status != StatusWaiting || !first.InstallAt.Equal(want) || first.Target != "3.15.0" {
		t.Fatalf("first check: %+v, want waiting until %s", first, want)
	}
	// Restarts and later checks keep the same time.
	in.State = first.State
	in.Now = want.Add(-time.Minute)
	if d := Decide(in); d.Status != StatusWaiting || !d.InstallAt.Equal(want) {
		t.Fatalf("a minute early: %+v", d)
	}
	in.Now = want
	if d := Decide(in); d.Status != StatusDue {
		t.Fatalf("at the time: %+v", d)
	}
}

func TestDecide_WaitHours(t *testing.T) {
	fixedShare(t, 1)
	for entry, want := range map[string]time.Duration{
		`{"auto_update":"allowed"}`:                      30 * time.Hour, // 24 + 6
		`{"auto_update":"allowed","wait_hours":4}`:       5 * time.Hour,  // an urgent fix: at most a quarter more
		`{"auto_update":"allowed","wait_hours":0}`:       75 * time.Minute,
		`{"auto_update":"allowed","wait_hours":-9}`:      75 * time.Minute,
		`{"auto_update":"allowed","wait_hours":1000000}`: 726 * time.Hour,
	} {
		d := Decide(input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": entry}, "")))
		if got := d.InstallAt.Sub(start); d.Status != StatusWaiting || got != want {
			t.Errorf("%s: waits %s (%s), want %s", entry, got, d.Status, want)
		}
	}
}

func TestDecide_AnythingButAllowedIsManual(t *testing.T) {
	for name, info := range map[string]map[string]string{
		"no entry":              {},
		"entry for another":     {"3.15.1": allowed},
		"marked manual":         {"3.15.0": `{"auto_update":"manual","manual_reason":"Waiting payouts fail."}`},
		"no mark":               {"3.15.0": `{"summary":"x"}`},
		"unknown mark":          {"3.15.0": `{"auto_update":"Allowed"}`},
		"mark of a wrong type":  {"3.15.0": `{"auto_update":true}`},
		"entry of a wrong type": {"3.15.0": `"allowed"`},
		"unreadable wait":       {"3.15.0": `{"auto_update":"allowed","wait_hours":"soon"}`},
	} {
		in := input(readPolicy(t, "3.15.0", info, ""))
		in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour)}
		d := Decide(in)
		if d.Status != StatusManualRequired || !strings.Contains(d.Reason, "3.15.0") {
			t.Errorf("%s: %+v, want manual_required", name, d)
		}
		if name == "marked manual" && !strings.Contains(d.Reason, "Waiting payouts fail.") {
			t.Errorf("the reason is not shown: %q", d.Reason)
		}
	}
}

func TestDecide_OneManualReleaseOnTheWayIsManual(t *testing.T) {
	info := map[string]string{"3.16.0": allowed, "3.15.1": allowed, "3.15.0": `{"auto_update":"manual"}`}
	in := input(readPolicy(t, "3.16.0", info, ""))
	if d := Decide(in); d.Status != StatusManualRequired || !strings.Contains(d.Reason, "3.15.0") {
		t.Fatalf("from 3.14.0: %+v", d)
	}
	// Past it, the rest is automatic; the arm64 build counts as its release.
	in.CurrentVersion = "3.15.0-arm64"
	if d := Decide(in); d.Status != StatusWaiting {
		t.Fatalf("from 3.15.0: %+v", d)
	}
}

func TestDecide_StopPointAndUnpublishedAreManual(t *testing.T) {
	info := map[string]string{"3.15.0": allowed}
	stop := `,"stop_points":[{"version":"3.15.0","reason":"Needs a newer updater.","min_updater":"v0.6.0"}]`
	in := input(readPolicy(t, "3.15.0", info, stop))
	if d := Decide(in); d.Status != StatusManualRequired || !strings.Contains(d.Reason, "Needs a newer updater.") {
		t.Fatalf("a stop point: %+v", d)
	}
	in.UpdaterVersion = "v0.6.0"
	if d := Decide(in); d.Status != StatusWaiting {
		t.Fatalf("an updater that passes it: %+v", d)
	}
	if d := Decide(input(readPolicy(t, "3.99.0", map[string]string{"3.99.0": allowed}, ""))); d.Status != StatusManualRequired {
		t.Fatalf("a version that is not published: %+v", d)
	}
}

func TestDecide_PulledBackReleaseStopsAndWaitsAgain(t *testing.T) {
	fixedShare(t, 0)
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.State = Decide(in).State

	in.Policy = readPolicy(t, "3.15.0", map[string]string{"3.15.0": `{"auto_update":"manual"}`}, "")
	in.Now = start.Add(48 * time.Hour)
	pulled := Decide(in)
	if pulled.Status != StatusManualRequired {
		t.Fatalf("pulled back: %+v", pulled)
	}
	in.State = pulled.State
	in.Policy = readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, "")
	if d := Decide(in); d.Status != StatusWaiting || !d.InstallAt.Equal(in.Now.Add(24*time.Hour)) {
		t.Fatalf("allowed again: %+v", d)
	}
}

func TestDecide_OwnerOffAlwaysWins(t *testing.T) {
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour)}
	if d := Decide(in); d.Status != StatusDue {
		t.Fatalf("on: %+v", d)
	}
	in.Enabled = false
	if d := Decide(in); d.Status != StatusOff || !reflect.DeepEqual(d.State, in.State) {
		t.Fatalf("off: %+v", d)
	}
}

func TestDecide_OlderPolicyIsRefused(t *testing.T) {
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour), Sequence: 8}
	if d := Decide(in); d.Status != StatusUntrusted || d.State.Sequence != 8 {
		t.Fatalf("sequence 7 after 8: %+v", d)
	}
	in.State.Sequence = 7
	if d := Decide(in); d.Status != StatusDue {
		t.Fatalf("the same sequence: %+v", d)
	}
}

func TestDecide_ClockSetBackStartsTheWaitAgain(t *testing.T) {
	fixedShare(t, 0)
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.State = State{Target: "3.15.0", AllowedSince: start.Add(1000 * time.Hour)}
	if d := Decide(in); d.Status != StatusWaiting || !d.InstallAt.Equal(start.Add(24*time.Hour)) {
		t.Fatalf("%+v", d)
	}
}

func TestDecide_NothingToDo(t *testing.T) {
	in := input(readPolicy(t, "3.15.0", nil, ""))
	for _, running := range []string{"3.15.0", "v3.15.0", "3.15.0-arm64", "3.16.0"} {
		in.CurrentVersion = running
		if d := Decide(in); d.Status != StatusUpToDate {
			t.Errorf("running %s: %+v", running, d)
		}
	}
	for _, unknown := range []string{"", "develop"} {
		in.CurrentVersion = unknown
		if d := Decide(in); d.Status != StatusCheckFailed {
			t.Errorf("running %q: %+v", unknown, d)
		}
	}
	in.Policy = nil
	if d := Decide(in); d.Status != StatusCheckFailed {
		t.Errorf("no policy: %+v", d)
	}
	in.LastJob = &jobs.Job{State: jobs.JobStateVerifying, ResolvedTarget: "3.15.0", UpdatedAt: start}
	if d := Decide(in); d.Status != StatusRunning || d.Target != "3.15.0" {
		t.Errorf("while an update runs: %+v", d)
	}
}

func TestDecide_AfterAFailure(t *testing.T) {
	due := State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour), Attempts: 1, Sequence: 7}
	twice := due
	twice.Attempts = 2
	hourAgo, dayAgo := start.Add(-time.Hour), start.Add(-RetryAfter)
	tests := map[string]struct {
		job   *jobs.Job
		state State
		want  Status
	}{
		"download failed an hour ago":       {failedJob("3.15.0", "DOCKER_PULL_FAILED", "", hourAgo), due, StatusRetryScheduled},
		"download failed a day ago":         {failedJob("3.15.0", "DOCKER_PULL_FAILED", "", dayAgo), due, StatusDue},
		"download failed twice":             {failedJob("3.15.0", "DOCKER_PULL_FAILED", "", dayAgo), twice, StatusPaused},
		"switched back":                     {failedJob("3.15.0", jobs.FailureUpgradeRolledBack, "HEALTHCHECK_FAILED", dayAgo), due, StatusPaused},
		"switched back, another release":    {failedJob("3.14.1", jobs.FailureUpgradeRolledBack, "HEALTHCHECK_FAILED", dayAgo), due, StatusDue},
		"restored, another release":         {failedJob("3.14.1", jobs.FailureUpgradeRolledBackRestored, "HEALTHCHECK_FAILED", dayAgo), due, StatusDue},
		"unknown failure":                   {failedJob("3.15.0", "SOMETHING_NEW", "", dayAgo), due, StatusPaused},
		"unknown place, another release":    {failedJob("3.14.1", "SOMETHING_NEW", "X", dayAgo), due, StatusPaused},
		"money moved, another release":      {failedJob("3.14.1", jobs.FailureUpgradeMoneyMoved, "HEALTHCHECK_FAILED", dayAgo), due, StatusPaused},
		"PayRam may be down, other release": {failedJob("3.14.1", jobs.FailureRollbackFailed, "HEALTHCHECK_FAILED", dayAgo), due, StatusPaused},
		"interrupted after the switch":      {failedJob("3.15.0", jobs.FailureUpgradeRolledBack, jobs.FailureUpgradeInterrupted, dayAgo), due, StatusPaused},
		"interrupted in an older updater":   {failedJob("3.15.0", jobs.FailureUpgradeInterrupted, "", dayAgo), due, StatusPaused},
		"ended well but still old, twice":   {&jobs.Job{State: jobs.JobStateReady, ResolvedTarget: "3.15.0"}, twice, StatusPaused},
		"last update succeeded":             {&jobs.Job{State: jobs.JobStateReady, ResolvedTarget: "3.14.0"}, due, StatusDue},
	}
	for name, tt := range tests {
		in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
		in.LastJob, in.State = tt.job, tt.state
		d := Decide(in)
		if d.Status != tt.want {
			t.Errorf("%s: %+v, want %s", name, d, tt.want)
		}
		if strings.Contains(d.Reason, "policy") {
			t.Errorf("%s: a merchant does not know the word: %q", name, d.Reason)
		}
		if (d.Status == StatusPaused || d.Status == StatusRetryScheduled) && d.Reason == "" {
			t.Errorf("%s: no reason for the merchant", name)
		}
	}
	// The next release starts fresh.
	in := input(readPolicy(t, "3.15.1", map[string]string{"3.15.0": allowed, "3.15.1": allowed}, ""))
	in.LastJob, in.State = failedJob("3.15.0", jobs.FailureUpgradeRolledBack, "HEALTHCHECK_FAILED", dayAgo), twice
	if d := Decide(in); d.Status != StatusWaiting || d.State.Attempts != 0 {
		t.Errorf("the next release: %+v", d)
	}
}

func TestStateFile(t *testing.T) {
	path := StatePath(filepath.Join(t.TempDir(), "state"))
	if got, err := LoadState(path); err != nil || !reflect.DeepEqual(got, State{}) {
		t.Fatalf("no file: %+v, %v", got, err)
	}
	want := State{Target: "3.15.0", AllowedSince: start, DelayShare: 0.25, Attempts: 1, Sequence: 9, Paused: []string{"3.14.1"}, NeedsPerson: true, HighestRun: "3.14.0"}
	if err := SaveState(path, want); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadState(path); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v, want %+v", got, err, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
	// It may have held a pause: not the same as no file.
	if err := os.WriteFile(path, []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); err == nil {
		t.Fatal("a damaged file reads as an empty state")
	}
}

// With a breakpoint on the way the job installs the breakpoint's version, not
// the newest one: its failure must stop the next check all the same.
func TestDecide_FailureAtABreakpointIsNotRepeated(t *testing.T) {
	info := map[string]string{"3.16.0": allowed, "3.15.1": allowed, "3.15.0": allowed}
	in := input(readPolicy(t, "3.16.0", info, `,"breakpoints":[{"version":"3.15.0"}]`))
	in.State = State{Target: "3.16.0", AllowedSince: start.Add(-99 * time.Hour), Attempts: 1}
	in.LastJob = failedJob("3.15.0", jobs.FailureUpgradeRolledBack, "HEALTHCHECK_FAILED", start.Add(-time.Hour))
	in.LastJob.RequestedTarget = "3.16.0"
	if d := Decide(in); d.Status != StatusPaused {
		t.Fatalf("switched back at the breakpoint: %+v", d)
	}
	in.LastJob = failedJob("3.15.0", "DOCKER_PULL_FAILED", "", start.Add(-time.Hour))
	if d := Decide(in); d.Status != StatusRetryScheduled {
		t.Fatalf("download failed at the breakpoint: %+v", d)
	}
	// Still paused when a newer release has to pass the same breakpoint.
	in.LastJob = failedJob("3.15.0", jobs.FailureUpgradeRolledBack, "HEALTHCHECK_FAILED", start.Add(-time.Hour))
	in.Policy = readPolicy(t, "3.15.1", info, `,"breakpoints":[{"version":"3.15.0"}]`)
	if d := Decide(in); d.Status != StatusPaused {
		t.Fatalf("a newer release through the same breakpoint: %+v", d)
	}
}

// Whatever ran in between, a release that was switched back stays paused.
func TestDecide_ASwitchBackIsNotForgotten(t *testing.T) {
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour)}.
		AfterUpdate(failedJob("3.15.0", jobs.FailureUpgradeRolledBack, "HEALTHCHECK_FAILED", start))
	in.LastJob = failedJob("3.15.0", "DOCKER_PULL_FAILED", "", start.Add(-RetryAfter))
	if d := Decide(in); d.Status != StatusPaused {
		t.Fatalf("%+v", d)
	}
}

// Going back to an older release on purpose is not undone a day later, by
// whatever way it was done; the release after it installs again.
func TestDecide_GoingBackOnPurposeStays(t *testing.T) {
	fixedShare(t, 0)
	all := map[string]string{"3.15.0": allowed, "3.15.1": allowed}
	in := input(readPolicy(t, "3.15.0", all, ""))
	in.CurrentVersion = "3.15.0-arm64"
	in.State = Decide(in).State

	in.CurrentVersion = "3.14.0"
	for range 3 {
		in.Now = in.Now.Add(48 * time.Hour)
		d := Decide(in)
		if d.Status != StatusPaused || !strings.Contains(d.Reason, "3.15.0") {
			t.Fatalf("back on 3.14.0: %+v", d)
		}
		in.State = d.State
	}
	in.Policy = readPolicy(t, "3.15.1", all, "")
	if d := Decide(in); d.Status != StatusWaiting {
		t.Fatalf("the next release: %+v", d)
	}
}

func TestDecide_TwoEntriesForOneReleaseAreManual(t *testing.T) {
	for range 50 { // the order Go reads a map in differs from run to run
		p := readPolicy(t, "3.15.0", map[string]string{"3.15.0": `{"auto_update":"manual"}`, "v3.15.0": allowed, "3.15.0-arm64": allowed}, "")
		if d := Decide(input(p)); d.Status != StatusManualRequired {
			t.Fatalf("%+v", d)
		}
	}
}

// Going back to an updater up to v0.4.1 must not start its loop, which
// installs at first sight and checks no signature; and that updater refuses to
// start without an interval.
func TestSettingsFileIsSafeForOlderUpdaters(t *testing.T) {
	path := filepath.Join(t.TempDir(), SettingsFile)
	if err := Save(path, &Settings{AutoUpdateEnabled: true, Initialized: true}); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || !got.AutoUpdateEnabled || !got.Initialized {
		t.Fatalf("%+v, %v", got, err)
	}
	var older struct {
		AutoUpdateEnabled       bool `json:"autoUpdateEnabled"`
		AutoUpdateIntervalHours int  `json:"autoUpdateIntervalHours"`
	}
	data, _ := os.ReadFile(path)
	if json.Unmarshal(data, &older) != nil || older.AutoUpdateEnabled || older.AutoUpdateIntervalHours < 1 {
		t.Fatalf("an older updater reads %+v", older)
	}
	// setup_payram_updater.sh looks for this exact text.
	if !strings.Contains(string(data), `"initialized": true`) {
		t.Fatalf("the installer would initialize again:\n%s", data)
	}
	// Whoever turned it on in an older updater keeps it.
	if err := os.WriteFile(path, []byte(`{"autoUpdateEnabled":true,"autoUpdateIntervalHours":6,"initialized":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(path); err != nil || !got.AutoUpdateEnabled {
		t.Fatalf("an older file: %+v, %v", got, err)
	}
}

// Reaching a breakpoint is progress, not a used-up try.
func TestDecide_BreakpointsDoNotUseUpTheTries(t *testing.T) {
	info := map[string]string{"3.16.0": allowed, "3.15.1": allowed, "3.15.0": allowed}
	in := input(readPolicy(t, "3.16.0", info, `,"breakpoints":[{"version":"3.15.0"},{"version":"3.15.1"}]`))
	in.State = State{Target: "3.16.0", AllowedSince: start.Add(-99 * time.Hour)}
	for i, reached := range []string{"3.15.0", "3.15.1"} {
		if d := Decide(in); d.Next != reached {
			t.Fatalf("step %d installs %s, want %s", i, d.Next, reached)
		}
		in.State.Attempts++
		job := &jobs.Job{Source: jobs.SourceAutomatic, State: jobs.JobStateReady, RequestedTarget: "3.16.0", ResolvedTarget: reached}
		in.State, in.LastJob, in.CurrentVersion = in.State.AfterSuccess(job), job, reached
		if d := Decide(in); d.Status != StatusDue {
			t.Fatalf("after reaching %s: %+v", reached, d)
		}
	}
}

// The failed breakpoint is what stays paused, not the release behind it.
func TestDecide_InstallingTheFailedBreakpointFreesTheRest(t *testing.T) {
	info := map[string]string{"3.16.0": allowed, "3.15.1": allowed, "3.15.0": allowed}
	in := input(readPolicy(t, "3.16.0", info, `,"breakpoints":[{"version":"3.15.0"}]`))
	failed := failedJob("3.15.0", jobs.FailureUpgradeRolledBack, "HEALTHCHECK_FAILED", start)
	failed.RequestedTarget = "3.16.0"
	in.State = State{}.AfterUpdate(failed)
	owner := &jobs.Job{Source: jobs.SourceOwner, State: jobs.JobStateReady, ResolvedTarget: "3.15.0"}
	in.State, in.LastJob, in.CurrentVersion = in.State.AfterSuccess(owner), owner, "3.15.0"
	if d := Decide(in); d.Status != StatusWaiting || d.Target != "3.16.0" {
		t.Fatalf("%+v", d)
	}
}

// Putting PayRam right with another version does not free the release that
// broke it.
func TestDecide_ReleaseThatNeededAPersonStaysPaused(t *testing.T) {
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour), Attempts: 1}.
		AfterUpdate(failedJob("3.15.0", jobs.FailureRollbackFailed, "HEALTHCHECK_FAILED", start))
	owner := &jobs.Job{Source: jobs.SourceOwner, State: jobs.JobStateReady, ResolvedTarget: "3.14.0"}
	in.State, in.LastJob = in.State.AfterSuccess(owner), owner
	if d := Decide(in); d.Status != StatusPaused || d.State.NeedsPerson {
		t.Fatalf("%+v", d)
	}
}

// Never "up to date" or "ready for you" over an update that stopped automatic
// updates: the merchant would read "on" while nothing installs.
func TestDecide_APersonIsNeededIsSaidFirst(t *testing.T) {
	for running, info := range map[string]map[string]string{"3.15.0": nil, "3.14.0": {"3.15.0": `{"auto_update":"manual","manual_reason":"x"}`}} {
		in := input(readPolicy(t, "3.15.0", info, ""))
		in.CurrentVersion, in.State = running, State{NeedsPerson: true}
		if d := Decide(in); d.Status != StatusPaused || d.Reason != needsPersonReason || !d.State.NeedsPerson {
			t.Fatalf("on %s: %+v", running, d)
		}
	}
}

// What failed before the switch changed nothing: it is tried once more, a day
// later. The same cause after the switch is not.
func TestDecide_AFailureBeforeTheSwitchIsTriedOnceMore(t *testing.T) {
	for _, code := range []string{"BACKUP_FAILED", "BACKUP_TIMEOUT", "BACKUP_FAILED_AFTER_QUIESCE", "DATABASE_READ_FAILED",
		"DOCKER_CREATE_FAILED", "DOCKER_ERROR", "SUPERVISORCTL_FAILED", "STATE_SAVE_FAILED"} {
		in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
		in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour), Attempts: 1}
		in.LastJob = &jobs.Job{State: jobs.JobStateFailed, FailureCode: code, ResolvedTarget: "3.15.0", UpdatedAt: start}
		if d := Decide(in); d.Status != StatusRetryScheduled || !d.InstallAt.Equal(start.Add(RetryAfter)) {
			t.Fatalf("%s: %+v", code, d)
		}
		in.State.Attempts = maxAttempts
		if d := Decide(in); d.Status != StatusPaused {
			t.Fatalf("%s, tried twice: %+v", code, d)
		}
		in.State.Attempts = 1
		in.LastJob = failedJob("3.15.0", jobs.FailureUpgradeRolledBack, code, start)
		if d := Decide(in); d.Status != StatusPaused {
			t.Fatalf("%s after the switch: %+v", code, d)
		}
	}
}

// An updater that stopped before the switch (in the backup, say) changed
// nothing either, and the merchant is told so.
func TestDecide_AnInterruptedBackupIsTriedOnceMore(t *testing.T) {
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour), Attempts: 1}
	in.LastJob = failedJob("3.15.0", jobs.FailureUpgradeInterrupted, "", start)
	in.LastJob.Source = jobs.SourceAutomatic
	d := Decide(in)
	if d.Status != StatusRetryScheduled || !d.InstallAt.Equal(start.Add(RetryAfter)) ||
		d.Reason != "The update to 3.15.0 was interrupted before anything was changed, and PayRam still runs 3.14.0. It is tried once more." {
		t.Fatalf("%+v", d)
	}
	in.Now = start.Add(RetryAfter)
	if d := Decide(in); d.Status != StatusDue {
		t.Fatalf("a day later: %+v", d)
	}
	in.State.Attempts = maxAttempts
	if d := Decide(in); d.Status != StatusPaused || !strings.Contains(d.Reason, "tried twice") {
		t.Fatalf("interrupted twice: %+v", d)
	}
}

// The first step of an update in two steps is finished before the second can
// be interrupted or fail: PayRam changed, and the merchant is told so.
func TestDecide_ATwoStepUpdateSaysWhichStepItReached(t *testing.T) {
	for code, happened := range map[string]string{jobs.FailureUpgradeInterrupted: "was interrupted", "DOCKER_PULL_FAILED": "failed"} {
		in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
		in.State = State{Target: "3.15.0", AllowedSince: start.Add(-99 * time.Hour), Attempts: 1}
		in.LastJob = failedJob("3.15.0", code, "", start)
		in.LastJob.Source, in.LastJob.StartedFrom, in.LastJob.FromVersion = jobs.SourceOwner, "3.13.0", "3.14.0"
		d := Decide(in)
		if want := "The update to 3.15.0 " + happened + " after its first step, so PayRam runs 3.14.0 now. It is tried once more."; d.Status != StatusRetryScheduled ||
			!d.InstallAt.Equal(start.Add(RetryAfter)) || d.Reason != want {
			t.Fatalf("%s: %+v, want %q", code, d, want)
		}
	}
}

func TestDecide_AStuckUpdateIsNotRunning(t *testing.T) {
	in := input(readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, ""))
	in.LastJob = &jobs.Job{State: jobs.JobStateBackingUp, ResolvedTarget: "3.15.0", UpdatedAt: start.Add(-time.Minute)}
	if d := Decide(in); d.Status != StatusRunning {
		t.Fatalf("%+v", d)
	}
	in.LastJob.UpdatedAt = start.Add(-time.Hour)
	if d := Decide(in); d.Status != StatusCheckFailed || !strings.Contains(d.Reason, "restart payram-updater") {
		t.Fatalf("%+v", d)
	}
}

// A release that was switched back is not installed again as the stepping
// stone of the next one.
func TestDecide_APausedSteppingStoneStopsTheNextRelease(t *testing.T) {
	info := map[string]string{"3.16.0": allowed, "3.15.1": allowed, "3.15.0": allowed}
	in := input(readPolicy(t, "3.16.0", info, `,"breakpoints":[{"version":"3.16.0"}]`))
	in.State = State{Target: "3.16.0", AllowedSince: start.Add(-99 * time.Hour)}
	if d := Decide(in); d.Status != StatusDue || d.Next != "3.15.1" {
		t.Fatalf("%+v installs %s first, want 3.15.1", d, d.Next)
	}
	in.State.Paused = []string{"3.15.1"}
	if d := Decide(in); d.Status != StatusPaused {
		t.Fatalf("%+v", d)
	}
}

// How a release is pulled back (payram-core CONTRIBUTING.md): it leaves the
// list and latest goes back. Nobody is asked to install it, and the release
// that repairs it installs by itself where the bad one never ran.
func TestDecide_AReleasePulledBackLeavesNoTrace(t *testing.T) {
	fixedShare(t, 0)
	pulled := readPolicy(t, "3.15.0", map[string]string{"3.15.0": allowed}, "")
	pulled.Releases = []string{"3.15.0", "3.14.0"}
	for running, want := range map[string]Status{"3.15.0": StatusUpToDate, "3.15.1": StatusUpToDate, "3.14.0": StatusWaiting} {
		in := input(pulled)
		in.CurrentVersion = running
		if d := Decide(in); d.Status != want || strings.Contains(d.Target, "3.15.1") {
			t.Errorf("running %s: %+v, want %s", running, d, want)
		}
	}
	fixed := readPolicy(t, "3.16.0", map[string]string{"3.15.0": allowed, "3.16.0": allowed}, "")
	fixed.Releases = []string{"3.16.0", "3.15.0", "3.14.0"}
	in := input(fixed)
	in.CurrentVersion = "3.15.0"
	if d := Decide(in); d.Status != StatusWaiting || d.Target != "3.16.0" {
		t.Errorf("the repaired release: %+v", d)
	}
}
