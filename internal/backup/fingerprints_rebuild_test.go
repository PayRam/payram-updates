package backup

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/dbexec"
	"github.com/payram/payram-updater/internal/jobs"
)

const rebuildLine = `{"ok":true,"command":"fingerprints rebuild","payoutsSealed":3,"spentLedger":"kept"}`

// rebuildTools answers the fingerprints command with core's JSON line, and
// supervisorctl with signing programs in the given states.
func rebuildTools(rebuildErr error, states map[string]string) func(step string, cmd dbexec.Command, stdin []byte, stdout io.Writer) (bool, []byte, error) {
	return func(step string, cmd dbexec.Command, _ []byte, stdout io.Writer) (bool, []byte, error) {
		switch step {
		case "payram fingerprints rebuild":
			if rebuildErr != nil {
				return true, []byte("rebuild: the database refused the update"), rebuildErr
			}
			io.WriteString(stdout, rebuildLine+"\n")
			return true, []byte("The spent ledger keeps 4 records."), nil
		case "supervisorctl status":
			for name, state := range states {
				io.WriteString(stdout, name+"  "+state+"   pid 1, uptime 0:01:00\n")
			}
			return true, nil, nil
		case "supervisorctl restart":
			return true, nil, nil
		}
		return false, nil, nil
	}
}

// The rebuild runs in the container through the updater's one docker-exec
// runner, then restarts the signing programs that are up or failed through
// supervisorctl: never a container restart, and never a program that was
// stopped on purpose.
func TestRebuildFingerprints_RunsTheCommandAndRestartsTheSigningPrograms(t *testing.T) {
	mgr, runner, _ := newRestoreManager(t, rebuildTools(nil, map[string]string{
		"account-processor":                      "RUNNING",
		"erc20-sweep-approval-processor":         "FATAL",
		"broadcast-scw-deposit-wallet-processor": "STOPPED",
		"payram-core":                            "RUNNING",
	}))

	result := mgr.RebuildFingerprints(context.Background(), restoreContainer)
	if !result.OK || result.Error != "" {
		t.Fatalf("result = %+v, want ok", result)
	}
	if !strings.HasPrefix(result.Output, rebuildLine) || !strings.Contains(result.Output, "4 records") {
		t.Errorf("output = %q: core's JSON line must come first, then what it said", result.Output)
	}

	rebuilds := runner.callsOf("payram fingerprints rebuild")
	if len(rebuilds) != 1 || strings.Join(rebuilds[0].Cmd.Args, " ") != "exec "+restoreContainer+" /payram fingerprints rebuild" {
		t.Fatalf("rebuild calls = %+v", rebuilds)
	}
	restarts := runner.callsOf("supervisorctl restart")
	if len(restarts) != 1 {
		t.Fatalf("supervisorctl restart calls = %d, want 1 (steps %v)", len(restarts), runner.steps())
	}
	args := strings.Join(restarts[0].Cmd.Args, " ")
	for _, want := range []string{"account-processor", "erc20-sweep-approval-processor"} {
		if !strings.Contains(args, want) {
			t.Errorf("%q is not restarted: %s", want, args)
		}
	}
	for _, not := range []string{"broadcast-scw-deposit-wallet-processor", "payram-core"} {
		if strings.Contains(args, not) {
			t.Errorf("%q must not be restarted: %s", not, args)
		}
	}
	if len(runner.callsOf("docker restart")) != 0 {
		t.Error("the container must never be restarted")
	}
	if indexOf(runner.steps(), "payram fingerprints rebuild") > indexOf(runner.steps(), "supervisorctl restart") {
		t.Errorf("programs restart only after the rebuild: %v", runner.steps())
	}
}

func TestRebuildFingerprints_ACommandThatFailsRestartsNothing(t *testing.T) {
	mgr, runner, _ := newRestoreManager(t, rebuildTools(&mockError{msg: "exit status 1"}, map[string]string{"account-processor": "RUNNING"}))

	result := mgr.RebuildFingerprints(context.Background(), restoreContainer)
	if result.OK {
		t.Fatalf("result = %+v, want a failure", result)
	}
	if !strings.Contains(result.Error, "database refused the update") {
		t.Errorf("error = %q, want what the command said", result.Error)
	}
	if len(runner.callsOf("supervisorctl restart")) != 0 {
		t.Errorf("nothing restarts after a failed rebuild: %v", runner.steps())
	}
}

