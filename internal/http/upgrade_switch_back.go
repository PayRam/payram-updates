package http

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/payram/payram-updater/internal/backup"
	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/corecompat"
	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
	"github.com/payram/payram-updater/internal/recovery"
	"github.com/payram/payram-updater/internal/switchover"
)

// restoreQuestionWait is how long the person following an attended update
// has to answer before the backup is restored without them. PayRam is down
// while the question waits, so it is short.
const restoreQuestionWait = 3 * time.Minute

// dataRemovedByRestore says what restoring the pre-update backup removes and
// what comes back. Checked against payram-core: each chain's listener keeps
// its block cursor in the database (blockchains.height) and re-reads every
// block after it, with no look-back limit, watching the payment addresses in
// deposit_addresses. A restore is refused when the new version handed out a
// payment address after the backup, so every address a customer can pay to
// is watched again.
const dataRemovedByRestore = "Anything PayRam recorded after that time is removed from the database, such as invoices created and deposits detected since then." +
	" PayRam then reads the blockchain again from where it stood at that time, so those deposits are found again (and their webhooks are sent again)."

// makeDatabaseFitForSwitchBack runs before PayRam is switched back to the
// previous version after the new one failed. The new version migrates the
// database when it starts, and the previous version may not work on a
// migrated database (it rejects API keys an encrypting migration rewrote,
// for one), so Switch.PrepareSwitchBack decides first:
//   - the database fits the previous version: switch back as it is;
//   - the new version changed it and moved no money since the backup: ask
//     the person following the update at root's command line (anyone else
//     gets the default, yes), restore the backup, then switch back;
//   - it changed it and moved money, or it cannot be told: neither restore
//     nor switch back. PayRam stays on the new version and support looks.
//
// It returns true when the switch back may go ahead (and whether the new
// version never started). When it returns false it has ended the job.
func (s *Server) makeDatabaseFitForSwitchBack(ctx context.Context, sw *switchover.Switch, job *jobs.Job, causeCode, reason string) (proceed, neverStarted bool) {
	from, target := versionNames(job)
	takenAt := formatBackupTime(job.BackupTakenAt)
	s.setProgress(job, jobs.JobStateVerifying, "Checking whether the new version changed the database before switching back")
	outcome, verdict, err := sw.PrepareSwitchBack(ctx, job, func(verdict switchover.DatabaseVerdict) bool {
		return s.askToRestore(job, fmt.Sprintf(
			"PayRam %s failed its checks (%s) after it had changed the database (%s). To switch back to %s, the updater restores the backup taken at %s first. %s It sent no payout and gave out no new payment address after the backup, so nothing can be paid twice, and every deposit, and any sweep to your own wallet, is found again on the blockchain. An invoice created since then has to be created again. Restore the backup and switch back to %s? Answer no to leave both versions stopped and get the recovery steps.",
			target, reason, verdict.Changes, from, takenAt, dataRemovedByRestore, from))
	})
	left := describeContainer(ctx, sw, verdict.Container)
	backupKept := backupPathOrUnknown(job.BackupPath)

	switch outcome {
	case switchover.SwitchBackAsIs:
		return true, verdict.NeverStarted
	case switchover.SwitchBackAfterRestore:
		return true, false
	case switchover.StayMoneyMoved:
		s.finishFailed(job, jobs.FailureUpgradeMoneyMoved, causeCode, fmt.Sprintf(
			"The update to %s did not complete (%s). Before it failed, the new version had changed the database (%s), and after the backup was taken it %s. Restoring the backup would make PayRam forget that (a payout could be sent twice, a customer's payment go unseen), and %s cannot run on the changed database, so the updater did neither: PayRam was left on %s%s. Do not restore the backup. Contact PayRam support with the updater log; the backup is kept at %s.",
			target, reason, verdict.Changes, strings.Join(backup.DescribeMoneyRecords(verdict.MoneyTables), ", "), from, target, left, backupKept))
	case switchover.StayUnchecked:
		s.finishFailed(job, jobs.FailureUpgradeDatabaseUnchecked, causeCode, fmt.Sprintf(
			"The update to %s did not complete (%s), and the updater could not check the database: %s. Without knowing whether the new version changed the database or moved money, neither restoring the backup nor switching back to %s is safe, so PayRam was left on %s%s. Do not restore the backup on your own. Contact PayRam support with the updater log; the backup is kept at %s.",
			target, reason, verdict.Reason, from, target, left, backupKept))
	case switchover.StayDeclined:
		s.finishFailed(job, jobs.FailureUpgradeRestoreDeclined, causeCode, fmt.Sprintf(
			"The update to %s did not complete (%s). The new version had changed the database, and the restore of the backup taken at %s was declined, so PayRam is stopped: the new version's container %s and the previous version's container %s are both stopped, and the database is as the new version left it. The backup is kept at %s. Follow the recovery steps.",
			target, reason, takenAt, recovery.ShellQuote(verdict.Container), recovery.ShellQuote(switchover.PreviousName(job.ContainerName)), backupKept))
	case switchover.StopRestoreUncertain:
		s.finishFailed(job, jobs.FailureUpgradeRestoreFailed, causeCode, fmt.Sprintf(
			"The update to %s did not complete (%s). The new version had changed the database, so the backup taken at %s had to be restored before switching back to %s, but the restore was cut off while committing and it is not certain whether the database was replaced (%v). Both versions were left stopped: neither may run before the database is checked. Contact PayRam support with the updater log now; do not start PayRam or restore anything on your own.",
			target, reason, takenAt, from, err))
	default: // switchover.StayRestoreFailed
		s.finishFailed(job, jobs.FailureUpgradeRestoreFailed, causeCode, fmt.Sprintf(
			"The update to %s did not complete (%s). The new version had changed the database, so the backup taken at %s had to be restored before switching back to %s, but the restore failed and nothing was changed (%v). The database is as the new version left it, so PayRam was left on %s%s. Contact PayRam support with the updater log; do not restore the backup on your own.",
			target, reason, takenAt, from, err, target, left))
	}
	return false, false
}

