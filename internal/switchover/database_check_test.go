package switchover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/dbexec"
	"github.com/payram/payram-updater/internal/jobs"
)

// The database before the update, as the backup holds it, and as a failed
// new version can leave it.
func dbState(migrations []string, schema string, money map[string]string) *jobs.DatabaseState {
	return &jobs.DatabaseState{MigrationIDs: migrations, SeedNames: []string{"configurations"}, SchemaDigest: schema, MoneyRecords: money}
}

var (
	atBackup = dbState([]string{"202601010000", "202605071600"}, "schema-3.1.3", map[string]string{"withdrawals": "w-1", "deposit_addresses": "d-1"})
	// 3.1.4's EncryptAPIKeys ran: the previous version would reject every API key.
	migrated = dbState([]string{"202601010000", "202605071600", "202606131200"}, "schema-3.1.4", map[string]string{"withdrawals": "w-1", "deposit_addresses": "d-1"})
	// ... and it sent a payout after the backup.
	migratedAndPaid = dbState([]string{"202601010000", "202605071600", "202606131200"}, "schema-3.1.4", map[string]string{"withdrawals": "w-2", "deposit_addresses": "d-1"})
)

// fakeDatabase is PayRam's database as seen through a container.
type fakeDatabase struct {
	t          *testing.T
	docker     *fakeDocker
	aloneErr   error
	keys       []string
	keysErr    error
	now        *jobs.DatabaseState
	readErr    error
	restoreErr error
	onRestore  func()
	programs   *fakePrograms
	reads      int
	restores   []string
	// runningAtRead records, per read, which programs still ran.
	runningAtRead [][]string
}

// StartAlone makes the container a stopped new version's database is read in.
func (f *fakeDatabase) StartAlone(_ context.Context, failed, alone string) error {
	if f.docker.containers[failed].running || f.docker.containers["payram-previous"].running {
		f.t.Errorf("a second database was started next to a running PayRam")
	}
	if f.aloneErr != nil {
		return f.aloneErr
	}
	f.docker.containers[alone] = &fakeContainer{image: newImage, running: true, status: "running", restart: "no"}
	return nil
}

func (f *fakeDatabase) RestoreKeys(_ context.Context, container, _ string) error {
	f.keys = append(f.keys, container)
	return f.keysErr
}
func (f *fakeDatabase) FitForOlderData(context.Context, string, string, bool) error { return nil }

func (f *fakeDatabase) ReadState(_ context.Context, container string) (*jobs.DatabaseState, error) {
	f.reads++
	if f.programs != nil {
		running, _ := f.programs.Running(context.Background(), container)
		f.runningAtRead = append(f.runningAtRead, running)
	}
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.now, nil
}

func (f *fakeDatabase) RestoreBackup(_ context.Context, container, backupPath string, alone bool) (string, error) {
	if alone != (container == "payram-updater-dbcheck") {
		f.t.Errorf("restore through %s with alone=%v", container, alone)
	}
	f.restores = append(f.restores, container+":"+backupPath)
	if f.onRestore != nil {
		f.onRestore()
	}
	if f.restoreErr != nil {
		return "", f.restoreErr
	}
	f.now = atBackup
	return "/backups/payram-backup-pre-restore-safety.dump", nil
}

// failedUpdate is the moment the new version (running as payram) failed
// its check: the old one is set aside as payram-previous, stopped.
func failedUpdate(t *testing.T, now *jobs.DatabaseState) (*Switch, *fakeDocker, *fakeDatabase, *fakePrograms, *jobs.Job) {
	t.Helper()
	d := newFakeDocker()
	d.containers = map[string]*fakeContainer{
		"payram-previous": {image: oldImage, status: "exited", restart: "no"},
		"payram":          {image: newImage, running: true, status: "running", restart: "unless-stopped"},
	}
	w, _, _ := newSwitch(d)
	w.Timing.RetryPause = time.Millisecond
	programs := w.Programs.(*fakePrograms)
	programs.running = map[string][]string{"payram": {"account-processor", "payram-core"}}
	db := &fakeDatabase{t: t, docker: d, now: now, programs: programs}
	w.Database = db

	job := newJob()
	job.PreviousImage = oldImage
	job.PreviousRestartPolicy = "unless-stopped"
	job.SwitchStage = jobs.SwitchStageSwitched
	job.SwitchedAt = time.Now().Add(-10 * time.Minute)
	job.BackupPath = "/backups/payram-backup-3.1.3-to-3.10.0.dump"
	job.DatabaseAtBackup = atBackup
	job.DatabaseBeforeSwitch = atBackup
	return w, d, db, programs, job
}

