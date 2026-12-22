package switchover

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/payram/payram-updater/internal/backup"
	"github.com/payram/payram-updater/internal/dbexec"
	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/jobs"
)

// Database reads and restores PayRam's database through one of PayRam's
// containers: the bundled database lives inside the container, an external
// one is reached from the host with the container's settings. Both are the
// rules the pre-update backup used, so a check or a restore works on the
// database that backup came from.
type Database interface {
	// ReadState reads what decides whether the database still suits the
	// version that ran before the update (see jobs.DatabaseState).
	ReadState(ctx context.Context, container string) (*jobs.DatabaseState, error)
	// RestoreBackup replaces the database with the backup at backupPath,
	// all or nothing, after dumping the database as it is to a safety
	// backup, whose path it returns. alone: container is one StartAlone
	// made, with no program to stop first.
	RestoreBackup(ctx context.Context, container, backupPath string, alone bool) (string, error)
	// StartAlone starts a container named alone on the files and settings of
	// failed, a stopped container of the new version, that runs none of
	// PayRam's programs: only the bundled database, when that is what PayRam
	// uses. It returns once the database answers.
	StartAlone(ctx context.Context, failed, alone string) error
	// RestoreKeys puts the keys folder of the backup at backupPath back; doing
	// it twice changes nothing.
	RestoreKeys(ctx context.Context, container, backupPath string) error
	// FitForOlderData makes what is around a database restored from before
	// v3.14 fit its data, through container: the marks saying the database was
	// converted go, and with resetLogin the bundled database gets the login the
	// previous container was started with.
	FitForOlderData(ctx context.Context, container, previous string, resetLogin bool) error
}

// AloneName is the container StartAlone makes while the database of a stopped
// new version is checked and restored. It never outlives the switch back: two
// database servers must never run on the same files.
// The name is one nobody would give a container of their own: it is removed
// without asking.
func AloneName(name string) string { return name + "-updater-dbcheck" }

// removeAlone stops and removes that container; an error when it may still be
// there. One docker call that fails must not leave PayRam down, so it is tried
// for a while.
func (w *Switch) removeAlone(ctx context.Context, name string) error {
	const tries = 6
	var err error
	for try := 1; try <= tries; try++ {
		if err = w.removeAloneOnce(ctx, name); err == nil {
			return nil
		}
		if try < tries {
			w.logf("Warning: %v; trying again", err)
			time.Sleep(w.retryPause())
		}
	}
	return err
}

// FitRestoredDatabase does for a database restored from before v3.14 what
// `payram prepare-rollback` does besides converting it. The newer version gave
// the bundled database a password of its own, and a backup holds no logins; and
// it marked the database as converted in the keys folder, with which the next
// update to v3.14 would refuse the older secrets and not start. The new
// version's container is stopped for good first, whether it ran or not, so that
// nothing of it writes again; this goes through one of StartAlone.
//
// resetLogin is false when the previous version is v3.14 or later itself (the
// second step of an update that began before it): that one keeps its login, and
// converts the data at its start, as it did the first time.
func (w *Switch) FitRestoredDatabase(ctx context.Context, name string, resetLogin bool) error {
	if w.Database == nil {
		return fmt.Errorf("the updater has no access to the database")
	}
	alone := AloneName(name)
	err := w.StopFailedVersion(ctx, name)
	if err == nil {
		err = w.removeAlone(ctx, name)
	}
	if err == nil {
		if err = w.Database.StartAlone(ctx, name, alone); err == nil {
			err = w.Database.FitForOlderData(ctx, alone, PreviousName(name), resetLogin)
		}
	}
	return errors.Join(err, w.removeAlone(ctx, name))
}

func (w *Switch) removeAloneOnce(ctx context.Context, name string) error {
	alone := AloneName(name)
	state, err := w.Docker.State(ctx, alone)
	if err != nil {
		return fmt.Errorf("could not check container %s: %w", alone, err)
	}
	if !state.Exists {
		return nil
	}
	if state.Running {
		if err := w.Docker.Stop(ctx, alone); err != nil {
			return fmt.Errorf("could not stop container %s: %w", alone, err)
		}
	}
	if err := w.Docker.Remove(ctx, alone); err != nil {
		return fmt.Errorf("could not remove container %s: %w", alone, err)
	}
	return nil
}