// prepareOlderVersion runs `payram prepare-rollback` in the new version's
// container before PayRam is switched back to a release older than v3.14.
// Since v3.14 PayRam seals its secrets in a new format and the bundled
// database wants a random password, neither of which the older release can
// use; the command puts both back. v3.14's startup rewrites the database
// login before any program starts, so a container that ran at all needs it,
// stopped or not. It returns true when the switch back may go ahead:
//   - nothing to prepare: the releases are on the same side of v3.14, or the
//     new container never started;
//   - the backup was restored, so the data is the older version's own again:
//     only the database's login and the marks of the conversion are set back,
//     with the new container stopped (it would migrate the restored data);
//   - the command succeeded. A container that ran and is stopped is not started
//     for it: that would run its migrations.
//
// When it cannot be prepared the older version is not started and the job
// ends with ROLLBACK_PREPARE_REFUSED, saying whether the new version's
// container may have been changed. A changed one is restarted: its startup
// applies its own login and secrets again. An unchanged one keeps running.
func (s *Server) prepareOlderVersion(ctx context.Context, sw *switchover.Switch, job *jobs.Job, causeCode, reason string) bool {
	from, target := versionNames(job)
	name := job.ContainerName
	refused := func(why string) bool {
		s.finishFailed(job, jobs.FailureRollbackPrepareRefused, causeCode, fmt.Sprintf(
			"The update to %s did not complete (%s), and %s, so the updater could not make PayRam ready to go back to %s and changed nothing more. The backup is kept at %s. Contact PayRam support with the updater log; do not start the older version or restore the backup on your own.",
			target, reason, why, from, backupPathOrUnknown(job.BackupPath)))
		return false
	}
	if job.RollbackPrepare == jobs.RollbackPrepareUndoing {
		return refused(fmt.Sprintf("the updater stopped while it was putting %s's own container back", target))
	}
	states := map[string]dockerexec.ContainerState{}
	for _, wanted := range []string{name, switchover.PreviousName(name)} {
		state, err := sw.Docker.State(ctx, wanted)
		for try := 1; err != nil && try < 5; try++ {
			// The job stays active meanwhile, as in a repair: ended, nothing
			// would put PayRam right once Docker is back.
			if !s.waitForDocker(ctx, job) {
				return false
			}
			time.Sleep(max(s.switchTiming.PollInterval, time.Millisecond))
			state, err = sw.Docker.State(ctx, wanted)
		}
		if err != nil {
			return refused(fmt.Sprintf("its containers could not be read (%v)", err))
		}
		states[wanted] = state
	}
	state := states[name]
	if job.RollbackPrepare == jobs.RollbackPrepareStarted && states[switchover.PreviousName(name)].Exists && !state.HasStarted {
		return refused(fmt.Sprintf("%s's own container is not the one the updater left there", target)) // replaced, and cut off before it was saved
	}
	if !state.Exists || !states[switchover.PreviousName(name)].Exists {
		// Without the previous container, it has its own name back already (the
		// updater stopped after that): what runs there now is the older version.
		return true
	}
	_, currentTag := container.SplitImage(state.Image)
	_, olderTag := container.SplitImage(job.PreviousImage)
	currentVersion := s.releaseVersion(ctx, name, currentTag)
	olderVersion := s.releaseVersion(ctx, switchover.PreviousName(name), olderTag, job.FromVersion)
	crossing := container.MustPrepareRollback(currentVersion, olderVersion)
	if job.DatabaseCheck == jobs.DatabaseCheckRestored && (crossing || container.RollsBackPastKeysInFile(currentVersion, backup.VersionOfBackup(job.BackupPath))) {
		s.jobStore.AppendLog("The restored database holds data and secrets from before v3.14; the marks that it was converted are removed, and an older version gets its database login back")
		err := sw.FitRestoredDatabase(ctx, name, crossing)
		for try := 1; err != nil && sw.TryAgain(ctx, try, err.Error()); try++ {
			err = sw.FitRestoredDatabase(ctx, name, crossing)
		}
		if err != nil {
			s.finishFailed(job, jobs.FailureRollbackPrepareRefused, causeCode, fmt.Sprintf(
				"The update to %s did not complete (%s). The backup taken at %s was restored, but the database could not be made ready for %s (%v), so PayRam was left stopped. Nothing is lost. Contact PayRam support with the updater log; do not start the new version, which would change the restored database.",
				target, reason, formatBackupTime(job.BackupTakenAt), from, err))
			return false
		}
		return true
	}
	if !crossing || job.RollbackPrepare == jobs.RollbackPrepareDone {
		return true
	}
	if !state.HasStarted {
		s.jobStore.AppendLog(fmt.Sprintf("The new version's container never started, so it changed nothing `payram prepare-rollback` would undo; switching back to %s without it", from))
		return true
	}

	// Saved around it: the command locks the container, which only the job can
	// tell an updater that starts again after a power cut.
	savePrepare := func(state string) error {
		job.RollbackPrepare = state
		return s.jobStore.Save(job)
	}
	if !state.Running {
		// A start runs its whole start-up, migrations included, on a database just
		// judged unchanged; and what it changed before it stopped (the login, the
		// secrets) cannot be told from outside. So a person looks.
		left, undone := "stopped", ""
		if job.RollbackPrepare == jobs.RollbackPrepareStarted {
			// The power failed while the command ran: the container may be locked.
			_ = savePrepare(jobs.RollbackPrepareUndoing)
			result := sw.UndoPrepare(ctx, name, job.PreviousRestartPolicy)
			s.jobStore.AppendLog(result.Message)
			undone = " " + result.Message // when it is stopped, how to get it running
			if result.Outcome != switchover.PreparedStopped {
				left = "running again"
			}
		} else if sw.StartAgainAfterCheck(ctx, job, name) {
			left = "running again"
		}
		s.finishFailed(job, jobs.FailureRollbackPrepareRefused, causeCode, fmt.Sprintf(
			"The update to %s did not complete (%s), and its container %s is not running, so the updater could not make PayRam ready to go back to %s: %s may have changed the database login and secrets when it started, which %s cannot use. The updater did not switch back: PayRam was left on %s, %s.%s No payout was sent and the backup is kept at %s. Contact PayRam support with the updater log; do not start the older version or restore the backup on your own.",
			target, reason, recovery.ShellQuote(name), from, target, from, target, left, undone, backupPathOrUnknown(job.BackupPath)))
		return false
	}

	prepErr := savePrepare(jobs.RollbackPrepareStarted)
	if prepErr == nil {
		prepErr = sw.PrepareRollback(ctx, name)
	} else {
		prepErr = &switchover.PrepareRollbackError{Reason: fmt.Sprintf("the updater could not save its progress (%v)", prepErr)}
	}
	if prepErr == nil {
		if err := savePrepare(jobs.RollbackPrepareDone); err != nil {
			s.jobStore.AppendLog(fmt.Sprintf("Warning: %v", err))
		}
		return true
	}
	var failure *switchover.PrepareRollbackError
	changed := !errors.As(prepErr, &failure) || failure.Changed
	if !s.waitForDocker(ctx, job) {
		return false // the job stays active, for the updater that starts next
	}

	var whereItIs string
	switch {
	case changed:
		// The command locks the container it ran in (it exits at once on every
		// start until `payram cancel-rollback`), so it is unlocked and
		// restarted, or replaced by a new one made from its own settings, and
		// the message says which.
		_ = savePrepare(jobs.RollbackPrepareUndoing)
		result := sw.UndoPrepare(ctx, name, job.PreviousRestartPolicy)
		s.jobStore.AppendLog(result.Message)
		switch result.Outcome {
		case switchover.PreparedStopped:
			whereItIs = result.Message
		default:
			whereItIs = result.Message + " It runs the new version again; check `docker logs " + recovery.ShellQuote(name) + "` if it does not answer."
		}
	default:
		_ = savePrepare("")
		sw.LeaveFailedVersion(ctx, job, name)
		whereItIs = fmt.Sprintf("Nothing was changed and the new version's container %s keeps running.", recovery.ShellQuote(name))
	}
	s.finishFailed(job, jobs.FailureRollbackPrepareRefused, causeCode, fmt.Sprintf(
		"The update to %s did not complete (%s), and PayRam could not be made ready to go back to %s: %v. %s cannot open the secrets or log in to the database the way the new version left them, so the updater did not switch back: PayRam was left on %s. %s Restoring the pre-update backup by hand is a last resort and can send a payout twice if one was sent since the backup was taken: do not do it before talking to PayRam support. The backup is kept at %s.",
		target, reason, from, prepErr, from, target, whereItIs, backupPathOrUnknown(job.BackupPath)))
	return false
}