func neverAsked(t *testing.T) func(DatabaseVerdict) bool {
	return func(v DatabaseVerdict) bool {
		t.Fatalf("asked to restore although the verdict was %d (%s)", v.Kind, v.Reason)
		return false
	}
}

func TestJudgeDatabase(t *testing.T) {
	seeded := dbState(atBackup.MigrationIDs, atBackup.SchemaDigest, atBackup.MoneyRecords)
	seeded.SeedNames = []string{"configurations", "usdt-on-base"}
	halfMigrated := dbState(atBackup.MigrationIDs, "schema-half-way", atBackup.MoneyRecords)
	addressGiven := dbState(migrated.MigrationIDs, migrated.SchemaDigest, map[string]string{"withdrawals": "w-1", "deposit_addresses": "d-2"})
	newEmptyTable := dbState(migrated.MigrationIDs, migrated.SchemaDigest, map[string]string{"withdrawals": "w-1", "deposit_addresses": "d-1", "sweep_transactions": "d41d8cd98f00b204e9800998ecf8427e"})
	noMoney := dbState(migrated.MigrationIDs, migrated.SchemaDigest, nil)

	cases := []struct {
		name       string
		before     *jobs.DatabaseState
		now        *jobs.DatabaseState
		want       DatabaseVerdictKind
		wantReason string
	}{
		{"no migration, nothing changed", atBackup, atBackup, DatabaseFitsPrevious, "did not change"},
		{"migrations, no money moved", atBackup, migrated, DatabaseNeedsRestore, "1 migration(s) added (202606131200)"},
		{"migrations and a payout", atBackup, migratedAndPaid, DatabaseMoneyMoved, "requested, signed or sent a payout"},
		{"migrations and a payment address handed out", atBackup, addressGiven, DatabaseMoneyMoved, "handed a payment address to a customer"},
		{"a new money table with no rows is no money", atBackup, newEmptyTable, DatabaseNeedsRestore, "nothing that a restore would forget"},
		{"seed data only", atBackup, seeded, DatabaseNeedsRestore, "seed data added (usdt-on-base)"},
		{"a migration that failed half way", atBackup, halfMigrated, DatabaseNeedsRestore, "failed half way"},
		{"money records not readable", atBackup, noMoney, DatabaseUnreadable, "could not be told"},
		{"no record from before the switch", nil, migrated, DatabaseUnreadable, "no record"},
		{"nothing read now", atBackup, nil, DatabaseUnreadable, "could not be read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := JudgeDatabase(tc.before, atBackup, tc.now)
			if got.Kind != tc.want || !strings.Contains(got.Reason, tc.wantReason) {
				t.Fatalf("got %d %q, want %d containing %q", got.Kind, got.Reason, tc.want, tc.wantReason)
			}
		})
	}
}

func TestPrepareSwitchBack_NoMigrationSwitchesBackAsItIs(t *testing.T) {
	w, d, db, _, job := failedUpdate(t, atBackup)
	ctx := context.Background()

	outcome, verdict, err := w.PrepareSwitchBack(ctx, job, neverAsked(t))
	if err != nil || outcome != SwitchBackAsIs || verdict.NeverStarted {
		t.Fatalf("got %d %+v %v, want a switch back as it is", outcome, verdict, err)
	}
	if len(db.restores) != 0 {
		t.Fatalf("restored %v although nothing changed", db.restores)
	}
	if len(db.runningAtRead) != 1 || len(db.runningAtRead[0]) != 0 {
		t.Fatalf("programs running while the database was read: %v", db.runningAtRead)
	}
	if job.DatabaseCheck != jobs.DatabaseCheckUnchanged || job.SwitchStage != jobs.SwitchStageReverting {
		t.Fatalf("check %q stage %q", job.DatabaseCheck, job.SwitchStage)
	}
	if err := w.Restore(ctx, job); err != nil {
		t.Fatal(err)
	}
	assertPayramRuns(t, d, oldImage, "unless-stopped")
}

