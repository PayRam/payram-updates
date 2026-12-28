package backup

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/dbexec"
)

// The check that PayRam's programs came back runs in every restore test:
// keep it short there.
func init() {
	programsWait = ProgramsWait{RunningWithin: 300 * time.Millisecond, PollEvery: 10 * time.Millisecond}
}

// statusAfterStart answers supervisorctl status with before until a start,
// then with after (QA 2026-12-13: after a db-only restore 7-8 programs were
// FATAL because they started before Redis, while /health said ok).
func statusAfterStart(before, after string) func(string, dbexec.Command, []byte, io.Writer) (bool, []byte, error) {
	started := false
	return func(step string, cmd dbexec.Command, stdin []byte, stdout io.Writer) (bool, []byte, error) {
		switch step {
		case "supervisorctl start":
			started = true
			return true, nil, nil
		case "supervisorctl status":
			if started {
				io.WriteString(stdout, after)
			} else {
				io.WriteString(stdout, before)
			}
			return true, nil, nil
		}
		return false, nil, nil
	}
}

const runningWithRedis = "payram-core      RUNNING   pid 10, uptime 1:00:00\n" +
	"payram-eth-listener  RUNNING   pid 11, uptime 1:00:00\n" +
	"redis-server     RUNNING   pid 8, uptime 1:00:00\n" +
	"postgres         RUNNING   pid 9, uptime 1:00:00\n"

func TestStartProgramsAgain_RedisFirstThenTheRest(t *testing.T) {
	mgr, runner, _ := newRestoreManager(t, statusAfterStart(runningWithRedis, runningWithRedis))
	startAgain, err := mgr.stopAppPrograms(context.Background(), restoreContainer, false)
	if err != nil {
		t.Fatal(err)
	}
	if left, err := startAgain(nil); err != nil || len(left) != 0 {
		t.Fatalf("startAgain = %v, %v", left, err)
	}
	starts := runner.callsOf("supervisorctl start")
	if len(starts) != 2 {
		t.Fatalf("want two starts (Redis, then the rest), got %d", len(starts))
	}
	first, second := strings.Join(starts[0].Cmd.Args, " "), strings.Join(starts[1].Cmd.Args, " ")
	if !strings.HasSuffix(first, "start redis-server") || !strings.HasSuffix(second, "start payram-core payram-eth-listener") {
		t.Fatalf("starts: %q then %q", first, second)
	}
}

func TestStartProgramsAgain_ProgramsThatDoNotComeBackAreNamed(t *testing.T) {
	after := "payram-core      RUNNING   pid 10, uptime 0:00:40\n" +
		"payram-eth-listener  FATAL     Exited too quickly (process log may have details)\n" +
		"redis-server     RUNNING   pid 8, uptime 0:00:41\n" +
		"postgres         RUNNING   pid 9, uptime 1:00:00\n"
	mgr, _, _ := newRestoreManager(t, statusAfterStart(runningWithRedis, after))
	startAgain, err := mgr.stopAppPrograms(context.Background(), restoreContainer, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = startAgain(nil)
	var notRunning *ProgramsNotRunningError
	if !errors.As(err, &notRunning) {
		t.Fatalf("got %v, want ProgramsNotRunningError", err)
	}
	if notRunning.States["payram-eth-listener"] != "FATAL" || len(notRunning.States) != 1 {
		t.Fatalf("states = %v", notRunning.States)
	}
	if notRunning.Command() != "docker exec "+restoreContainer+" supervisorctl start payram-eth-listener" ||
		!strings.Contains(err.Error(), "payram-eth-listener (FATAL) is not running, even if /health says ok") {
		t.Fatalf("message %q, command %q", err, notRunning.Command())
	}
}

// What keeps merchants and customers out makes PayRam down; a listener that keeps
// stopping does not (QA s6-32: nginx and payram-web were left out).
func TestProgramsNotRunningError_PayramDown(t *testing.T) {
	for name, down := range map[string]bool{
		"payram-core": true, "redis-server": true, "nginx": true, "payram-web": true,
		"eth-listener": false, "webhook-processor": false, "account-processor": false,
	} {
		if got := (&ProgramsNotRunningError{States: map[string]string{name: "FATAL"}}).PayramDown(); got != down {
			t.Errorf("%s FATAL: down %v, want %v", name, got, down)
		}
	}
	if !(&ProgramsNotRunningError{States: map[string]string{"eth-listener": "UNKNOWN"}}).PayramDown() {
		t.Error("a state nobody can read is not told as fine")
	}
}

// The restore itself reports it: restored, but not a success.
func TestRestoreBackup_ReportsProgramsThatDidNotComeBack(t *testing.T) {
	after := strings.Replace(runningWithRedis, "payram-core      RUNNING   pid 10, uptime 1:00:00", "payram-core      BACKOFF   Exited too quickly", 1)
	mgr, _, backupPath := newRestoreManager(t, statusAfterStart(runningWithRedis, after))
	result, err := mgr.RestoreBackup(context.Background(), backupPath, RestoreOptions{Confirmed: true})
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	if !result.DBRestored || result.ProgramsNotRunning == nil || result.ProgramsNotRunning.States["payram-core"] != "BACKOFF" {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Warnings) == 0 || !strings.Contains(result.Warnings[len(result.Warnings)-1], "supervisorctl start payram-core") {
		t.Fatalf("warnings = %v", result.Warnings)
	}
}