// DatabaseVerdictKind is what CheckDatabase decided.
type DatabaseVerdictKind int

const (
	// DatabaseFitsPrevious: switch back; the previous version runs on the
	// database as it is.
	DatabaseFitsPrevious DatabaseVerdictKind = iota
	// DatabaseNeedsRestore: the new version changed the database and sent
	// no payout since the backup: restore the backup, then switch
	// back.
	DatabaseNeedsRestore
	// DatabaseMoneyMoved: the new version changed the database and a payout
	// or another payment was signed or sent since the backup. Restoring would forget
	// it (and could send it again); the previous version cannot run on the
	// changed database. Neither may happen: PayRam stays on the new version.
	DatabaseMoneyMoved
	// DatabaseUnreadable: whether the database changed, or money moved,
	// cannot be told. Neither restoring nor switching back is safe.
	DatabaseUnreadable
)

// DatabaseVerdict is the outcome of CheckDatabase.
type DatabaseVerdict struct {
	Kind DatabaseVerdictKind
	// Container is the new version's container, "" when there is none.
	Container string
	// ReadThrough is the container the database is reached through: Container,
	// or the one StartAlone made when Container is stopped.
	ReadThrough string
	// Reason says what was found, for the log and the job's message.
	Reason string
	// Changes says how the new version changed the database ("" when it
	// did not, or when that is not known).
	Changes string
	// NeverStarted: the new version's container never started, so it ran
	// nothing on the database.
	NeverStarted bool
	// MoneyTables are the money tables that changed since the backup
	// (DatabaseMoneyMoved).
	MoneyTables []string
}

// JudgeDatabase decides from what the database held before the switch
// (beforeSwitch), what the pre-update backup holds (atBackup) and what it
// holds now:
//   - no migration added or removed and no table or column changed: the
//     previous version runs on it as it is;
//   - changed, and the payouts and other payments that were signed or sent are
//     exactly those the backup has: restore the backup first;
//   - changed, and they differ (one was signed, sent or replaced since the
//     backup): never restore, never switch back;
//   - anything unknown: neither.
func JudgeDatabase(beforeSwitch, atBackup, now *jobs.DatabaseState) DatabaseVerdict {
	if beforeSwitch == nil {
		return DatabaseVerdict{Kind: DatabaseUnreadable, Reason: "the update has no record of the database from before the switch"}
	}
	if now == nil {
		return DatabaseVerdict{Kind: DatabaseUnreadable, Reason: "the database could not be read"}
	}
	added, removed := compareMigrations(beforeSwitch.MigrationIDs, now.MigrationIDs)
	seedsAdded, _ := compareMigrations(beforeSwitch.SeedNames, now.SeedNames)
	schemaChanged := beforeSwitch.SchemaDigest != now.SchemaDigest
	if len(added) == 0 && len(removed) == 0 && len(seedsAdded) == 0 && !schemaChanged {
		return DatabaseVerdict{Kind: DatabaseFitsPrevious, Reason: "the new version did not change the database's structure (no migration, no seed data, no table or column changed)"}
	}
	changes := describeChanges(added, removed, seedsAdded, schemaChanged)
	if atBackup == nil || atBackup.MoneyRecords == nil || now.MoneyRecords == nil {
		return DatabaseVerdict{Kind: DatabaseUnreadable, Changes: changes, Reason: "the new version changed the database (" + changes + "), and whether it moved money since the backup could not be told"}
	}
	if moved := ChangedMoneyRecords(atBackup, now); len(moved) > 0 {
		return DatabaseVerdict{Kind: DatabaseMoneyMoved, Changes: changes, MoneyTables: moved,
			Reason: "the new version changed the database (" + changes + "), and after the backup was taken it " + strings.Join(backup.DescribeMoneyRecords(moved), ", ")}
	}
	return DatabaseVerdict{Kind: DatabaseNeedsRestore, Changes: changes, Reason: "the new version changed the database (" + changes + "); after the backup was taken it did nothing that a restore would forget (no payout, gas transfer, agent payment, deposit wallet or payment address)"}
}