func TestPrepareSwitchBack_MigratedAndNoMoneyMovedRestoresThenSwitchesBack(t *testing.T) {
	w, d, db, _, job := failedUpdate(t, migrated)
	ctx := context.Background()
	asked := 0

	outcome, verdict, err := w.PrepareSwitchBack(ctx, job, func(v DatabaseVerdict) bool {
		asked++
		if v.Kind != DatabaseNeedsRestore || !strings.Contains(v.Changes, "202606131200") {
			t.Fatalf("asked with %+v", v)
		}
		return true
	})
	if err != nil || outcome != SwitchBackAfterRestore {
		t.Fatalf("got %d %v, want a restore then a switch back", outcome, err)
	}
	if asked != 1 {
		t.Fatalf("asked %d times", asked)
	}
	if len(db.restores) != 1 || db.restores[0] != "payram:"+job.BackupPath {
		t.Fatalf("restores = %v, want the pre-update backup into the new version's database", db.restores)
	}
	if len(db.runningAtRead[0]) != 0 {
		t.Fatalf("the new version's programs ran while its database was checked: %v", db.runningAtRead)
	}
	if got := strings.Join(job.ProgramsStoppedForCheck, ","); got != "account-processor,payram-core" {
		t.Fatalf("stopped programs not recorded: %q", got)
	}
	if job.DatabaseCheck != jobs.DatabaseCheckRestored || job.SafetyBackupPath == "" {
		t.Fatalf("check %q safety %q", job.DatabaseCheck, job.SafetyBackupPath)
	}
	if verdict.Container != "payram" {
		t.Fatalf("container = %q", verdict.Container)
	}
	if err := w.Restore(ctx, job); err != nil {
		t.Fatal(err)
	}
	assertPayramRuns(t, d, oldImage, "unless-stopped")
}

func TestPrepareSwitchBack_MoneyMovedNeitherRestoresNorSwitchesBack(t *testing.T) {
	w, d, db, programs, job := failedUpdate(t, migratedAndPaid)

	outcome, verdict, err := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
	if err != nil || outcome != StayMoneyMoved {
		t.Fatalf("got %d %v, want PayRam left on the new version", outcome, err)
	}
	if len(db.restores) != 0 {
		t.Fatalf("restored %v past a sent payout", db.restores)
	}
	if len(verdict.MoneyTables) != 1 || verdict.MoneyTables[0] != "withdrawals" {
		t.Fatalf("money tables = %v", verdict.MoneyTables)
	}
	// The new version stays as it was: running, its restart policy on, its
	// programs started again. The old one stays aside and cannot start.
	if c := d.containers["payram"]; c == nil || c.image != newImage || !c.running || c.restart != "unless-stopped" {
		t.Fatalf("payram = %+v, want the new version left running: %s", c, d.describe())
	}
	if c := d.containers["payram-previous"]; c == nil || c.running || c.restart != "no" {
		t.Fatalf("payram-previous = %+v, want it kept stopped", c)
	}
	if got := strings.Join(programs.started, " "); got != "payram:account-processor,payram-core" {
		t.Fatalf("programs started again: %q", got)
	}
}

func TestPrepareSwitchBack_DeclinedLeavesBothVersionsStopped(t *testing.T) {
	w, d, db, _, job := failedUpdate(t, migrated)

	outcome, _, err := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return false })
	if err != nil || outcome != StayDeclined {
		t.Fatalf("got %d %v", outcome, err)
	}
	if len(db.restores) != 0 {
		t.Fatalf("restored %v after a no", db.restores)
	}
	for _, name := range []string{"payram", "payram-previous"} {
		if c := d.containers[name]; c == nil || c.running || c.restart != "no" {
			t.Fatalf("%s = %+v, want stopped and unable to start by itself: %s", name, c, d.describe())
		}
	}
}

