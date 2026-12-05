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
// that is about to be replaced by an older release. From v3.13 PayRam seals
// its secrets in a new format and the bundled database wants a random
// password; the command (idempotent, one JSON line) re-seals every value in
// the legacy format and restores the database login the older version
// expects. Restoring the pre-update database backup cannot do this: it holds
// no database logins, and it would forget every payout made since.
//
// It returns nil when the command succeeds and a *PrepareRollbackError in
// every other case. After a nil return, and after an error whose Changed is
// true, the container is remembered as prepared: if the older version then
// does not end up running, Restore restarts it.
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
		w.prepared = true
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback did not finish within %s in %s", prepareRollbackTimeout, container), Changed: true}
		}
		return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback could not be run in %s: %s", container, shortError(err)), Changed: true}
	}
	answer := parsePrepareAnswer(result)
	switch {
	case result.ExitCode == 0 && !answer.explicitlyNotOK:
		w.prepared = true
		w.logf("payram prepare-rollback finished: %s", answer.text)
		return nil
	case result.ExitCode == 0:
		w.prepared = true
		return &PrepareRollbackError{Reason: answer.text, Changed: true}
	case result.ExitCode == prepareRollbackExitRefused:
		// PayRam says nothing was changed; if its answer says otherwise, the
		// more careful of the two is believed.
		changed := answer.changedReported && answer.changed
		w.prepared = w.prepared || changed
		return &PrepareRollbackError{Reason: answer.text, Changed: changed}
	case result.ExitCode == prepareRollbackExitTimeout:
		w.prepared = true
		return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback did not finish within %s in %s and was stopped", prepareRollbackTimeout, container), Changed: true}
	default:
		w.prepared = true
		return &PrepareRollbackError{Reason: fmt.Sprintf("payram prepare-rollback failed in %s (exit %d): %s", container, result.ExitCode, answer.text), Changed: true}
	}
}

// StartForPrepare starts a stopped container that has run before, so that
// `payram prepare-rollback` can run in it. v3.13's startup rewrites the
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

// RestartPrepared restarts the container prepare-rollback ran in, when it may
// have been changed, so its startup applies its own version's settings again.
// It is for a rollback that ends with the newer version still the one that
// runs; Restore does the same by itself when it finds it running.
func (w *Switch) RestartPrepared(ctx context.Context, container string) error {
	if !w.prepared {
		return nil
	}
	w.logf("Restarting %s so it puts its own database login and secrets back", container)
	if err := w.Docker.Restart(ctx, container); err != nil {
		return fmt.Errorf("could not restart %s: %w", container, err)
	}
	w.prepared = false
	return nil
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
