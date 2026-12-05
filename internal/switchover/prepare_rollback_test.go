package switchover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/dockerexec"
)

type fakeExec struct {
	calls  [][]string
	result dockerexec.ExecResult
	err    error
}

func (f *fakeExec) Exec(_ context.Context, container string, argv ...string) (dockerexec.ExecResult, error) {
	f.calls = append(f.calls, append([]string{container}, argv...))
	return f.result, f.err
}

func answer(s string) []byte { return []byte(s + "\n") }

func TestPrepareRollback_ExitCodes(t *testing.T) {
	cases := []struct {
		name    string
		result  dockerexec.ExecResult
		err     error
		failed  bool // an error is returned
		changed bool // the error says the container may have been changed
		message string
	}{
		{name: "ok", result: dockerexec.ExecResult{Stdout: answer(`{"ok":true,"changed":true}`)}},
		{name: "refused, nothing changed", result: dockerexec.ExecResult{ExitCode: 2, Stdout: answer(`{"ok":false,"changed":false,"error":"a secret could not be re-sealed"}`)}, failed: true, message: "a secret could not be re-sealed"},
		{name: "refused, noise before the line", result: dockerexec.ExecResult{ExitCode: 2, Stdout: []byte("noise\n{\"ok\":false,\"changed\":false,\"error\":\"database busy\"}\n")}, failed: true, message: "database busy"},
		{name: "refused, plain text", result: dockerexec.ExecResult{ExitCode: 2, Stderr: []byte("cannot open database")}, failed: true, message: "cannot open database"},
		{name: "refused but says it changed", result: dockerexec.ExecResult{ExitCode: 2, Stdout: answer(`{"ok":false,"changed":true,"error":"half done"}`)}, failed: true, changed: true, message: "half done"},
		{name: "failed after a partial change", result: dockerexec.ExecResult{ExitCode: 3, Stdout: answer(`{"ok":false,"changed":true,"error":"login not restored"}`)}, failed: true, changed: true, message: "login not restored"},
		{name: "exit 3 without an answer", result: dockerexec.ExecResult{ExitCode: 3}, failed: true, changed: true, message: "exit 3"},
		{name: "exit 0 but the answer says not ok", result: dockerexec.ExecResult{Stdout: answer(`{"ok":false,"changed":true,"error":"x"}`)}, failed: true, changed: true, message: "x"},
		{name: "other exit code", result: dockerexec.ExecResult{ExitCode: 1, Stdout: answer(`{"error":"crashed"}`)}, failed: true, changed: true, message: "exit 1"},
		{name: "command missing", result: dockerexec.ExecResult{ExitCode: 127, Stderr: []byte("unknown command")}, failed: true, changed: true, message: "exit 127"},
		{name: "killed by the in-container timeout", result: dockerexec.ExecResult{ExitCode: 124}, failed: true, changed: true, message: "did not finish"},
		{name: "docker unavailable", err: errors.New("no docker"), failed: true, changed: true, message: "no docker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakeExec{result: tc.result, err: tc.err}
			w := &Switch{Record: &memoryRecorder{}, Exec: exec}
			err := w.PrepareRollback(context.Background(), "payram")
			if len(exec.calls) != 1 || strings.Join(exec.calls[0], " ") != "payram timeout 600 /payram prepare-rollback" {
				t.Fatalf("calls = %v: the command runs under timeout, inside the container, so a hang is killed there", exec.calls)
			}
			var prepErr *PrepareRollbackError
			if !tc.failed {
				if err != nil {
					t.Fatalf("want success, got %v", err)
				}
				return
			}
			if !errors.As(err, &prepErr) {
				t.Fatalf("want a *PrepareRollbackError, got %v", err)
			}
			if prepErr.Changed != tc.changed {
				t.Errorf("Changed = %v, want %v (%v)", prepErr.Changed, tc.changed, err)
			}
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("error %q misses %q", err, tc.message)
			}
		})
	}
}