func TestPrepareSwitchBack_RestoreFailure(t *testing.T) {
	t.Run("rolled back: the new version is left as it was", func(t *testing.T) {
		w, d, db, programs, job := failedUpdate(t, migrated)
		db.restoreErr = &dbexec.RestoreError{Unchanged: true, Reason: "lock timeout"}

		outcome, _, err := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return true })
		if outcome != StayRestoreFailed || err == nil {
			t.Fatalf("got %d %v", outcome, err)
		}
		if job.DatabaseCheck != jobs.DatabaseCheckNone {
			t.Fatalf("check = %q, want none: the database is the new version's", job.DatabaseCheck)
		}
		if c := d.containers["payram"]; !c.running || c.image != newImage {
			t.Fatalf("payram = %+v, want the new version left running", c)
		}
		if len(programs.started) != 1 {
			t.Fatalf("programs not started again: %v", programs.started)
		}
	})
	t.Run("not certain whether it committed: both stopped", func(t *testing.T) {
		w, d, db, _, job := failedUpdate(t, migrated)
		db.restoreErr = &dbexec.RestoreError{Unchanged: false, Reason: "psql stopped after the final COMMIT was sent"}

		outcome, _, err := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return true })
		if outcome != StopRestoreUncertain || err == nil {
			t.Fatalf("got %d %v", outcome, err)
		}
		for _, name := range []string{"payram", "payram-previous"} {
			if c := d.containers[name]; c.running || c.restart != "no" {
				t.Fatalf("%s = %+v, want stopped: neither version may run on an unknown database", name, c)
			}
		}
	})
}

func TestPrepareSwitchBack_NewVersionThatNeverStartedNeedsNoCheck(t *testing.T) {
	w, d, db, _, job := failedUpdate(t, migrated)
	d.containers["payram"] = &fakeContainer{image: newImage, status: "created", restart: "unless-stopped"}

	outcome, verdict, err := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
	if err != nil || outcome != SwitchBackAsIs || !verdict.NeverStarted {
		t.Fatalf("got %d %+v %v", outcome, verdict, err)
	}
	if db.reads != 0 {
		t.Fatal("a container that never started cannot have changed the database; it must not be read")
	}
}

