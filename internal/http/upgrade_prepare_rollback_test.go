package http

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/switchover"
)

// prepareExec answers `docker exec <container> /payram prepare-rollback`.
type prepareExec struct {
	mu     sync.Mutex
	calls  [][]string
	result dockerexec.ExecResult
	err    error
}

func (p *prepareExec) Exec(_ context.Context, container string, argv ...string) (dockerexec.ExecResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, append([]string{container}, argv...))
	return p.result, p.err
}

// A failed update from v3.12 to v3.13 whose database the new version migrated
// without moving money: the backup is restored and PayRam is switched back,
// but only after payram prepare-rollback made the older version able to run.
func failedV313Update(t *testing.T, newStatus string, exec *prepareExec) (*Server, *switchDocker, *jobs.Job, *switchBackDatabase) {
	t.Helper()
	db := &switchBackDatabase{now: stateMigrated("w1")}
	srv, docker, job := failedUpdateServer(t, db, newStatus)
	docker.containers["payram"].image = "payramapp/payram:3.13.0"
	docker.containers["payram-previous"].image = "payramapp/payram:3.12.0"
	job.PreviousImage = "payramapp/payram:3.12.0"
	job.FromVersion = "3.12.0"
	job.ResolvedTarget = "3.13.0"
	if err := srv.jobStore.Save(job); err != nil {
		t.Fatal(err)
	}
	wire := srv.switchWiring
	srv.switchWiring = func(sw *switchover.Switch) {
		wire(sw)
		sw.Exec = exec
	}
	return srv, docker, job, db
}

func TestPutPayramBack_PreparesTheRollbackBeforeSwitchingBackBelowV313(t *testing.T) {
	exec := &prepareExec{result: dockerexec.ExecResult{Stdout: []byte(`{"status":"ok","resealed":12}` + "\n")}}
	srv, docker, job, db := failedV313Update(t, "running", exec)
	runFailedSwitchBack(srv, job)

	saved, _ := srv.jobStore.LoadLatest()
	if saved.FailureCode != jobs.FailureUpgradeRolledBackRestored {
		t.Fatalf("job %s: %s", saved.FailureCode, saved.Message)
	}
	if len(exec.calls) != 1 || strings.Join(exec.calls[0], " ") != "payram /payram prepare-rollback" {
		t.Fatalf("prepare-rollback must run once in the new version's container: %v", exec.calls)
	}
	if db.restores != 1 {
		t.Errorf("the backup restore still happens: %d", db.restores)
	}
	if c := docker.get("payram"); c.status != "running" || c.image != "payramapp/payram:3.12.0" {
		t.Errorf("payram = %+v, want 3.12.0 running", c)
	}
}

func TestPutPayramBack_RefusedPrepareLeavesPayramOnTheNewVersion(t *testing.T) {
	cases := []struct {
		name   string
		result dockerexec.ExecResult
		err    error
		want   string
	}{
		{"refused with exit 2", dockerexec.ExecResult{ExitCode: 2, Stdout: []byte(`{"status":"refused","reason":"3 values could not be re-sealed"}` + "\n")}, nil, "3 values could not be re-sealed"},
		{"fails some other way", dockerexec.ExecResult{ExitCode: 126, Stderr: []byte("exec: \"/payram\": permission denied")}, nil, "exit 126"},
		{"cannot be run at all", dockerexec.ExecResult{}, errors.New("docker exec failed: boom"), "boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, docker, job, _ := failedV313Update(t, "running", &prepareExec{result: tc.result, err: tc.err})
			runFailedSwitchBack(srv, job)

			saved, _ := srv.jobStore.LoadLatest()
			if saved.FailureCode != jobs.FailureRollbackPrepareRefused || saved.CauseCode != "HEALTHCHECK_FAILED" {
				t.Fatalf("job %s/%s: %s", saved.FailureCode, saved.CauseCode, saved.Message)
			}
			for _, want := range []string{tc.want, "did not switch back", "left on 3.13.0", "can send a payout twice"} {
				if !strings.Contains(saved.Message, want) {
					t.Errorf("message misses %q:\n%s", want, saved.Message)
				}
			}
			if c := docker.get("payram"); c.status != "running" || c.image != "payramapp/payram:3.13.0" {
				t.Errorf("payram = %+v, want 3.13.0 left running", c)
			}
			if prev := docker.get("payram-previous"); prev.status == "running" {
				t.Errorf("the older version must not have been started: %+v", prev)
			}
		})
	}
}

func TestPutPayramBack_NoPrepareWhenBothVersionsAreOnTheSameSideOfV313(t *testing.T) {
	// 3.1.3 -> 3.10.0 (the shared fixture): nothing to prepare.
	db := &switchBackDatabase{now: stateAtBackup()}
	srv, _, job := failedUpdateServer(t, db, "running")
	exec := &prepareExec{result: dockerexec.ExecResult{ExitCode: 2}}
	wire := srv.switchWiring
	srv.switchWiring = func(sw *switchover.Switch) { wire(sw); sw.Exec = exec }
	runFailedSwitchBack(srv, job)

	if len(exec.calls) != 0 {
		t.Errorf("prepare-rollback ran for a rollback that does not cross v3.13: %v", exec.calls)
	}
	if saved, _ := srv.jobStore.LoadLatest(); saved.FailureCode != jobs.FailureUpgradeRolledBack {
		t.Errorf("job %s: %s", saved.FailureCode, saved.Message)
	}
}

func TestPutPayramBack_NewVersionThatNeverRanIsSwitchedBackWithoutPrepare(t *testing.T) {
	// A container that was created but never started changed nothing: there
	// is nothing to prepare and nothing to run the command in.
	exec := &prepareExec{result: dockerexec.ExecResult{ExitCode: 2}}
	srv, docker, job, _ := failedV313Update(t, "created", exec)
	runFailedSwitchBack(srv, job)

	if len(exec.calls) != 0 {
		t.Errorf("prepare-rollback ran in a container that never started: %v", exec.calls)
	}
	if c := docker.get("payram"); c.status != "running" || c.image != "payramapp/payram:3.12.0" {
		t.Errorf("payram = %+v, want 3.12.0 running", c)
	}
}