// ChangedMoneyRecords lists, sorted, the money tables whose records differ
// between two reads. A table missing from a read has no records.
func ChangedMoneyRecords(before, now *jobs.DatabaseState) []string {
	tables := map[string]bool{}
	for table := range before.MoneyRecords {
		tables[table] = true
	}
	for table := range now.MoneyRecords {
		tables[table] = true
	}
	digest := func(state *jobs.DatabaseState, table string) string {
		if value, ok := state.MoneyRecords[table]; ok {
			return value
		}
		return backup.EmptyRecordsDigest
	}
	var changed []string
	for table := range tables {
		if digest(before, table) != digest(now, table) {
			changed = append(changed, table)
		}
	}
	sort.Strings(changed)
	return changed
}

// sameStructure reports whether two reads show the same migrations and
// schema.
func sameStructure(a, b *jobs.DatabaseState) bool {
	if a == nil || b == nil {
		return false
	}
	added, removed := compareMigrations(a.MigrationIDs, b.MigrationIDs)
	seedsAdded, seedsRemoved := compareMigrations(a.SeedNames, b.SeedNames)
	return len(added) == 0 && len(removed) == 0 && len(seedsAdded) == 0 && len(seedsRemoved) == 0 && a.SchemaDigest == b.SchemaDigest
}