// A new version that exits at start must not leave PayRam down: its database
// is started alone, judged, and that container is gone before the previous
// version starts on the same files.
func TestPrepareSwitchBack_StoppedNewVersion(t *testing.T) {
	stopped := func(t *testing.T, now *jobs.DatabaseState, status string) (*Switch, *fakeDocker, *fakeDatabase, *jobs.Job) {
		w, d, db, _, job := failedUpdate(t, now)
		d.containers["payram"] = &fakeContainer{image: newImage, status: status, restart: "unless-stopped"}
		return w, d, db, job
	}
	gone := func(t *testing.T, d *fakeDocker) {
		t.Helper()
		if d.containers["payram-updater-dbcheck"] != nil {
			t.Fatal("the database-only container is still there")
		}
	}
	t.Run("it changed nothing: switched back", func(t *testing.T) {
		w, d, db, job := stopped(t, atBackup, "exited")
		outcome, _, err := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		if err != nil || outcome != SwitchBackAsIs || len(db.restores) != 0 {
			t.Fatalf("got %d %v restores %v", outcome, err, db.restores)
		}
		gone(t, d)
		if err := w.Restore(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		assertPayramRuns(t, d, oldImage, "unless-stopped")
	})
	t.Run("it migrated: restored through the database-only container, switched back", func(t *testing.T) {
		w, d, db, job := stopped(t, migrated, "restarting")
		outcome, _, err := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return true })
		if err != nil || outcome != SwitchBackAfterRestore || len(db.restores) != 1 || !strings.HasPrefix(db.restores[0], "payram-updater-dbcheck:") {
			t.Fatalf("got %d %v restores %v", outcome, err, db.restores)
		}
		gone(t, d)
		if err := w.Restore(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		assertPayramRuns(t, d, oldImage, "unless-stopped")
	})
	t.Run("it moved money: left stopped, nothing restored", func(t *testing.T) {
		w, d, db, job := stopped(t, migratedAndPaid, "exited")
		outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		if outcome != StayMoneyMoved || len(db.restores) != 0 || d.containers["payram"].running || d.containers["payram-previous"].running {
			t.Fatalf("got %d restores %v", outcome, db.restores)
		}
		gone(t, d)
	})
	t.Run("its database does not start either: nothing is done", func(t *testing.T) {
		w, d, db, job := stopped(t, migrated, "exited")
		db.aloneErr = errors.New("the database stopped while starting (exit code 1)")
		outcome, verdict, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		if outcome != StayUnchecked || !strings.Contains(verdict.Reason, "could not be started on its own") || db.reads != 0 {
			t.Fatalf("got %d %q", outcome, verdict.Reason)
		}
		if c := d.containers["payram"]; c.running || c.restart != "no" {
			t.Fatalf("payram = %+v, want it left stopped, unable to start by itself", c)
		}
		if d.containers["payram-previous"].running {
			t.Fatal("the previous version must not be started on an unchecked database")
		}
	})
	t.Run("one failed removal is tried again", func(t *testing.T) {
		w, d, _, job := stopped(t, atBackup, "exited")
		w.Docker = &failsOnce{fakeDocker: d}
		if outcome, _, err := w.PrepareSwitchBack(context.Background(), job, neverAsked(t)); err != nil || outcome != SwitchBackAsIs {
			t.Fatalf("got %d %v", outcome, err)
		}
		gone(t, d)
	})
	t.Run("the database-only container cannot be removed: the previous version is not started", func(t *testing.T) {
		w, d, _, job := stopped(t, atBackup, "exited")
		w.Docker = keepsAlone{d}
		outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		if outcome != StayUnchecked {
			t.Fatalf("got %d", outcome)
		}
		if err := w.Restore(context.Background(), job); err == nil || d.containers["payram-previous"].running {
			t.Fatalf("a second database would run on the same files (err %v)", err)
		}
	})
}

// failsOnce is a Docker whose first removal of that container fails.
type failsOnce struct {
	*fakeDocker
	failed bool
}

func (f *failsOnce) Remove(ctx context.Context, name string) error {
	if name == "payram-updater-dbcheck" && !f.failed {
		f.failed = true
		return errors.New("daemon busy")
	}
	return f.fakeDocker.Remove(ctx, name)
}

// keepsAlone is a Docker that fails to remove the database-only container.
type keepsAlone struct{ *fakeDocker }

func (k keepsAlone) Remove(ctx context.Context, name string) error {
	if name == "payram-updater-dbcheck" {
		return errors.New("removal failed")
	}
	return k.fakeDocker.Remove(ctx, name)
}

// TestPrepareSwitchBack_RestartLoopIsStopped: a container in a restart
// loop looks running between restarts, and supervisorctl then answers "is
// restarting". It is stopped, kept from starting again, and judged through its
// database alone.
func TestPrepareSwitchBack_RestartLoopIsStopped(t *testing.T) {
	w, d, db, programs, job := failedUpdate(t, migrated)
	d.containers["payram"].restarts = 1 // it runs again right now

	outcome, verdict, _ := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return true })
	if len(programs.running["payram"]) == 0 || !strings.HasPrefix(strings.Join(db.restores, ""), "payram-updater-dbcheck:") {
		t.Fatalf("a container that has restarted was worked in: programs %v, restores %v", programs.running, db.restores)
	}
	if outcome != SwitchBackAfterRestore || db.reads != 1 {
		t.Fatalf("got %d %q with %d reads", outcome, verdict.Reason, db.reads)
	}
	if c := d.containers["payram"]; c.running || c.restart != "no" {
		t.Fatalf("payram = %+v, want the restart loop stopped", c)
	}
	if c := d.containers["payram-previous"]; c.running || c.restart != "no" {
		t.Fatalf("payram-previous = %+v, want it kept stopped", c)
	}
}

