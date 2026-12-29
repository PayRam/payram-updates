package autoupdate

import (
	"fmt"
	"strings"
	"time"

	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/policy"
	"github.com/payram/payram-updater/internal/recovery"
)

// Status says where automatic updates stand. The API, PayRam and its
// dashboard use these same words.
type Status string

const (
	// StatusOff: the merchant has not turned automatic updates on.
	StatusOff Status = "off"
	// StatusUpToDate: PayRam runs the newest release.
	StatusUpToDate Status = "up_to_date"
	// StatusWaiting: Target installs by itself at InstallAt.
	StatusWaiting Status = "waiting"
	// StatusDue: Target installs now.
	StatusDue Status = "due"
	// StatusRunning: an update is running, whoever started it.
	StatusRunning Status = "running"
	// StatusManualRequired: Target must be installed by a person (Reason).
	StatusManualRequired Status = "manual_required"
	// StatusRetryScheduled: the update to Target failed without changing
	// PayRam; it is tried once more at InstallAt.
	StatusRetryScheduled Status = "retry_scheduled"
	// StatusPaused: an update failed in a way a person should look at.
	StatusPaused Status = "paused"
	// StatusUntrusted: the update policy is not signed by PayRam, or is older
	// than one seen before.
	StatusUntrusted Status = "untrusted_policy"
	// StatusCheckFailed: the policy or PayRam's version could not be read, or
	// the update could not be prepared.
	StatusCheckFailed Status = "check_failed"
)

const (
	// CheckEvery is how often the updater decides again.
	CheckEvery = time.Hour
	// RetryAfter is the wait before the one retry.
	RetryAfter = 24 * time.Hour
	// maxAttempts is how many automatic updates to one release are started.
	maxAttempts = 2
	// maxExtraDelay bounds the random extra delay; it is also never more than
	// a quarter of the release's wait, so an urgent fix stays quick.
	maxExtraDelay = 6 * time.Hour
)

// retryable are the failures that end before PayRam changes and can pass on
// their own. Every other failure (but see interruptedBeforeSwitch), one this
// list does not know included, waits for a person.
var retryable = map[string]bool{
	"DOCKER_PULL_FAILED":         true,
	"DOCKER_DAEMON_DOWN":         true,
	"DISK_SPACE_LOW":             true,
	"POLICY_FETCH_FAILED":        true,
	"MANIFEST_FETCH_FAILED":      true,
	"CONCURRENCY_BLOCKED":        true,
	"PAYRAM_CORE_PORT_NOT_FOUND": true,
	// The backup, or the look at the database before it: nothing was switched
	// yet, and PayRam's programs were started again.
	"BACKUP_FAILED":               true,
	"BACKUP_TIMEOUT":              true,
	"BACKUP_FAILED_AFTER_QUIESCE": true,
	"DATABASE_READ_FAILED":        true,
	// Docker or supervisorctl before the switch.
	// After it, the update ends with a code that says where PayRam is
	// (UPGRADE_ROLLED_BACK, ...) and these are only its CauseCode.
	"DOCKER_CREATE_FAILED": true,
	"DOCKER_ERROR":         true,
	"SUPERVISORCTL_FAILED": true,
	"STATE_SAVE_FAILED":    true,
}

// changedNothing reports whether a failed update ended before PayRam changed,
// for a reason that can pass on its own.
func changedNothing(job *jobs.Job) bool {
	return retryable[job.FailureCode] || interruptedBeforeSwitch(job)
}

// interruptedBeforeSwitch reports whether the updater stopped (restart, crash,
// reboot) before the switch began, in the backup for example. After it, the
// repair ends the job with a code that says where PayRam is, and
// UPGRADE_INTERRUPTED is only its CauseCode. A job without a Source comes from
// an updater that did not note how far it got.
func interruptedBeforeSwitch(job *jobs.Job) bool {
	return job.FailureCode == jobs.FailureUpgradeInterrupted && job.CauseCode == "" && job.Source != ""
}

// needsPerson are the failures after which PayRam may be down, half updated or
// waiting for support. Nothing is installed by itself, whatever the release,
// until an update a person starts succeeds.
var needsPerson = map[string]bool{
	jobs.FailureUpgradeMoneyMoved:        true,
	jobs.FailureUpgradeRestoreFailed:     true,
	jobs.FailureUpgradeRestoreDeclined:   true,
	jobs.FailureUpgradeDatabaseUnchecked: true,
	jobs.FailureRollbackFailed:           true,
	jobs.FailureRollbackPrepareRefused:   true,
}