func compareMigrations(before, now []string) (added, removed []string) {
	had := make(map[string]bool, len(before))
	for _, id := range before {
		had[id] = true
	}
	has := make(map[string]bool, len(now))
	for _, id := range now {
		has[id] = true
		if !had[id] {
			added = append(added, id)
		}
	}
	for _, id := range before {
		if !has[id] {
			removed = append(removed, id)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

func describeChanges(added, removed, seedsAdded []string, schemaChanged bool) string {
	var parts []string
	if len(added) > 0 {
		parts = append(parts, fmt.Sprintf("%d migration(s) added (%s)", len(added), listSome(added)))
	}
	if len(removed) > 0 {
		parts = append(parts, fmt.Sprintf("%d migration(s) gone (%s)", len(removed), listSome(removed)))
	}
	if len(seedsAdded) > 0 {
		parts = append(parts, fmt.Sprintf("seed data added (%s)", listSome(seedsAdded)))
	}
	if schemaChanged && len(added) == 0 && len(removed) == 0 {
		parts = append(parts, "tables or columns changed without a recorded migration, so one may have failed half way")
	}
	return strings.Join(parts, "; ")
}

func listSome(ids []string) string {
	const shown = 3
	if len(ids) <= shown {
		return strings.Join(ids, ", ")
	}
	return strings.Join(ids[:shown], ", ") + fmt.Sprintf(" and %d more", len(ids)-shown)
}

// findFailedVersion finds the new version's container from the containers
// that exist, whatever the recorded stage says. While the old container is
// set aside as PreviousName, the new one is the container under the name
// (or still NextName, when the switch stopped before renaming it); once the
// old one has its name back, the new one is NextName or FailedName.
func (w *Switch) findFailedVersion(ctx context.Context, name string) (string, dockerexec.ContainerState, error) {
	previous, err := w.Docker.State(ctx, PreviousName(name))
	if err != nil {
		return "", dockerexec.ContainerState{}, err
	}
	candidates := []string{NextName(name), FailedName(name)}
	if previous.Exists {
		candidates = []string{name, NextName(name)}
	}
	for _, candidate := range candidates {
		state, err := w.Docker.State(ctx, candidate)
		if err != nil {
			return "", dockerexec.ContainerState{}, err
		}
		if state.Exists {
			return candidate, state, nil
		}
	}
	return "", dockerexec.ContainerState{}, nil
}

// CheckDatabase decides, after the new version failed, whether PayRam may be
// switched back as it is, needs the backup restored first, or must stay on
// the new version (see JudgeDatabase). Before reading, it makes sure the new
// version cannot write any more: its programs are stopped (the bundled
// database keeps running), or, when its container is not running, the
// container is kept from starting again. A check that already decided (an
// updater restarted after it) is not repeated. Every step is saved first, so
// a restarted updater can carry on or undo it (LeaveFailedVersion).
func (w *Switch) CheckDatabase(ctx context.Context, job *jobs.Job) DatabaseVerdict {
	switch job.DatabaseCheck {
	case jobs.DatabaseCheckUnchanged, jobs.DatabaseCheckRestored:
		return DatabaseVerdict{Kind: DatabaseFitsPrevious, Reason: "the database was checked before the updater restarted"}
	}
	unreadable := func(container, format string, args ...interface{}) DatabaseVerdict {
		return DatabaseVerdict{Kind: DatabaseUnreadable, Container: container, Reason: fmt.Sprintf(format, args...)}
	}

	if err := w.removeAlone(ctx, job.ContainerName); err != nil { // left by an updater that stopped here
		return unreadable("", "%s", shortError(err))
	}
	name, state, err := w.findFailedVersion(ctx, job.ContainerName)
	if err != nil {
		return unreadable("", "the containers could not be read (%s)", shortError(err))
	}
	if name == "" && !job.SwitchedAt.IsZero() {
		return unreadable("", "the new version's container is gone, so whether it ran cannot be told")
	}
	if name == "" || !state.HasStarted {
		w.logf("The new version never started, so it did not touch the database")
		job.DatabaseCheck = jobs.DatabaseCheckUnchanged
		if err := w.save(job); err != nil {
			w.logf("Warning: %v", err)
		}
		return DatabaseVerdict{Kind: DatabaseFitsPrevious, Container: name, Reason: "the new version never started", NeverStarted: true}
	}

	// From here PayRam is being switched back: a restarted updater must not
	// take the new version for one that may still pass its check.
	job.SwitchStage = jobs.SwitchStageReverting
	if err := w.save(job); err != nil {
		w.logf("Warning: %v", err)
	}
	if w.Database == nil {
		return unreadable(name, "the updater has no access to the database")
	}
	// One that has restarted even once can die again at any moment, and Docker
	// would start it on the database just restored; and one started again by a
	// Docker that itself restarted may be in the middle of its start-up, whose
	// migrations would run over the restore. Both count as not running.
	running := state.Running && state.Status != "restarting" && state.RestartCount == 0 && state.StartedAt == job.NewVersionStartedAt
	if running {
		// Nor may one that dies during the check come back by itself
		// (LeaveFailedVersion undoes this). Saved first: after a power cut
		// nothing else would say that it ran.
		job.StoppedForCheck = true
		if err := w.save(job); err != nil {
			return unreadable(name, "%s", shortError(err))
		}
		if err := w.Docker.UpdateRestartPolicy(ctx, name, "no"); err != nil {
			return unreadable(name, "the new version's container could not be kept from restarting (%s)", shortError(err))
		}
		// From here Docker does not start it again; it may have just before.
		if now, err := w.Docker.State(ctx, name); err != nil {
			return unreadable(name, "the new version's container could not be read (%s)", shortError(err))
		} else if now.StartedAt != state.StartedAt || !now.Running {
			running, state = false, now
		}
	}
	if running {
		if err := w.stopFailedVersionPrograms(ctx, job, name); err != nil {
			// A container in a restart loop answers "is restarting".
			now, stateErr := w.Docker.State(ctx, name)
			if stateErr != nil || (now.Running && now.Status != "restarting" && now.RestartCount == state.RestartCount) {
				return unreadable(name, "the new version's programs could not be stopped, so it may still be writing to the database (%s)", shortError(err))
			}
			running, state = false, now
			job.StoppedForCheck = false
		}
	}
	readThrough := name
	if !running {
		// A container that is not running, or keeps restarting, is kept
		// from starting again mid-check, and stays stopped afterwards. One
		// that only restarted while it started is started again afterwards
		// if PayRam stays on it.
		if state.Running && state.Status == "running" && state.RestartCount < w.timing().MaxRestarts {
			job.StoppedForCheck = true
			if err := w.save(job); err != nil {
				w.logf("Warning: %v", err)
			}
		}
		if err := w.StopFailedVersion(ctx, name); err != nil {
			return unreadable(name, "%s", shortError(err))
		}
		w.logf("The new version is not running (%s); starting only its database to check it", state.Status)
		readThrough = AloneName(job.ContainerName)
		if err := w.Database.StartAlone(ctx, name, readThrough); err != nil {
			return unreadable(name, "the new version is not running (%s), and its database could not be started on its own (%s)", state.Status, shortError(err))
		}
	}

	w.logf("Reading the database to see whether the new version changed it...")
	now, err := w.Database.ReadState(ctx, readThrough)
	if err != nil {
		return unreadable(name, "the database could not be read (%s)", shortError(err))
	}
	verdict := JudgeDatabase(job.DatabaseBeforeSwitch, job.DatabaseAtBackup, now)
	if job.DatabaseCheck == jobs.DatabaseCheckRestoring && sameStructure(job.DatabaseAtBackup, now) {
		// The restore committed before the updater restarted; the keys folder,
		// which comes after it, may not have been put back.
		if err := w.Database.RestoreKeys(ctx, readThrough, job.BackupPath); err != nil {
			return unreadable(name, "the backup had been restored before the updater restarted, but its keys folder could not be (%s)", shortError(err))
		}
		verdict = DatabaseVerdict{Kind: DatabaseFitsPrevious, Reason: "the backup had been restored before the updater restarted"}
		job.DatabaseCheck = jobs.DatabaseCheckRestored
	} else if verdict.Kind == DatabaseFitsPrevious {
		job.DatabaseCheck = jobs.DatabaseCheckUnchanged
	}
	if err := w.save(job); err != nil {
		w.logf("Warning: %v", err)
	}
	verdict.Container, verdict.ReadThrough = name, readThrough
	w.logf("Database check: %s", verdict.Reason)
	return verdict
}

// stopFailedVersionPrograms stops the new version's programs, all but the
// database, recording them in the job first.
func (w *Switch) stopFailedVersionPrograms(ctx context.Context, job *jobs.Job, name string) error {
	if w.Programs == nil {
		return ErrNoSupervisor
	}
	running, err := w.Programs.Running(ctx, name)
	if err != nil {
		return err
	}
	if len(running) == 0 {
		return nil
	}
	job.ProgramsStoppedForCheck = mergeNames(job.ProgramsStoppedForCheck, running)
	if err := w.save(job); err != nil {
		return err
	}
	w.logf("Stopping the new version's programs so nothing writes to the database while it is checked: %s", strings.Join(running, ", "))
	return w.Programs.Stop(ctx, name, running)
}

// RestoreDatabase restores the pre-update backup into the database the new
// version's container uses, all or nothing. On success the job records the
// safety backup of the database as the new version left it.
func (w *Switch) RestoreDatabase(ctx context.Context, job *jobs.Job, container string) error {
	if w.Database == nil {
		return fmt.Errorf("the updater has no access to the database")
	}
	if job.BackupPath == "" {
		return fmt.Errorf("the update has no backup to restore")
	}
	job.DatabaseCheck = jobs.DatabaseCheckRestoring
	if err := w.save(job); err != nil {
		w.logf("Warning: %v", err)
	}
	w.logf("Restoring the backup taken before the update (%s); one transaction, so any error leaves the database as it is", job.BackupPath)
	safety, err := w.Database.RestoreBackup(ctx, container, job.BackupPath, container == AloneName(job.ContainerName))
	if err != nil {
		return err
	}
	job.DatabaseCheck = jobs.DatabaseCheckRestored
	job.SafetyBackupPath = safety
	if err := w.save(job); err != nil {
		w.logf("Warning: %v", err)
	}
	w.logf("Backup restored")
	return nil
}

// LeaveFailedVersion leaves PayRam on the new version, as it was before
// CheckDatabase: a running container gets the programs it stopped started
// again; a container that was not running, or kept restarting, stays
// stopped and kept from starting by itself (with restart policy "no", as
// the previous version's container), for a person to look at.
func (w *Switch) LeaveFailedVersion(ctx context.Context, job *jobs.Job, container string) {
	if container == "" {
		return
	}
	state, err := w.Docker.State(ctx, container)
	if err != nil || !state.Running {
		return
	}
	if job.PreviousRestartPolicy != "" {
		if err := w.Docker.UpdateRestartPolicy(ctx, container, job.PreviousRestartPolicy); err != nil {
			w.logf("Warning: %s does not start again by itself after a reboot (%s)", container, shortError(err))
		}
	}
	if len(job.ProgramsStoppedForCheck) == 0 || w.Programs == nil {
		return
	}
	w.logf("Starting the new version's programs again: %s", strings.Join(job.ProgramsStoppedForCheck, ", "))
	if err := w.Programs.Start(ctx, container, job.ProgramsStoppedForCheck); err != nil {
		w.logf("Warning: the new version's programs could not be started again (%s)", shortError(err))
	}
}

func mergeNames(have, more []string) []string {
	seen := make(map[string]bool, len(have)+len(more))
	var out []string
	for _, name := range append(append([]string(nil), have...), more...) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// SwitchBackOutcome is where PrepareSwitchBack left PayRam.
type SwitchBackOutcome int

const (
	// SwitchBackAsIs: the database fits the previous version as it is;
	// switch back (Restore).
	SwitchBackAsIs SwitchBackOutcome = iota
	// SwitchBackAfterRestore: the backup was restored; switch back.
	SwitchBackAfterRestore
	// StayMoneyMoved: money moved since the backup; the new version was left
	// as it was (LeaveFailedVersion). Do not switch back.
	StayMoneyMoved
	// StayUnchecked: the database could not be judged; the new version was
	// left as it was. Do not switch back.
	StayUnchecked
	// StayDeclined: the person asked said no; the new version was stopped,
	// so both versions are stopped. Do not switch back.
	StayDeclined
	// StayRestoreFailed: the restore failed and changed nothing; the new
	// version was left as it was. Do not switch back.
	StayRestoreFailed
	// StopRestoreUncertain: the restore was cut off while committing, so the
	// database's state is unknown; the new version was stopped, so both are
	// stopped. Do not switch back.
	StopRestoreUncertain
)

// PrepareSwitchBack makes sure the previous version can run on the database
// before Restore switches back to it. It runs CheckDatabase and acts on the
// verdict: the database fits, or the backup must be restored first, which
// happens only when ask (called with the verdict) says yes; otherwise PayRam
// stays where the outcome says. The error is the restore's, when it failed.
func (w *Switch) PrepareSwitchBack(ctx context.Context, job *jobs.Job, ask func(DatabaseVerdict) bool) (SwitchBackOutcome, DatabaseVerdict, error) {
	outcome, verdict, err := w.prepareSwitchBack(ctx, job, ask)
	isGoingBack := outcome == SwitchBackAsIs || outcome == SwitchBackAfterRestore
	removeErr := w.removeAlone(ctx, job.ContainerName)
	for try := 1; removeErr != nil && isGoingBack && w.TryAgain(ctx, try, shortError(removeErr)); try++ {
		removeErr = w.removeAlone(ctx, job.ContainerName)
	}
	if removeErr != nil {
		w.logf("Warning: %v", removeErr)
		if isGoingBack {
			// The previous version would start a second database on the same files.
			verdict.Reason = shortError(removeErr)
			return StayUnchecked, verdict, nil
		}
		return outcome, verdict, err
	}
	switch outcome {
	case StayMoneyMoved, StayUnchecked, StayRestoreFailed:
		w.StartAgainAfterCheck(ctx, job, verdict.Container)
	}
	return outcome, verdict, err
}

// StartAgainAfterCheck starts a new version again that CheckDatabase had to
// stop although it ran (Job.StoppedForCheck), when PayRam stays on it. It
// reports whether it did. Only once the container of StartAlone is gone.
func (w *Switch) StartAgainAfterCheck(ctx context.Context, job *jobs.Job, container string) bool {
	if !job.StoppedForCheck || container == "" {
		return false
	}
	if state, err := w.Docker.State(ctx, container); err == nil && state.Running {
		return true // LeaveFailedVersion put it back to work
	}
	w.logf("Starting the new version again: it was running before the check")
	if err := w.Docker.Start(ctx, container); err != nil {
		w.logf("Warning: the new version could not be started again (%s)", shortError(err))
		return false
	}
	if job.PreviousRestartPolicy != "" {
		if err := w.Docker.UpdateRestartPolicy(ctx, container, job.PreviousRestartPolicy); err != nil {
			w.logf("Warning: %s does not start again by itself after a reboot (%s)", container, shortError(err))
		}
	}
	return true
}

func (w *Switch) prepareSwitchBack(ctx context.Context, job *jobs.Job, ask func(DatabaseVerdict) bool) (SwitchBackOutcome, DatabaseVerdict, error) {
	agreed := false
	for try := 1; ; try++ {
		verdict := w.CheckDatabase(ctx, job)
		switch verdict.Kind {
		case DatabaseFitsPrevious:
			if job.DatabaseCheck == jobs.DatabaseCheckRestored {
				return SwitchBackAfterRestore, verdict, nil
			}
			return SwitchBackAsIs, verdict, nil
		case DatabaseMoneyMoved:
			w.LeaveFailedVersion(ctx, job, verdict.Container)
			return StayMoneyMoved, verdict, nil
		case DatabaseUnreadable:
			if w.TryAgain(ctx, try, verdict.Reason) {
				continue
			}
			if job.DatabaseCheck == jobs.DatabaseCheckRestoring {
				// The updater stopped during a restore, and how far it got cannot
				// be told: neither version may run on that.
				if verdict.Container != "" {
					if err := w.StopFailedVersion(ctx, verdict.Container); err != nil {
						w.logf("Warning: %v", err)
					}
				}
				return StopRestoreUncertain, verdict, errors.New(verdict.Reason)
			}
			w.LeaveFailedVersion(ctx, job, verdict.Container)
			return StayUnchecked, verdict, nil
		}

		if !agreed && !ask(verdict) {
			if err := w.StopFailedVersion(ctx, verdict.Container); err != nil {
				w.logf("Warning: %v", err)
			}
			return StayDeclined, verdict, nil
		}
		agreed = true
		err := w.RestoreDatabase(ctx, job, verdict.ReadThrough)
		if err == nil {
			return SwitchBackAfterRestore, verdict, nil
		}
		w.logf("The restore failed: %s", shortError(err))
		var restoreErr *dbexec.RestoreError
		isUncertain := errors.As(err, &restoreErr) && !restoreErr.Unchanged
		if !isUncertain {
			job.DatabaseCheck = jobs.DatabaseCheckNone
			if saveErr := w.save(job); saveErr != nil {
				w.logf("Warning: %v", saveErr)
			}
		}
		// The next check sees what the database holds, as it does for an updater
		// that starts again after a power cut. A restore that failed by itself
		// (not because its container went away) would only fail again.
		through, stateErr := w.Docker.State(ctx, verdict.ReadThrough)
		if (isUncertain || stateErr != nil || !through.Running) && w.TryAgain(ctx, try, shortError(err)) {
			continue
		}
		if isUncertain {
			// Neither version may run on a database in an unknown state.
			if stopErr := w.StopFailedVersion(ctx, verdict.Container); stopErr != nil {
				w.logf("Warning: %v", stopErr)
			}
			return StopRestoreUncertain, verdict, err
		}
		w.LeaveFailedVersion(ctx, job, verdict.Container)
		return StayRestoreFailed, verdict, err
	}
}

// switchBackTries is how often a step of the way back is tried: giving up
// leaves PayRam down, and Docker can go away for a moment (a restart, an
// update of its own) in the middle of any of them.
const switchBackTries = 3

// TryAgain waits for Docker after try number try of a step failed with why, and
// reports whether the step may be tried once more. Only for steps that can be
// repeated: the check, the restore, FitRestoredDatabase and Restore, which an
// updater that starts again repeats as well.
func (w *Switch) TryAgain(ctx context.Context, try int, why string) bool {
	if try >= switchBackTries || w.WaitForDocker == nil {
		return false
	}
	w.logf("That did not work (%s); waiting for Docker, then trying again", why)
	if !w.WaitForDocker(ctx) {
		return false
	}
	time.Sleep(w.retryPause())
	return true
}

func (w *Switch) retryPause() time.Duration {
	if w.Timing.RetryPause > 0 {
		return w.Timing.RetryPause
	}
	return 10 * time.Second
}