// One that restarted while it started and then ran is stopped for the check,
// and must run again when PayRam stays on it; a restart loop stays stopped.
// savedRan notes whether the restart policy had been changed already when it was
// first saved that the new version ran.
type savedRan struct {
	Recorder
	docker      *fakeDocker
	policyFirst bool
	saved       bool
}

func (r *savedRan) Save(job *jobs.Job) error {
	if job.StoppedForCheck && !r.saved {
		r.saved, r.policyFirst = true, r.docker.containers["payram"].restart != "unless-stopped"
	}
	return r.Recorder.Save(job)
}

func TestPrepareSwitchBack_ItIsSavedThatTheVersionRanBeforeAnythingChanges(t *testing.T) {
	w, d, _, _, job := failedUpdate(t, atBackup)
	record := &savedRan{Recorder: w.Record, docker: d}
	w.Record = record
	w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
	if !record.saved || record.policyFirst {
		t.Errorf("saved %v, policy changed first %v: after a power cut nothing would say that it ran", record.saved, record.policyFirst)
	}
}

// A Docker that restarted starts the failed version again: its start-up, with
// its migrations, may run right over the check and the restore (seen on a real
// server). It is stopped, and its database is judged on its own.
func TestPrepareSwitchBack_AVersionDockerStartedAgainIsStoppedFirst(t *testing.T) {
	for _, when := range []string{"before the check", "just before its restart policy went off"} {
		t.Run(when, func(t *testing.T) {
			w, d, db, programs, job := failedUpdate(t, migrated)
			job.NewVersionStartedAt, d.containers["payram"].startedAt = "10:00", "10:00"
			if when == "before the check" {
				d.containers["payram"].startedAt = "10:05"
			} else {
				w.Docker = startsAgain{d}
			}
			outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return true })
			if outcome != SwitchBackAfterRestore || !strings.HasPrefix(strings.Join(db.restores, ""), "payram-updater-dbcheck:") {
				t.Errorf("got %d, restored through %v, want the database on its own", outcome, db.restores)
			}
			if c := d.containers["payram"]; c.running || c.restart != "no" || len(programs.running["payram"]) == 0 {
				t.Errorf("payram = %+v, programs %v: want it stopped, not worked in", c, programs.running)
			}
		})
	}
}

// startsAgain is a Docker that restarted right before a policy was changed.
type startsAgain struct{ *fakeDocker }

func (s startsAgain) UpdateRestartPolicy(ctx context.Context, name, policy string) error {
	if name == "payram" {
		s.containers[name].startedAt = "10:05"
	}
	return s.fakeDocker.UpdateRestartPolicy(ctx, name, policy)
}

func TestPrepareSwitchBack_StartsAVersionAgainThatHadRestartedAndRan(t *testing.T) {
	for restarts, wantRunning := range map[int]bool{1: true, 3: false} {
		w, d, db, _, job := failedUpdate(t, nil)
		d.containers["payram"].restarts = restarts
		db.readErr = errors.New("psql: connection refused")
		outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		c := d.containers["payram"]
		if outcome != StayUnchecked || c.running != wantRunning || (c.restart == "unless-stopped") != wantRunning {
			t.Errorf("%d restarts: got %d, payram %+v, want running %v", restarts, outcome, c, wantRunning)
		}
		if _, still := d.containers["payram-updater-dbcheck"]; still {
			t.Errorf("%d restarts: two databases on the same files", restarts)
		}
	}
}

func TestPrepareSwitchBack_UncheckedWhenTheNewVersionCannotBeStopped(t *testing.T) {
	w, _, db, programs, job := failedUpdate(t, migrated)
	programs.failOn = "stop"

	outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
	if outcome != StayUnchecked || db.reads != 0 {
		t.Fatalf("got %d with %d reads: a database that may still be written to is not judged", outcome, db.reads)
	}
}