// releaseVersion says which release a container runs, by the one rule: its
// image's version label, then its image tag, then the fallbacks (the version
// the job recorded). "" when none reads as a release number.
func (s *Server) releaseVersion(ctx context.Context, containerName, tag string, fallbacks ...string) string {
	read := s.versionLabel
	if read == nil {
		read = func(ctx context.Context, name string) (string, error) {
			return corecompat.VersionFromLabels(ctx, s.config.DockerBin, name)
		}
	}
	var labels map[string]string
	if label, err := read(ctx, containerName); err == nil {
		labels = map[string]string{container.VersionLabel: label}
	}
	return container.ReleaseVersion(labels, tag, fallbacks...)
}

// versionNames are the versions a job's messages name.
func versionNames(job *jobs.Job) (from, target string) {
	from = job.FromVersion
	if from == "" {
		from = "the previous version"
	}
	return from, baseVersionTag(job.ResolvedTarget)
}

// formatBackupTime is how a message names the backup's time.
func formatBackupTime(t time.Time) string {
	if t.IsZero() {
		return "the start of the update"
	}
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}

// describeContainer names the container PayRam was left on, and whether it
// runs, when there is one.
func describeContainer(ctx context.Context, sw *switchover.Switch, name string) string {
	if name == "" {
		return ""
	}
	running := "stopped"
	if state, err := sw.Docker.State(ctx, name); err == nil && state.Running {
		running = "running"
	}
	return fmt.Sprintf(" (container %s, %s)", recovery.ShellQuote(name), running)
}