// runsPreviousVersion reports whether a failed update left PayRam on the
// version it had. A failure before the switch has no CauseCode; one after it
// says so with its own code. Anything else counts as needing a person.
func runsPreviousVersion(job *jobs.Job) bool {
	if needsPerson[job.FailureCode] {
		return false
	}
	return job.CauseCode == "" ||
		job.FailureCode == jobs.FailureUpgradeRolledBack ||
		job.FailureCode == jobs.FailureUpgradeRolledBackRestored
}

const needsPersonReason = "An update needs a person to look at it. Automatic updates start again after an update you start from the dashboard succeeds."

// Input is everything a decision depends on.
type Input struct {
	Enabled bool
	// Policy is the signed policy.
	Policy *policy.Policy
	// CurrentVersion is the version PayRam answers that it runs.
	CurrentVersion string
	UpdaterVersion string
	LastJob        *jobs.Job
	State          State
	Now            time.Time
}

// Decision is what to do now, and the state to keep for the next one.
type Decision struct {
	Status Status `json:"status"`
	// Target is the release it is about ("" when there is none).
	Target string `json:"target,omitempty"`
	// InstallAt is set for StatusWaiting and StatusRetryScheduled.
	InstallAt time.Time `json:"installAt,omitzero"`
	// Reason is a sentence for the merchant.
	Reason string `json:"reason,omitempty"`

	// Next is the release to install now: Target, or one PayRam has to pass
	// on the way to it.
	Next string `json:"-"`

	State State `json:"-"`
}

