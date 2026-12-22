package switchover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/recovery"
)

// Executor runs a program inside a running container.
type Executor interface {
	Exec(ctx context.Context, container string, argv ...string) (dockerexec.ExecResult, error)
}

// prepareRollbackTimeout bounds the command. It re-seals every secret in the
// database, which takes seconds; a command that has not answered in this long
// is stuck (an image without the command would start the server instead), and
// a rollback must not wait on it forever. It is enforced inside the container
// by `timeout`, which kills the command; killing only the docker client would
// leave it running there, still changing the database.
var prepareRollbackTimeout = 10 * time.Minute

// prepareRollbackGrace is how much longer the docker client waits than the
// in-container timeout, so the container's own `timeout` (exit 124) is what
// ends a stuck command, not the client giving up first.
var prepareRollbackGrace = 30 * time.Second

// Exit codes of `payram prepare-rollback`. It prints exactly one JSON line,
// {"ok":bool,"changed":bool,"error":"..."}, whatever happens:
//
//	0  ok
//	2  refused, nothing was changed
//	3  failed after a partial change
//
// Any other result (another exit code, 124 from `timeout`, no answer, docker
// failing) is treated as a failure after a change: the container may have
// been left on a state the version that runs in it cannot use.
const (
	prepareRollbackExitRefused = 2
	prepareRollbackExitTimeout = 124
)

// PrepareRollbackError says `payram prepare-rollback` did not succeed, so the
// older version must not be started. Changed is whether the container it ran
// in may have been changed (false only when PayRam itself said it refused and
// changed nothing). A changed container must be restarted: its startup puts
// the database login and the secrets back the way its own version expects.
type PrepareRollbackError struct {
	Reason  string
	Changed bool
}

func (e *PrepareRollbackError) Error() string {
	return "PayRam could not be prepared for the older version: " + e.Reason
}