// askToRestore asks the person following an attended update whether to
// restore the backup and switch back, and returns the answer. An unattended
// update (dashboard, auto-update, a repair after a restart), a question no
// one answers within restoreQuestionWait, and an updater that is stopping
// all take the default: restore. No person can be asked while PayRam is down
// for anyone but the one at the command line.
func (s *Server) askToRestore(job *jobs.Job, text string) bool {
	if !job.Attended || s.repairing.Load() {
		// A question an updater that stopped had asked is answered by no one.
		job.Question = nil
		return true
	}
	wait := s.questionWait
	if wait <= 0 {
		wait = restoreQuestionWait
	}
	question := &jobs.Question{
		ID:       fmt.Sprintf("%s-restore-%d", job.JobID, time.Now().UnixNano()),
		Text:     text,
		Deadline: time.Now().Add(wait).UTC(),
	}
	answers := s.answers.open(question.ID)
	defer s.answers.close()

	job.Question = question
	s.setProgress(job, jobs.JobStateVerifying, "Waiting for an answer at the command line: restore the backup and switch back?")
	s.jobStore.AppendLog("Asking at the command line before restoring the backup: " + text)
	defer func() {
		job.Question = nil
		s.setProgress(job, jobs.JobStateVerifying, job.Message)
	}()

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case restore := <-answers:
			if restore {
				s.jobStore.AppendLog("Answered yes: restoring the backup")
			} else {
				s.jobStore.AppendLog("Answered no: the backup is not restored")
			}
			return restore
		case <-deadline.C:
			s.jobStore.AppendLog(fmt.Sprintf("No answer within %s: restoring the backup (the default)", wait))
			return true
		case <-tick.C:
			if s.shuttingDown.Load() {
				s.jobStore.AppendLog("The updater is stopping: restoring the backup (the default) instead of waiting for an answer")
				return true
			}
		}
	}
}