func TestPrepareSwitchBack_UncheckedWhenTheDatabaseCannotBeRead(t *testing.T) {
	w, d, db, _, job := failedUpdate(t, nil)
	db.readErr = errors.New("psql: connection refused")

	outcome, verdict, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
	if outcome != StayUnchecked || !strings.Contains(verdict.Reason, "connection refused") {
		t.Fatalf("got %d %q", outcome, verdict.Reason)
	}
	if c := d.containers["payram"]; !c.running || c.restart != "unless-stopped" {
		t.Fatalf("payram = %+v, want the new version left running, restarting by itself as before", c)
	}
}

// TestPrepareSwitchBack_CarriesOnAfterAnUpdaterRestart: a restarted updater
// repeats the switch back; it must not redo a decision or a restore.
func TestPrepareSwitchBack_CarriesOnAfterAnUpdaterRestart(t *testing.T) {
	t.Run("already restored", func(t *testing.T) {
		w, _, db, _, job := failedUpdate(t, migrated)
		job.DatabaseCheck = jobs.DatabaseCheckRestored
		outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		if outcome != SwitchBackAfterRestore || db.reads != 0 {
			t.Fatalf("got %d with %d reads", outcome, db.reads)
		}
	})
	t.Run("restore committed before the restart", func(t *testing.T) {
		w, _, db, _, job := failedUpdate(t, atBackup)
		job.DatabaseCheck = jobs.DatabaseCheckRestoring
		outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		if outcome != SwitchBackAfterRestore || len(db.restores) != 0 || job.DatabaseCheck != jobs.DatabaseCheckRestored {
			t.Fatalf("got %d restores %v check %q", outcome, db.restores, job.DatabaseCheck)
		}
		if len(db.keys) != 1 {
			t.Fatalf("keys folder put back %d times, want once: the updater may have stopped before it", len(db.keys))
		}
	})
	t.Run("the keys folder cannot be put back", func(t *testing.T) {
		w, d, db, _, job := failedUpdate(t, atBackup)
		job.DatabaseCheck = jobs.DatabaseCheckRestoring
		db.keysErr = errors.New("no space left on device")
		outcome, _, err := w.PrepareSwitchBack(context.Background(), job, neverAsked(t))
		if outcome != StopRestoreUncertain || err == nil || d.containers["payram"].running {
			t.Fatalf("got %d %v, payram %+v: neither version may run on a half-done restore", outcome, err, d.containers["payram"])
		}
	})
	t.Run("restore cut off before it committed", func(t *testing.T) {
		w, _, db, _, job := failedUpdate(t, migrated)
		job.DatabaseCheck = jobs.DatabaseCheckRestoring
		outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return true })
		if outcome != SwitchBackAfterRestore || len(db.restores) != 1 {
			t.Fatalf("got %d restores %v, want the restore done again", outcome, db.restores)
		}
	})
}

// TestRestore_TurnsTheFailedVersionsRestartPolicyOffBeforeStoppingIt is the
// reverse of the cutover: stopped first, a Docker restart between the two
// calls would start the failed container again next to the old one (two
// Postgres servers on one data folder).
func TestRestore_TurnsTheFailedVersionsRestartPolicyOffBeforeStoppingIt(t *testing.T) {
	w, d, _, _, job := failedUpdate(t, atBackup)
	d.calls = nil
	if err := w.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	off, stop := -1, -1
	for i, call := range d.calls {
		switch call {
		case "update payram no":
			if off < 0 {
				off = i
			}
		case "stop payram":
			if stop < 0 {
				stop = i
			}
		}
	}
	if off < 0 || stop < 0 || off > stop {
		t.Fatalf("the failed container's restart policy must go off before it is stopped; calls: %v", d.calls)
	}
	assertPayramRuns(t, d, oldImage, "unless-stopped")
}