// Decide is the one place that says whether an update installs by itself.
// It starts nothing and reads nothing. Whatever is missing or unclear means
// no: the merchant's setting, the policy's mark on every release the update
// passes, the wait and the last update must all agree.
func Decide(in Input) Decision {
	d := Decision{Status: StatusOff, State: in.State}
	if !in.Enabled {
		return d
	}
	if recovery.IsStale(in.LastJob, in.Now) {
		d.Status, d.Target = StatusCheckFailed, jobTarget(in.LastJob)
		d.Reason = "The last update stopped before it finished, so nothing is installed by itself. Restart the updater, which puts PayRam right again: sudo systemctl restart payram-updater"
		return d
	}
	if in.LastJob != nil && in.LastJob.IsActive() {
		d.Status, d.Target = StatusRunning, jobTarget(in.LastJob)
		return d
	}
	if in.Policy == nil {
		d.Status, d.Reason = StatusCheckFailed, "The list of versions could not be read. It is tried again within an hour."
		return d
	}
	if int64(in.Policy.Sequence) < in.State.Sequence {
		d.Status, d.Reason = StatusUntrusted, "The list of versions is older than the one this server has already seen, so nothing is installed by itself."
		return d
	}
	d.State.Sequence = int64(in.Policy.Sequence)

	target := strings.TrimSpace(in.Policy.Latest)
	current, err := policy.ParseVersion(in.CurrentVersion)
	latest, latestErr := policy.ParseVersion(target)
	if err != nil || latestErr != nil {
		d.Status, d.Reason = StatusCheckFailed, "The updater could not tell which version PayRam runs, or which one is newest."
		return d
	}
	d.State = d.State.seenRunning(in.CurrentVersion).AfterUpdate(in.LastJob)
	if current.LessThan(latest) {
		d.Target = target
	}
	if d.State.NeedsPerson {
		// Said before anything else: whatever comes next waits for it.
		d.State = d.State.WithoutWait()
		return d.paused(needsPersonReason)
	}
	if d.Target == "" {
		d.Status = StatusUpToDate
		d.State = d.State.WithoutWait()
		return d
	}

	if reason := manualReason(in, target); reason != "" {
		// Forgetting when it was first allowed means that a release pulled
		// back and allowed again waits its full time again.
		d.Status, d.Reason = StatusManualRequired, reason
		d.State = d.State.WithoutWait()
		return d
	}
	// One step at a time, each with its own backup: the next check goes on.
	next := in.Policy.NextStep(in.CurrentVersion, target)
	d.Next = next
	switch {
	case d.State.isPaused(next) && !sameVersion(next, target):
		return d.paused(fmt.Sprintf("PayRam went back from %s, or could not switch to it, so it is not installed by itself again. Every newer version has to pass it, so start the update yourself.", next))
	case d.State.isPaused(target):
		return d.paused(fmt.Sprintf("PayRam went back from %s, or could not switch to it, so it is not installed by itself again. You can start it yourself; the next release is automatic again.", target))
	}

	if !sameVersion(d.State.Target, target) {
		d.State = d.State.WithoutWait()
		d.State.Target, d.State.AllowedSince, d.State.DelayShare = target, in.Now, randomShare()
	}
	if d.State.AllowedSince.IsZero() || d.State.AllowedSince.After(in.Now) {
		d.State.AllowedSince = in.Now // the clock was set back
	}
	wait := in.Policy.Info(target).Wait
	d.InstallAt = d.State.AllowedSince.Add(wait + time.Duration(d.State.DelayShare*float64(min(wait/4, maxExtraDelay))))
	d.Status = StatusWaiting

	if d.State.Attempts >= maxAttempts {
		return d.paused(fmt.Sprintf("The update to %s was tried twice and PayRam still runs %s, so it is not tried again by itself. You can start it yourself once the cause is fixed.", target, in.CurrentVersion))
	}
	if last := in.LastJob; last != nil && last.State == jobs.JobStateFailed && sameVersion(jobTarget(last), next) {
		// Only a failure that changed nothing gets here.
		if retryAt := last.UpdatedAt.Add(RetryAfter); retryAt.After(d.InstallAt) {
			d.InstallAt = retryAt
		}
		d.Status = StatusRetryScheduled
		interrupted := interruptedBeforeSwitch(last)
		happened := fmt.Sprintf("failed and PayRam still runs %s", in.CurrentVersion)
		switch {
		case last.FinishedAStep() && interrupted:
			happened = fmt.Sprintf("was interrupted after its first step, so PayRam runs %s now", in.CurrentVersion)
		case last.FinishedAStep():
			happened = fmt.Sprintf("failed after its first step, so PayRam runs %s now", in.CurrentVersion)
		case interrupted:
			happened = fmt.Sprintf("was interrupted before anything was changed, and PayRam still runs %s", in.CurrentVersion)
		}
		d.Reason = fmt.Sprintf("The update to %s %s. It is tried once more.", target, happened)
	}

	if !in.Now.Before(d.InstallAt) {
		d.Status, d.InstallAt = StatusDue, time.Time{}
	}
	return d
}

func (d Decision) paused(reason string) Decision {
	d.Status, d.Reason, d.InstallAt = StatusPaused, reason, time.Time{}
	return d
}

// manualReason says why the update to target needs a person, or "".
func manualReason(in Input, target string) string {
	releases, published := in.Policy.ReleasesBetween(in.CurrentVersion, target)
	if !published {
		return fmt.Sprintf("Version %s is not in the list of published releases.", target)
	}
	// Oldest first: the reason shown is for the first release in the way.
	for i := len(releases) - 1; i >= 0; i-- {
		info := in.Policy.Info(releases[i])
		if info.AutoUpdate {
			continue
		}
		if info.ManualReason != "" {
			return fmt.Sprintf("Version %s has to be installed by you: %s", releases[i], info.ManualReason)
		}
		return fmt.Sprintf("Version %s has to be installed by you.", releases[i])
	}
	if stop := in.Policy.StopPointBetween(in.CurrentVersion, target, in.UpdaterVersion); stop != nil {
		return strings.TrimSpace(fmt.Sprintf("Version %s has to be installed by you: %s", stop.Version, stop.Reason))
	}
	return ""
}

// jobTarget is the version a job installs: what it resolved to, else what
// was asked for.
func jobTarget(job *jobs.Job) string {
	if job.ResolvedTarget != "" {
		return job.ResolvedTarget
	}
	return job.RequestedTarget
}

func sameVersion(a, b string) bool {
	va, err1 := policy.ParseVersion(a)
	vb, err2 := policy.ParseVersion(b)
	return err1 == nil && err2 == nil && va.Equal(vb)
}