// answerBox hands an answer to the one question an update can wait on.
type answerBox struct {
	mu sync.Mutex
	id string
	ch chan bool
}

func (b *answerBox) open(id string) <-chan bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.id, b.ch = id, make(chan bool, 1)
	return b.ch
}

func (b *answerBox) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.id, b.ch = "", nil
}

// deliver passes an answer to the waiting question with this ID. It reports
// false when no such question waits (answered already, or past its deadline).
func (b *answerBox) deliver(id string, restore bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil || b.id != id {
		return false
	}
	select {
	case b.ch <- restore:
		return true
	default:
		return false
	}
}

// switchDatabase reaches PayRam's database for a switch back the way the
// pre-update backup did (backup.ContainerBackupExecutor), so the check and
// the restore work on the database that backup came from.
type switchDatabase struct {
	containers *backup.ContainerBackupExecutor
	restorer   *backup.Manager
	docker     *dockerexec.Runner
}

// aloneStartWait is how long a database left by a version that exited may take
// to put itself right before it answers.
const aloneStartWait = 5 * time.Minute

// aloneScript is all a container made by StartAlone runs: PostgreSQL on the
// bundled database's files, as supervisord starts it, or nothing at all for an
// external database (the restore needs a container for PayRam's keys folder).
// PostgreSQL runs as the owner of the files: images number their postgres user
// differently, and only a full start of PayRam gives the files the new number.
const aloneScript = `data=/var/lib/payram/db/postgres
if [ "$1" = bundled ]; then
  chmod 1777 /var/run/postgresql
  cd / && exec setpriv --reuid="$(stat -c %u "$data")" --regid="$(stat -c %g "$data")" --clear-groups "$(ls -d /usr/lib/postgresql/*/bin | tail -n 1)/postgres" -D "$data" -c listen_addresses=
fi
trap 'exit 0' INT
sleep infinity &
wait`

