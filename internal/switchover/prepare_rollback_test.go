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

func TestPrepareRollback_ExitCodes(t *testing.T) {
	cases := []struct {
		name    string
		result  dockerexec.ExecResult
		err     error
		refused bool
		failed  bool
		message string
	}{
		{name: "ok", result: dockerexec.ExecResult{Stdout: []byte("{\"status\":\"ok\"}\n")}},
		{name: "refused", result: dockerexec.ExecResult{ExitCode: 2, Stdout: []byte("{\"status\":\"refused\",\"reason\":\"a secret could not be re-sealed\"}\n")}, refused: true, message: "a secret could not be re-sealed"},
		{name: "refused, message field", result: dockerexec.ExecResult{ExitCode: 2, Stdout: []byte("noise\n{\"message\":\"database busy\"}\n")}, refused: true, message: "database busy"},
		{name: "refused, plain text", result: dockerexec.ExecResult{ExitCode: 2, Stderr: []byte("cannot open database")}, refused: true, message: "cannot open database"},
		{name: "other exit code", result: dockerexec.ExecResult{ExitCode: 1, Stdout: []byte("{\"error\":\"crashed\"}")}, failed: true, message: "exit 1"},
		{name: "command missing", result: dockerexec.ExecResult{ExitCode: 127, Stderr: []byte("unknown command")}, failed: true, message: "exit 127"},
		{name: "docker unavailable", err: errors.New("no docker"), failed: true, message: "no docker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakeExec{result: tc.result, err: tc.err}
			w := &Switch{Record: &memoryRecorder{}, Exec: exec}
			err := w.PrepareRollback(context.Background(), "payram")
			if len(exec.calls) != 1 || strings.Join(exec.calls[0], " ") != "payram /payram prepare-rollback" {
				t.Fatalf("calls = %v", exec.calls)
			}
			var refused *RollbackRefusedError
			switch {
			case tc.refused:
				if !errors.As(err, &refused) || !strings.Contains(refused.Reason, tc.message) {
					t.Fatalf("want a refusal mentioning %q, got %v", tc.message, err)
				}
			case tc.failed:
				if err == nil || errors.As(err, &refused) || !strings.Contains(err.Error(), tc.message) {
					t.Fatalf("want a failure mentioning %q, got %v", tc.message, err)
				}
			default:
				if err != nil {
					t.Fatalf("want success, got %v", err)
				}
			}
		})
	}
}

func TestPrepareRollback_WithoutAnExecutorRefusesToGoOn(t *testing.T) {
	w := &Switch{Record: &memoryRecorder{}}
	if err := w.PrepareRollback(context.Background(), "payram"); err == nil {
		t.Fatal("a switch that cannot run the command must not let the rollback proceed")
	}
}

func TestPrepareRollback_AnswerNeverShowsASecret(t *testing.T) {
	exec := &fakeExec{result: dockerexec.ExecResult{ExitCode: 2, Stdout: []byte("{\"reason\":\"cannot read AES_KEY=topsecretvalue\"}\n")}}
	rec := &memoryRecorder{}
	w := &Switch{Record: rec, Exec: exec}
	err := w.PrepareRollback(context.Background(), "payram")
	if err == nil || strings.Contains(err.Error(), "topsecretvalue") {
		t.Fatalf("a secret reached the error: %v", err)
	}
}

type blockingExec struct{}

func (blockingExec) Exec(ctx context.Context, container string, argv ...string) (dockerexec.ExecResult, error) {
	<-ctx.Done()
	return dockerexec.ExecResult{}, ctx.Err()
}

func TestPrepareRollback_StuckCommandIsAFailureNotAHang(t *testing.T) {
	old := prepareRollbackTimeout
	prepareRollbackTimeout = 30 * time.Millisecond
	defer func() { prepareRollbackTimeout = old }()

	w := &Switch{Record: &memoryRecorder{}, Exec: blockingExec{}}
	err := w.PrepareRollback(context.Background(), "payram")
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("err = %v", err)
	}
}
