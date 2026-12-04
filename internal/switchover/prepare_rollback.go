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
// a rollback must not wait on it forever.
var prepareRollbackTimeout = 10 * time.Minute

// prepareRollbackExitRefused is the exit code with which `payram
// prepare-rollback` says it could not make the database fit the older
// version. 0 is success; the command prints one JSON line either way.
const prepareRollbackExitRefused = 2

// RollbackRefusedError is PayRam saying, through `payram prepare-rollback`,
// that the older version cannot safely run on this installation. Reason is
// PayRam's own explanation.
type RollbackRefusedError struct {
	Reason string
}

func (e *RollbackRefusedError) Error() string {
	return "PayRam refused to prepare for the older version: " + e.Reason
}

// PrepareRollback runs `/payram prepare-rollback` in the running container
// that is about to be replaced by an older release. From v3.13 PayRam seals
// its secrets in a new format and the bundled database wants a random
// password; the command (idempotent, one JSON line) re-seals every value in
// the legacy format and restores the database login the older version
// expects. Restoring the pre-update database backup cannot do this: it holds
// no database logins, and it would forget every payout made since.
//
// It returns nil when the command exits 0, a *RollbackRefusedError when it
// exits 2, and another error when it could not be run or failed some other
// way. In every error case the older version must not be started: it may not
// be able to open its secrets or log in to its database.
func (w *Switch) PrepareRollback(ctx context.Context, container string) error {
	if w.Exec == nil {
		return errors.New("the updater cannot run commands inside PayRam's container")
	}
	ctx, cancel := context.WithTimeout(ctx, prepareRollbackTimeout)
	defer cancel()
	w.logf("Preparing %s for the older version: payram prepare-rollback (re-seals secrets in the older format and puts the database login back)", container)
	result, err := w.Exec.Exec(ctx, container, "/payram", "prepare-rollback")
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("payram prepare-rollback did not finish within %s in %s", prepareRollbackTimeout, container)
		}
		return fmt.Errorf("payram prepare-rollback could not be run in %s: %s", container, shortError(err))
	}
	answer := describePrepareAnswer(result)
	switch result.ExitCode {
	case 0:
		w.logf("payram prepare-rollback finished: %s", answer)
		return nil
	case prepareRollbackExitRefused:
		return &RollbackRefusedError{Reason: answer}
	default:
		return fmt.Errorf("payram prepare-rollback failed in %s (exit %d): %s", container, result.ExitCode, answer)
	}
}

// describePrepareAnswer is the command's answer as text for a log or a
// message: the explanation in its JSON line ("reason", "message", "error" or
// "detail", whichever it carries), else the line itself, else stderr. Secret
// values are hidden and the text is cut short.
func describePrepareAnswer(result dockerexec.ExecResult) string {
	line := lastLine(result.Stdout)
	if line == "" {
		line = lastLine(result.Stderr)
	}
	if line == "" {
		return "no answer"
	}
	var fields map[string]interface{}
	if err := json.Unmarshal([]byte(line), &fields); err == nil {
		for _, key := range []string{"reason", "message", "error", "detail"} {
			if text, ok := fields[key].(string); ok && strings.TrimSpace(text) != "" {
				line = text
				break
			}
		}
	}
	line = dockerexec.RedactLine(line)
	if len(line) > 500 {
		line = line[:500] + "..."
	}
	return line
}

func lastLine(out []byte) string {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	return strings.TrimSpace(string(lines[len(lines)-1]))
}