// Docker goes away for a moment (a restart, an update of its own) while PayRam
// is being put back: giving up would leave PayRam down.
func TestPrepareSwitchBack_TriesAgainOnceDockerIsBack(t *testing.T) {
	setUp := func(t *testing.T, now *jobs.DatabaseState) (*Switch, *fakeDatabase, *jobs.Job, *int) {
		w, _, db, _, job := failedUpdate(t, now)
		waits := 0
		w.WaitForDocker = func(context.Context) bool {
			waits++
			db.readErr = nil
			return true
		}
		return w, db, job, &waits
	}
	t.Run("the database could not be read", func(t *testing.T) {
		w, db, job, waits := setUp(t, atBackup)
		db.readErr = errors.New("Cannot connect to the Docker daemon")
		if outcome, _, err := w.PrepareSwitchBack(context.Background(), job, neverAsked(t)); outcome != SwitchBackAsIs || err != nil || *waits != 1 {
			t.Fatalf("got %d %v after %d waits", outcome, err, *waits)
		}
	})
	t.Run("the restore was cut off, and had committed", func(t *testing.T) {
		w, db, job, _ := setUp(t, migrated)
		asked := 0
		db.restoreErr = &dbexec.RestoreError{Unchanged: false, Reason: "cut off"}
		wait := w.WaitForDocker
		w.WaitForDocker = func(ctx context.Context) bool { db.now = atBackup; return wait(ctx) }
		outcome, _, err := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { asked++; return true })
		if outcome != SwitchBackAfterRestore || err != nil || len(db.restores) != 1 || asked != 1 {
			t.Fatalf("got %d %v, restores %v, asked %d", outcome, err, db.restores, asked)
		}
	})
	t.Run("a restore that fails by itself is not repeated", func(t *testing.T) {
		w, db, job, waits := setUp(t, migrated)
		db.restoreErr = &dbexec.RestoreError{Unchanged: true, Reason: "disk full"}
		outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { return true })
		if outcome != StayRestoreFailed || len(db.restores) != 1 || *waits != 0 {
			t.Fatalf("got %d, restores %v, %d waits", outcome, db.restores, *waits)
		}
	})
	t.Run("the restore's container went away, and it works the second time", func(t *testing.T) {
		w, db, job, _ := setUp(t, migrated)
		db.onRestore = func() { db.docker.containers["payram"].running = false }
		asked := 0
		db.restoreErr = &dbexec.RestoreError{Unchanged: true, Reason: "no container"}
		wait := w.WaitForDocker
		w.WaitForDocker = func(ctx context.Context) bool { db.restoreErr, db.onRestore = nil, nil; return wait(ctx) }
		outcome, _, err := w.PrepareSwitchBack(context.Background(), job, func(DatabaseVerdict) bool { asked++; return true })
		if outcome != SwitchBackAfterRestore || err != nil || len(db.restores) != 2 || asked != 1 {
			t.Fatalf("got %d %v, restores %v, asked %d", outcome, err, db.restores, asked)
		}
	})
	t.Run("money moved is final, and so is what never works", func(t *testing.T) {
		w, db, job, waits := setUp(t, atBackup)
		db.readErr = errors.New("psql: permission denied")
		w.WaitForDocker = func(context.Context) bool { *waits++; return true }
		if outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t)); outcome != StayUnchecked || *waits != switchBackTries-1 {
			t.Fatalf("got %d after %d waits", outcome, *waits)
		}
	})
	t.Run("the updater is stopping", func(t *testing.T) {
		w, db, job, _ := setUp(t, atBackup)
		db.readErr = errors.New("Cannot connect to the Docker daemon")
		w.WaitForDocker = func(context.Context) bool { return false }
		if outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t)); outcome != StayUnchecked {
			t.Fatalf("got %d", outcome)
		}
	})
	t.Run("the check container could not be removed at first", func(t *testing.T) {
		w, _, job, waits := setUp(t, atBackup)
		docker := w.Docker.(*fakeDocker)
		docker.containers["payram"].status, docker.containers["payram"].running = "exited", false
		w.Docker = keepsAlone{docker}
		w.WaitForDocker = func(context.Context) bool { *waits++; w.Docker = docker; return true }
		if outcome, _, _ := w.PrepareSwitchBack(context.Background(), job, neverAsked(t)); outcome != SwitchBackAsIs || *waits != 1 {
			t.Fatalf("got %d after %d waits", outcome, *waits)
		}
	})
}