// PrepareRollback runs `/payram prepare-rollback` in the running container
// that is about to be replaced by an older release. From v3.14 PayRam seals
// its secrets in a new format and the bundled database wants a random
// password; the command (idempotent, one JSON line) re-seals every value in
// the legacy format and restores the database login the older version
// expects. Restoring the pre-update database backup cannot do this: it holds
// no database logins, and it would forget every payout made since.
//
// It returns nil when the command succeeds and a *PrepareRollbackError in
// every other case. After a nil return, and after an error whose Changed is
// true, the container is remembered as prepared (locked: PayRam leaves a
// marker in it that makes it exit at once on every start until `payram
// cancel-rollback` removes it): if the older version then does not end up
// running, UndoPrepare, or Restore, puts it back to work.
func (w *Switch) PrepareRollback(ctx context.Context, container string) error {
	if w.Exec == nil {
		return &PrepareRollbackError{Reason: "the updater cannot run commands inside PayRam's container"}
	}
	seconds := int((prepareRollbackTimeout + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	ctx, cancel := context.WithTimeout(ctx, prepareRollbackTimeout+prepareRollbackGrace)
	defer cancel()
	w.logf("Preparing %s for the older version: payram prepare-rollback (re-seals secrets in the older format and puts the database login back)", container)
	result, err := w.Exec.Exec(ctx, container, "timeout", fmt.Sprintf("%d", seconds), "/payram", "prepare-rollback")
	if err != nil {
		w.preparedName = container
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback did not finish within %s in %s", prepareRollbackTimeout, container), Changed: true}
		}
		return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback could not be run in %s: %s", container, shortError(err)), Changed: true}
	}
	answer := parsePrepareAnswer(result)
	switch {
	case result.ExitCode == 0 && !answer.explicitlyNotOK:
		w.preparedName = container
		w.logf("payram prepare-rollback finished: %s", answer.text)
		return nil
	case result.ExitCode == 0:
		w.preparedName = container
		return &PrepareRollbackError{Reason: answer.text, Changed: true}
	case result.ExitCode == prepareRollbackExitRefused:
		// PayRam says nothing was changed; if its answer says otherwise, the
		// more careful of the two is believed.
		changed := answer.changedReported && answer.changed
		if changed {
			w.preparedName = container
		}
		return &PrepareRollbackError{Reason: answer.text, Changed: changed}
	case result.ExitCode == prepareRollbackExitTimeout:
		w.preparedName = container
		return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback did not finish within %s in %s and was stopped", prepareRollbackTimeout, container), Changed: true}
	default:
		w.preparedName = container
		return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback failed in %s (exit %d): %s", container, result.ExitCode, answer.text), Changed: true}
	}
}

// StartForPrepare starts a stopped container that has run before, so that
// `payram prepare-rollback` can run in it. v3.14's startup rewrites the
// database login before any program starts, so a version that ran even once
// must be prepared, and a stopped container cannot run the command. It waits
// for the database to accept connections (pg_isready; a container without
// the tool is given the benefit of the doubt) and stops the programs it
// started, so nothing signs or sends while the command runs. When it fails
// the container is stopped again, as it was.
func (w *Switch) StartForPrepare(ctx context.Context, container string) error {
	if w.Exec == nil {
		return errors.New("the updater cannot run commands inside PayRam's container")
	}
	w.logf("Starting %s only to prepare it for the older version", container)
	if err := w.Docker.Start(ctx, container); err != nil {
		return fmt.Errorf("it could not be started: %s", shortError(err))
	}
	stopAgain := func(cause error) error {
		if err := w.Docker.Stop(ctx, container); err != nil {
			w.logf("Warning: %s could not be stopped again: %s", container, shortError(err))
		}
		return cause
	}

	timing := w.timing()
	deadline := time.Now().Add(timing.ReadyTimeout)
	for {
		result, err := w.Exec.Exec(ctx, container, "pg_isready", "-q")
		if err == nil && result.ExitCode == 0 {
			break
		}
		if err == nil && (result.ExitCode == 126 || result.ExitCode == 127) {
			break // no pg_isready here: carry on, the command will say
		}
		if time.Now().After(deadline) {
			return stopAgain(fmt.Errorf("its database did not accept connections within %s", timing.ReadyTimeout))
		}
		if err := sleep(ctx, timing.PollInterval); err != nil {
			return stopAgain(err)
		}
	}

	if w.Programs != nil {
		running, err := w.Programs.Running(ctx, container)
		if err != nil && !errors.Is(err, ErrNoSupervisor) {
			return stopAgain(fmt.Errorf("its programs could not be listed: %s", shortError(err)))
		}
		if len(running) > 0 {
			w.logf("Stopping the programs the start brought up, so nothing signs or sends meanwhile: %s", strings.Join(running, ", "))
			if err := w.Programs.Stop(ctx, container, running); err != nil {
				return stopAgain(fmt.Errorf("its programs could not be stopped: %s", shortError(err)))
			}
		}
	}
	return nil
}

// cancelRollbackTimeout bounds `payram cancel-rollback`, which removes a
// marker and answers at once.
const cancelRollbackTimeout = 60

// PreparedOutcome says where UndoPrepare left a container that had been
// prepared for a rollback.
type PreparedOutcome string

const (
	// PreparedRestarted: the marker was removed in the running container
	// (`payram cancel-rollback`) and the container restarted.
	PreparedRestarted PreparedOutcome = "restarted"
	// PreparedRecreated: the container could not be unlocked in place (or
	// was stopped), so a new one was created from the same image and
	// settings and started; the locked one is kept aside, stopped.
	PreparedRecreated PreparedOutcome = "recreated"
	// PreparedStopped: neither worked. PayRam is stopped, and the locked
	// container exits at once if it is started.
	PreparedStopped PreparedOutcome = "stopped"
)

// UndoResult is what UndoPrepare did, in words a job message can carry.
type UndoResult struct {
	Outcome PreparedOutcome
	Message string
}

// PreparedName is the name a locked container is kept under once it has been
// replaced by a new one made from its image and settings.
func PreparedName(name string) string { return name + "-prepared" }

// UndoPrepare puts back to work a container `payram prepare-rollback` ran in,
// when the older version does not end up running. PayRam's prepare leaves a
// marker in the container's own filesystem that makes it exit at once on every
// start and restart (the older version's secrets and database login are in
// place, which this version cannot use) until `payram cancel-rollback`
// removes it. So:
//   - a running container is unlocked with `payram cancel-rollback` and then
//     restarted, so its startup applies its own login and secrets again;
//   - a stopped one is never started: a new container is created from the
//     same image and settings (it has no marker), and the locked one is kept
//     aside as PreparedName;
//   - when unlocking fails, the container is replaced the same way.
//
// restartPolicy is the policy the container gets back ("" keeps the one it
// has). The message says what actually happened. Every path that puts a
// prepared container back goes through here.
func (w *Switch) UndoPrepare(ctx context.Context, name, restartPolicy string) UndoResult {
	result := w.undoPrepare(ctx, name, restartPolicy)
	w.undone = &result
	return result
}

func (w *Switch) undoPrepare(ctx context.Context, name, restartPolicy string) UndoResult {
	state, err := w.Docker.State(ctx, name)
	if err == nil && state.Running {
		if cancelled, why := w.cancelRollback(ctx, name); cancelled {
			w.logf("Restarting %s so it puts its own database login and secrets back", name)
			if err := w.Docker.Restart(ctx, name); err == nil {
				w.preparedName = ""
				if restartPolicy != "" {
					if err := w.Docker.UpdateRestartPolicy(ctx, name, restartPolicy); err != nil {
						w.logf("Warning: %s does not start again by itself after a reboot (%s)", name, shortError(err))
					}
				}
				return UndoResult{PreparedRestarted, fmt.Sprintf("The container %s had been prepared for the older version; the updater removed that lock (`payram cancel-rollback`) and restarted it, and it is running.", recovery.ShellQuote(name))}
			} else {
				w.logf("Could not restart %s after unlocking it (%s); recreating it instead", name, shortError(err))
			}
		} else {
			w.logf("Could not unlock %s (%s); recreating it instead", name, why)
		}
	}
	return w.recreatePrepared(ctx, name, name, restartPolicy)
}

// cancelRollback runs `payram cancel-rollback` in a running container.
func (w *Switch) cancelRollback(ctx context.Context, name string) (bool, string) {
	if w.Exec == nil {
		return false, "the updater cannot run commands inside PayRam's container"
	}
	ctx, cancel := context.WithTimeout(ctx, (cancelRollbackTimeout+30)*time.Second)
	defer cancel()
	w.logf("Removing the rollback lock: payram cancel-rollback in %s", name)
	result, err := w.Exec.Exec(ctx, name, "timeout", fmt.Sprintf("%d", cancelRollbackTimeout), "/payram", "cancel-rollback")
	switch {
	case err != nil:
		return false, shortError(err)
	case result.ExitCode != 0:
		return false, fmt.Sprintf("exit %d: %s", result.ExitCode, parsePrepareAnswer(result).text)
	}
	return true, ""
}

// recreatePrepared replaces the locked container `from` with a new one named
// `name`, made from the same image and settings, and starts it. `from` is
// stopped first and kept as PreparedName(name). When it cannot, `from` is
// left stopped (named as it was when this is possible) and the result says
// exactly what to do.
func (w *Switch) recreatePrepared(ctx context.Context, from, name, restartPolicy string) UndoResult {
	result := w.replaceLocked(ctx, from, name, restartPolicy)
	w.undone = &result
	return result
}

func (w *Switch) replaceLocked(ctx context.Context, from, name, restartPolicy string) UndoResult {
	aside := PreparedName(name)
	stopped := func(why string) UndoResult {
		kept := from
		if state, err := w.Docker.State(ctx, aside); err == nil && state.Exists {
			kept = aside
		}
		return UndoResult{PreparedStopped, fmt.Sprintf(
			"PayRam is stopped: its container %s was prepared for the older version, which locks it so that it exits at once when started (`docker start` will not work), and the updater could not replace it (%s). Recreate it from the same image and settings: remove it with `docker rm %s`, then run PayRam's installer again (it recreates the container on the same data folder). The data is untouched. Contact PayRam support if that does not bring PayRam up.",
			recovery.ShellQuote(kept), why, recovery.ShellQuote(kept))}
	}
	if w.RecreateSpec == nil {
		return stopped("the updater has no way to read the container's settings")
	}
	spec, err := w.RecreateSpec(ctx, from)
	if err != nil {
		return stopped("its settings could not be read: " + shortError(err))
	}
	if restartPolicy == "" {
		restartPolicy = spec.RestartPolicy
	}

	// It must not come back by itself, nor run beside its replacement.
	if err := w.Docker.UpdateRestartPolicy(ctx, from, "no"); err != nil {
		return stopped("it could not be kept from restarting: " + shortError(err))
	}
	if state, err := w.Docker.State(ctx, from); err == nil && state.Running {
		w.logf("Stopping %s", from)
		if err := w.Docker.Stop(ctx, from); err != nil {
			return stopped("it could not be stopped: " + shortError(err))
		}
	}
	w.removeQuietly(ctx, aside)
	if err := w.Docker.Rename(ctx, from, aside); err != nil {
		return stopped("it could not be set aside: " + shortError(err))
	}
	w.logf("Creating %s again from the same image and settings (a new container has no rollback lock); the locked one is kept as %s", name, aside)
	if err := w.Docker.RunWithEnv(ctx, spec.CreateArgs(name), spec.Env); err != nil {
		w.removeQuietly(ctx, name)
		w.putBack(ctx, aside, from)
		return stopped("the new container could not be created: " + shortError(err))
	}
	for _, network := range spec.ExtraNetworks {
		if err := w.Docker.ConnectNetwork(ctx, network, name); err != nil {
			w.removeQuietly(ctx, name)
			w.putBack(ctx, aside, from)
			return stopped(fmt.Sprintf("the new container could not join network %s: %s", network, shortError(err)))
		}
	}
	if err := w.Docker.UpdateRestartPolicy(ctx, name, restartPolicy); err != nil {
		w.logf("Warning: the new container could not be given the restart policy %s (%s)", restartPolicy, shortError(err))
	}
	w.logf("Starting %s", name)
	if err := w.Docker.Start(ctx, name); err != nil {
		w.Docker.UpdateRestartPolicy(ctx, name, "no")
		return UndoResult{PreparedStopped, fmt.Sprintf(
			"PayRam is stopped: the updater recreated its container %s from the same image and settings, but it did not start (%s). Check `docker logs %s`. The locked original is kept, stopped, as %s: do not start it, it exits at once.",
			recovery.ShellQuote(name), shortError(err), recovery.ShellQuote(name), recovery.ShellQuote(aside))}
	}
	w.preparedName = ""
	return UndoResult{PreparedRecreated, fmt.Sprintf(
		"The container %s had been prepared for the older version, which locks it so that it exits at once when started, so the updater recreated it from the same image and settings and started it. The locked original is kept, stopped, as %s (remove it with `docker rm %s` when you no longer need it). PayRam's data is untouched.",
		recovery.ShellQuote(name), recovery.ShellQuote(aside), recovery.ShellQuote(aside))}
}

// putBack gives a container set aside its name back after a recreate failed.
func (w *Switch) putBack(ctx context.Context, aside, name string) {
	if err := w.Docker.Rename(ctx, aside, name); err != nil {
		w.logf("Warning: %s could not be renamed back to %s: %s", aside, name, shortError(err))
	}
}

// prepareAnswer is what the command printed.
type prepareAnswer struct {
	text            string
	explicitlyNotOK bool
	changed         bool
	changedReported bool
}

// parsePrepareAnswer reads the command's JSON line ({"ok","changed","error"}),
// the last JSON object among its output; else the last line as plain text.
// The text is the explanation, with secret values hidden and cut short.
func parsePrepareAnswer(result dockerexec.ExecResult) prepareAnswer {
	line := lastLine(result.Stdout)
	if line == "" {
		line = lastLine(result.Stderr)
	}
	if line == "" {
		return prepareAnswer{text: "no answer"}
	}
	answer := prepareAnswer{text: line}
	var fields map[string]interface{}
	if err := json.Unmarshal([]byte(line), &fields); err == nil {
		for _, key := range []string{"error", "reason", "message", "detail"} {
			if text, ok := fields[key].(string); ok && strings.TrimSpace(text) != "" {
				answer.text = text
				break
			}
		}
		if ok, isBool := fields["ok"].(bool); isBool && !ok {
			answer.explicitlyNotOK = true
		}
		if changed, isBool := fields["changed"].(bool); isBool {
			answer.changed, answer.changedReported = changed, true
		}
	}
	answer.text = dockerexec.RedactLine(answer.text)
	if len(answer.text) > 500 {
		answer.text = answer.text[:500] + "..."
	}
	return answer
}

func lastLine(out []byte) string {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	return strings.TrimSpace(string(lines[len(lines)-1]))
}