func TestPrepareRollback_WithoutAnExecutorRefusesToGoOn(t *testing.T) {
	w := &Switch{Record: &memoryRecorder{}}
	var prepErr *PrepareRollbackError
	if err := w.PrepareRollback(context.Background(), "payram"); !errors.As(err, &prepErr) || prepErr.Changed {
		t.Fatalf("a switch that cannot run the command must not let the rollback proceed, and ran nothing: %v", err)
	}
}

func TestPrepareRollback_AnswerNeverShowsASecret(t *testing.T) {
	exec := &fakeExec{result: dockerexec.ExecResult{ExitCode: 2, Stdout: answer(`{"ok":false,"changed":false,"error":"cannot read AES_KEY=topsecretvalue"}`)}}
	w := &Switch{Record: &memoryRecorder{}, Exec: exec}
	err := w.PrepareRollback(context.Background(), "payram")
	if err == nil || strings.Contains(err.Error(), "topsecretvalue") {
		t.Fatalf("a secret reached the error: %v", err)
	}
}

type blockingExec struct{ argv []string }

func (b *blockingExec) Exec(ctx context.Context, container string, argv ...string) (dockerexec.ExecResult, error) {
	b.argv = argv
	<-ctx.Done()
	return dockerexec.ExecResult{}, ctx.Err()
}

func TestPrepareRollback_StuckCommandIsAChangedFailureNotAHang(t *testing.T) {
	oldTimeout, oldGrace := prepareRollbackTimeout, prepareRollbackGrace
	prepareRollbackTimeout, prepareRollbackGrace = 1500*time.Millisecond, 20*time.Millisecond
	defer func() { prepareRollbackTimeout, prepareRollbackGrace = oldTimeout, oldGrace }()

	exec := &blockingExec{}
	w := &Switch{Record: &memoryRecorder{}, Exec: exec}
	started := time.Now()
	err := w.PrepareRollback(context.Background(), "payram")
	var prepErr *PrepareRollbackError
	if !errors.As(err, &prepErr) || !prepErr.Changed || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(started) > 5*time.Second {
		t.Errorf("waited %s", time.Since(started))
	}
	if strings.Join(exec.argv, " ") != "timeout 2 /payram prepare-rollback" {
		t.Errorf("the in-container timeout is the same limit, in whole seconds: %v", exec.argv)
	}
}

// The container the command ran in may be left on a state the newer version
// cannot use. Whenever the older version does not end up running, that
// container is restarted so its startup applies its own settings again.
func TestRestore_RestartsAContainerPrepareRollbackMayHaveChanged(t *testing.T) {
	for _, tc := range []struct {
		name        string
		result      dockerexec.ExecResult
		wantRestart bool
	}{
		{"succeeded, then the switch failed", dockerexec.ExecResult{Stdout: answer(`{"ok":true,"changed":true}`)}, true},
		{"failed after a partial change", dockerexec.ExecResult{ExitCode: 3, Stdout: answer(`{"ok":false,"changed":true}`)}, true},
		{"timed out", dockerexec.ExecResult{ExitCode: 124}, true},
		{"refused, nothing changed", dockerexec.ExecResult{ExitCode: 2, Stdout: answer(`{"ok":false,"changed":false,"error":"no"}`)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeDocker()
			w, _, _ := newSwitch(d)
			w.Exec = &fakeExec{result: tc.result}
			ctx := context.Background()
			job := newJob()
			_ = w.PrepareRollback(ctx, "payram")
			// The switch did not get as far as stopping the container.
			if err := w.Restore(ctx, job); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			restarted := false
			for _, call := range d.calls {
				restarted = restarted || call == "restart payram"
			}
			if restarted != tc.wantRestart {
				t.Errorf("restarted = %v, want %v: %s", restarted, tc.wantRestart, d.describe())
			}
			if c := d.containers["payram"]; c == nil || !c.running {
				t.Errorf("payram must be running: %s", d.describe())
			}
		})
	}
}