func TestRebuildFingerprints_ProgramsThatWillNotRestartAreSaidNotHidden(t *testing.T) {
	mgr, _, _ := newRestoreManager(t, func(step string, cmd dbexec.Command, stdin []byte, stdout io.Writer) (bool, []byte, error) {
		if step == "supervisorctl restart" {
			return true, []byte("ERROR (spawn error)"), &mockError{msg: "exit status 2"}
		}
		return rebuildTools(nil, map[string]string{"account-processor": "FATAL"})(step, cmd, stdin, stdout)
	})

	result := mgr.RebuildFingerprints(context.Background(), restoreContainer)
	if result.OK {
		t.Fatalf("result = %+v: the rebuild is done but the programs are not up, so it is not ok", result)
	}
	if !strings.HasPrefix(result.Output, rebuildLine) {
		t.Errorf("the rebuild's own line is still returned: %q", result.Output)
	}
	for _, want := range []string{"were rebuilt", "account-processor", "supervisorctl restart account-processor"} {
		if !strings.Contains(result.Error, want) {
			t.Errorf("error %q lacks %q", result.Error, want)
		}
	}
}

func TestRebuildFingerprints_RefusesWhileAnUpdateOrRestoreHoldsTheContainer(t *testing.T) {
	mgr, runner, _ := newRestoreManager(t, rebuildTools(nil, nil))
	release, err := jobs.AcquireContainerLock(mgr.Config.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	result := mgr.RebuildFingerprints(context.Background(), restoreContainer)
	if result.OK || !strings.Contains(result.Error, "update or restore is running") {
		t.Fatalf("result = %+v, want a refusal that names the running update", result)
	}
	if len(runner.steps()) != 0 {
		t.Errorf("nothing may run while the lock is held: %v", runner.steps())
	}
}

func TestRebuildFingerprints_NeedsAContainer(t *testing.T) {
	mgr, runner, _ := newRestoreManager(t, rebuildTools(nil, nil))
	result := mgr.RebuildFingerprints(context.Background(), "")
	if result.OK || result.Error == "" || len(runner.steps()) != 0 {
		t.Fatalf("result = %+v, steps %v", result, runner.steps())
	}
}

// Core prints one JSON line with ok. A command that exits 0 but says ok:false
// is a failure; so is one that cannot be read as ok when it printed a line.
func TestRebuildFingerprints_TheLinesOkDecidesNotOnlyTheExitCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stdout string
		wantOK bool
	}{
		{"ok true", rebuildLine, true},
		{"ok false", `{"ok":false,"command":"fingerprints rebuild","error":"spent ledger is shorter than recorded"}`, false},
		{"a line without ok is no proof", `{"command":"fingerprints rebuild"}`, true}, // older core: the exit code decides
		{"no line at all", "", true},
		// Core's log lines may share stdout with the one JSON line: the last
		// non-empty line is the answer.
		{"a log line before ok true", "seal-secrets: nothing to seal\n" + rebuildLine, true},
		{"a log line before ok false", "seal-secrets: sealed 2 secrets\n" + `{"ok":false,"error":"spent ledger is shorter than recorded"}`, false},
		{"blank lines after the line", `{"ok":false,"error":"spent ledger is shorter than recorded"}` + "\n\n  \n", false},
		{"a JSON log line before an ok false line", `{"command":"seal-secrets","sealed":2}` + "\n" + `{"ok":false,"error":"spent ledger is shorter than recorded"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _, _ := newRestoreManager(t, func(step string, cmd dbexec.Command, _ []byte, stdout io.Writer) (bool, []byte, error) {
				if step == "payram fingerprints rebuild" {
					io.WriteString(stdout, tc.stdout+"\n")
					return true, nil, nil
				}
				return false, nil, nil
			})
			result := mgr.execFingerprintsRebuild(context.Background(), restoreContainer)
			if result.OK != tc.wantOK {
				t.Fatalf("result = %+v, want ok=%v", result, tc.wantOK)
			}
			if !tc.wantOK && !strings.Contains(result.Error, "spent ledger is shorter than recorded") {
				t.Errorf("the error must carry what core said: %q", result.Error)
			}
		})
	}
}