func (d switchDatabase) StartAlone(ctx context.Context, failed, alone string) error {
	state, err := container.NewInspector(d.docker.DockerBin, logger.StdLogger()).ExtractRuntimeState(ctx, failed)
	if err != nil {
		return err
	}
	kind := "external"
	if container.BundledDatabase(container.EnvValue(state.Env, "POSTGRES_HOST")) {
		kind = "bundled"
	}
	// No network and no restart: nothing in it can reach a chain or come back.
	args := []string{"run", "-d", "--name", alone, "--restart", "no", "--network", "none", "--volumes-from", failed, "--stop-signal", "INT"}
	for _, entry := range state.Env {
		name, _, _ := strings.Cut(entry, "=")
		args = append(args, "-e", name)
	}
	args = append(args, "--entrypoint", "sh", state.Image, "-c", aloneScript, "sh", kind)
	if err := d.docker.RunWithEnv(ctx, args, state.Env); err != nil {
		return err
	}
	if kind == "external" {
		return nil
	}
	deadline := time.Now().Add(aloneStartWait)
	for {
		ready, err := d.docker.Exec(ctx, alone, "pg_isready", "-q", "-h", "/var/run/postgresql")
		if err == nil && ready.ExitCode == 0 {
			return nil
		}
		if state, stateErr := d.docker.State(ctx, alone); stateErr == nil && !state.Running {
			return fmt.Errorf("the database stopped while starting (exit code %d)", state.ExitCode)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the database did not answer within %s", aloneStartWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (d switchDatabase) ReadState(ctx context.Context, container string) (*jobs.DatabaseState, error) {
	return d.containers.ReadDatabaseState(ctx, container)
}

func (d switchDatabase) RestoreBackup(ctx context.Context, container, backupPath string, alone bool) (string, error) {
	target, err := d.containers.ResolveDatabase(ctx, container)
	if err != nil {
		return "", err
	}
	result, err := d.restorer.RestoreBackup(ctx, backupPath, backup.RestoreOptions{
		Confirmed: true,
		// The update holds the container lock already.
		ContainerLockHeld: true,
		Database:          target,
		NoPrograms:        alone,
		ForItsOwnVersion:  true,
	})
	if err != nil {
		return "", err
	}
	return result.SafetyBackupPath, nil
}

func (d switchDatabase) RestoreKeys(ctx context.Context, name, backupPath string) error {
	target, err := d.containers.ResolveDatabase(ctx, name)
	if err != nil {
		return err
	}
	return d.restorer.RestoreKeys(ctx, target, backupPath)
}

func (d switchDatabase) FitForOlderData(ctx context.Context, name, previous string, resetLogin bool) error {
	state, err := container.NewInspector(d.docker.DockerBin, logger.StdLogger()).ExtractRuntimeState(ctx, previous)
	if err != nil {
		return err
	}
	remove := []string{"rm", "-f", "--"}
	for _, mark := range container.SealedMarkNames {
		remove = append(remove, path.Join(container.KeysDir(state.Env), mark))
	}
	if result, err := d.docker.Exec(ctx, name, remove...); err != nil {
		return err
	} else if result.ExitCode != 0 {
		return fmt.Errorf("the marks of the conversion could not be removed (exit code %d)", result.ExitCode)
	}
	if !resetLogin || !container.BundledDatabase(container.EnvValue(state.Env, "POSTGRES_HOST")) {
		return nil
	}
	user, password := container.EnvValue(state.Env, "POSTGRES_USERNAME"), container.EnvValue(state.Env, "POSTGRES_PASSWORD")
	if user != "" && user != "payram" && password == "" {
		return nil // PayRam's start-up leaves such a login as it is
	}
	if user == "" || password == "" {
		return fmt.Errorf("container %s does not say which database login it uses", previous)
	}
	// On stdin: a command line can be read by every user of the server.
	statement := fmt.Sprintf("ALTER ROLE %s PASSWORD %s;\n", quoteSQL(user, `"`), quoteSQL(password, `'`))
	result, err := d.docker.ExecStream(ctx, name, strings.NewReader(statement), nil,
		"setpriv", "--reuid=postgres", "--regid=postgres", "--init-groups", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", "/var/run/postgresql", "-d", "postgres")
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("the database login could not be set back (psql exit code %d)", result.ExitCode)
	}
	return nil
}

func quoteSQL(value, quote string) string {
	return quote + strings.ReplaceAll(value, quote, quote+quote) + quote
}

// supervisorPrograms runs PayRam's programs with supervisorctl.
type supervisorPrograms struct {
	s *Server
}

// Running lists every PayRam program that runs, starts, or will be started
// again by supervisord (BACKOFF). SUPERVISOR_INCLUDE does not narrow it:
// while the database is checked and restored, nothing of the new version may
// be able to send a payout.
func (p supervisorPrograms) Running(ctx context.Context, container string) ([]string, error) {
	running, err := p.s.listAppPrograms(ctx, container, nil, "RUNNING", "STARTING", "BACKOFF")
	if errors.Is(err, errSupervisorUnavailable) {
		return nil, switchover.ErrNoSupervisor
	}
	return running, err
}

func (p supervisorPrograms) Stop(ctx context.Context, container string, programs []string) error {
	return p.s.supervisorctlStop(ctx, container, programs)
}

func (p supervisorPrograms) Start(ctx context.Context, container string, programs []string) error {
	return p.s.supervisorctlStart(ctx, container, programs)
}
