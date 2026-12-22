package http

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/payram/payram-updater/internal/container"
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
	// docker holds the containers prepare-rollback locks and cancel-rollback
	// unlocks (nil: the marker is not modelled).
	docker *switchDocker
	// cancel is what `payram cancel-rollback` answers; exit 0 removes the marker.
	cancel dockerexec.ExecResult
	// notReady makes pg_isready fail (the database is not up).
	notReady bool
}

func (p *prepareExec) Exec(_ context.Context, container string, argv ...string) (dockerexec.ExecResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, append([]string{container}, argv...))
	if len(argv) > 0 && argv[0] == "pg_isready" {
		if p.notReady {
			return dockerexec.ExecResult{ExitCode: 2}, nil
		}
		return dockerexec.ExecResult{}, nil
	}
	command := strings.Join(argv, " ")
	if strings.HasSuffix(command, "cancel-rollback") {
		if p.docker != nil {
			p.docker.mu.Lock()
			defer p.docker.mu.Unlock()
			if c, ok := p.docker.containers[container]; !ok || c.status != "running" {
				return dockerexec.ExecResult{ExitCode: 1, Stderr: []byte("container " + container + " is not running")}, nil
			} else if p.cancel.ExitCode == 0 {
				c.locked = false
			}
		}
		return p.cancel, nil
	}
	if strings.HasSuffix(command, "prepare-rollback") && p.docker != nil {
		p.docker.mu.Lock()
		if c, ok := p.docker.containers[container]; ok && (p.err != nil || p.result.ExitCode != 2) {
			c.locked = true
		}
		p.docker.mu.Unlock()
	}
	return p.result, p.err
}

// prepareCalls are the calls that ran the command itself.
func (p *prepareExec) prepareCalls() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out [][]string
	for _, c := range p.calls {
		if strings.HasSuffix(strings.Join(c, " "), "prepare-rollback") {
			out = append(out, c)
		}
	}
	return out
}

// A failed update from v3.12 to v3.14 whose database the new version migrated
// without moving money: the backup is restored and PayRam is switched back,
// but only after payram prepare-rollback made the older version able to run.
func failedV314Update(t *testing.T, newStatus string, exec *prepareExec) (*Server, *switchDocker, *jobs.Job, *switchBackDatabase) {
	t.Helper()
	return failedV314UpdateOn(t, &switchBackDatabase{now: stateAtBackup()}, newStatus, exec)
}

func failedV314UpdateOn(t *testing.T, db *switchBackDatabase, newStatus string, exec *prepareExec) (*Server, *switchDocker, *jobs.Job, *switchBackDatabase) {
	t.Helper()
	srv, docker, job := failedUpdateServer(t, db, newStatus)
	docker.containers["payram"].image = "payramapp/payram:3.14.0"
	docker.containers["payram-previous"].image = "payramapp/payram:3.12.0"
	job.PreviousImage = "payramapp/payram:3.12.0"
	job.FromVersion = "3.12.0"
	job.ResolvedTarget = "3.14.0"
	if err := srv.jobStore.Save(job); err != nil {
		t.Fatal(err)
	}
	exec.docker = docker
	wire := srv.switchWiring
	srv.switchWiring = func(sw *switchover.Switch) {
		wire(sw)
		sw.Exec = exec
		sw.RecreateSpec = func(_ context.Context, name string) (*container.ContainerSpec, error) {
			return &container.ContainerSpec{Options: []string{"-p", "443:443/tcp", docker.get(name).image}, RestartPolicy: "unless-stopped", Image: docker.get(name).image}, nil
		}
	}
	return srv, docker, job, db
}

func TestPutPayramBack_PreparesTheRollbackBeforeSwitchingBackBelowV314(t *testing.T) {
	exec := &prepareExec{result: dockerexec.ExecResult{Stdout: []byte(`{"ok":true,"changed":true}` + "\n")}}
	srv, docker, job, db := failedV314Update(t, "running", exec)
	runFailedSwitchBack(srv, job)

	saved, _ := srv.jobStore.LoadLatest()
	if saved.FailureCode != jobs.FailureUpgradeRolledBack {
		t.Fatalf("job %s: %s", saved.FailureCode, saved.Message)
	}
	if calls := exec.prepareCalls(); len(calls) != 1 || strings.Join(calls[0], " ") != "payram timeout 600 /payram prepare-rollback" {
		t.Fatalf("prepare-rollback must run once in the new version's container: %v", exec.calls)
	}
	if db.restores != 0 || len(db.fittedFor) != 0 {
		t.Errorf("nothing was restored: restores %d, fitted %v", db.restores, db.fittedFor)
	}
	if c := docker.get("payram"); c.status != "running" || c.image != "payramapp/payram:3.12.0" {
		t.Errorf("payram = %+v, want 3.12.0 running", c)
	}
}

func TestPutPayramBack_FailedPrepareLeavesPayramOnTheNewVersion(t *testing.T) {
	cases := []struct {
		name        string
		result      dockerexec.ExecResult
		err         error
		want        string
		wantChanged bool // the newer container is restarted and the message says it may have been changed
	}{
		{"refused with exit 2, nothing changed", dockerexec.ExecResult{ExitCode: 2, Stdout: []byte(`{"ok":false,"changed":false,"error":"3 values could not be re-sealed"}` + "\n")}, nil, "3 values could not be re-sealed", false},
		{"failed after a partial change (exit 3)", dockerexec.ExecResult{ExitCode: 3, Stdout: []byte(`{"ok":false,"changed":true,"error":"login not restored"}` + "\n")}, nil, "login not restored", true},
		{"timed out in the container", dockerexec.ExecResult{ExitCode: 124}, nil, "did not finish", true},
		{"fails some other way", dockerexec.ExecResult{ExitCode: 126, Stderr: []byte("exec: \"/payram\": permission denied")}, nil, "exit 126", true},
		{"cannot be run at all", dockerexec.ExecResult{}, errors.New("docker exec failed: boom"), "boom", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, docker, job, _ := failedV314Update(t, "running", &prepareExec{result: tc.result, err: tc.err})
			runFailedSwitchBack(srv, job)

			saved, _ := srv.jobStore.LoadLatest()
			if saved.FailureCode != jobs.FailureRollbackPrepareRefused || saved.CauseCode != "HEALTHCHECK_FAILED" {
				t.Fatalf("job %s/%s: %s", saved.FailureCode, saved.CauseCode, saved.Message)
			}
			for _, want := range []string{tc.want, "did not switch back", "left on 3.14.0", "can send a payout twice"} {
				if !strings.Contains(saved.Message, want) {
					t.Errorf("message misses %q:\n%s", want, saved.Message)
				}
			}
			// "Nothing was changed" is true only when PayRam said it changed nothing.
			saysUnchanged := strings.Contains(saved.Message, "Nothing was changed")
			if saysUnchanged == tc.wantChanged {
				t.Errorf("message about the container's state is wrong (changed=%v):\n%s", tc.wantChanged, saved.Message)
			}
			if restarted := docker.did("restart payram"); restarted != tc.wantChanged {
				t.Errorf("restarted = %v, want %v: the newer container must restart after a prepare that may have changed it, and only then (%v)", restarted, tc.wantChanged, docker.calls)
			}
			if tc.wantChanged {
				for _, want := range []string{"cancel-rollback", "restarted it, and it is running"} {
					if !strings.Contains(saved.Message, want) {
						t.Errorf("message must say what was done (%q):\n%s", want, saved.Message)
					}
				}
			}
			if c := docker.get("payram"); c.status != "running" || c.image != "payramapp/payram:3.14.0" || c.locked {
				t.Errorf("payram = %+v, want 3.14.0 left running and not locked", c)
			}
			if prev := docker.get("payram-previous"); prev.status == "running" {
				t.Errorf("the older version must not have been started: %+v", prev)
			}
		})
	}
}

// The marker cannot be removed, or the restart after it fails: the container
// is replaced by a new one made from the same image and settings.
func TestPutPayramBack_ALockedContainerThatCannotBeUnlockedIsRecreated(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*switchDocker, *prepareExec)
	}{
		{"the restart fails", func(d *switchDocker, _ *prepareExec) { d.failRestart = true }},
		{"cancel-rollback fails", func(_ *switchDocker, e *prepareExec) {
			e.cancel = dockerexec.ExecResult{ExitCode: 1, Stderr: []byte("cannot remove the marker")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &prepareExec{result: dockerexec.ExecResult{ExitCode: 3, Stdout: []byte(`{"ok":false,"changed":true,"error":"half done"}` + "\n")}}
			srv, docker, job, _ := failedV314Update(t, "running", exec)
			tc.setup(docker, exec)
			runFailedSwitchBack(srv, job)

			saved, _ := srv.jobStore.LoadLatest()
			if saved.FailureCode != jobs.FailureRollbackPrepareRefused {
				t.Fatalf("job %s: %s", saved.FailureCode, saved.Message)
			}
			for _, want := range []string{"recreated it from the same image and settings", "payram-prepared", "docker rm"} {
				if !strings.Contains(saved.Message, want) {
					t.Errorf("message misses %q:\n%s", want, saved.Message)
				}
			}
			if c := docker.get("payram"); c.status != "running" || c.image != "payramapp/payram:3.14.0" || c.locked {
				t.Errorf("payram = %+v, want a new 3.14.0 running", c)
			}
			if aside := docker.get("payram-prepared"); aside.status == "running" || aside.image == "" || (tc.name == "cancel-rollback fails" && !aside.locked) {
				t.Errorf("the old container is kept aside, stopped: %+v", aside)
			}
		})
	}
}

// When nothing can bring the locked container back, the message says PayRam
// is stopped and how to recreate it, and nothing starts it.
func TestPutPayramBack_ALockedContainerThatCannotBeReplacedSaysSo(t *testing.T) {
	exec := &prepareExec{result: dockerexec.ExecResult{ExitCode: 3, Stdout: []byte(`{"ok":false,"changed":true,"error":"half done"}` + "\n")}}
	srv, docker, job, _ := failedV314Update(t, "running", exec)
	docker.failRestart = true
	wire := srv.switchWiring
	srv.switchWiring = func(sw *switchover.Switch) {
		wire(sw)
		sw.RecreateSpec = func(context.Context, string) (*container.ContainerSpec, error) {
			return nil, errors.New("docker inspect failed")
		}
	}
	runFailedSwitchBack(srv, job)

	saved, _ := srv.jobStore.LoadLatest()
	if saved.FailureCode != jobs.FailureRollbackPrepareRefused {
		t.Fatalf("job %s: %s", saved.FailureCode, saved.Message)
	}
	for _, want := range []string{"PayRam is stopped", "docker rm payram", "`docker start` will not work", "can send a payout twice"} {
		if !strings.Contains(saved.Message, want) {
			t.Errorf("message misses %q:\n%s", want, saved.Message)
		}
	}
	if strings.Contains(saved.Message, "keeps running") || strings.Contains(saved.Message, "restarted") {
		t.Errorf("message must not say PayRam runs:\n%s", saved.Message)
	}
}

// Starting a stopped v3.14 for prepare-rollback would run its migrations on a
// database just judged unchanged, so PayRam is left for a person; a version
// that ran until the check stopped it runs again.
func TestPutPayramBack_StoppedNewVersionIsNeverStartedToPrepareIt(t *testing.T) {
	for name, ranBeforeCheck := range map[string]bool{"it had stopped by itself": false, "the check stopped it": true} {
		t.Run(name, func(t *testing.T) {
			exec := &prepareExec{}
			srv, docker, job, _ := failedV314UpdateOn(t, &switchBackDatabase{now: stateAtBackup()}, "exited", exec)
			job.StoppedForCheck = ranBeforeCheck
			srv.jobStore.Save(job)
			runFailedSwitchBack(srv, job)

			saved, _ := srv.jobStore.LoadLatest()
			if saved.FailureCode != jobs.FailureRollbackPrepareRefused {
				t.Fatalf("job %s: %s", saved.FailureCode, saved.Message)
			}
			if len(exec.prepareCalls()) != 0 || docker.did("start payram") != ranBeforeCheck {
				t.Errorf("commands %v, docker %v", exec.calls, docker.calls)
			}
			if prev := docker.get("payram-previous"); prev.status == "running" {
				t.Errorf("the older version cannot use the database: %+v", prev)
			}
			if want := map[bool]string{false: "3.14.0, stopped", true: "3.14.0, running again"}[ranBeforeCheck]; !strings.Contains(saved.Message, want) {
				t.Errorf("message misses %q: %s", want, saved.Message)
			}
		})
	}
}

// A restored backup is the older version's own data: nothing converts it, and
// the new version does not run on it again, whether it ran, had stopped, or the
// power failed right after the restore.
func TestPutPayramBack_ARestoredDatabaseIsOnlyMadeToFit(t *testing.T) {
	for name, tc := range map[string]struct {
		now      *jobs.DatabaseState
		status   string
		check    jobs.DatabaseCheck
		restores int
	}{
		"it ran":                          {stateMigrated("w1"), "running", "", 1},
		"it had stopped":                  {stateMigrated("w1"), "exited", "", 1},
		"power cut in the restore's end":  {stateAtBackup(), "exited", jobs.DatabaseCheckRestoring, 0},
		"power cut after the restore":     {stateAtBackup(), "exited", jobs.DatabaseCheckRestored, 0},
		"updater restarted after it only": {stateAtBackup(), "running", jobs.DatabaseCheckRestored, 0},
	} {
		t.Run(name, func(t *testing.T) {
			exec := &prepareExec{result: dockerexec.ExecResult{ExitCode: 3}}
			db := &switchBackDatabase{now: tc.now}
			srv, docker, job, _ := failedV314UpdateOn(t, db, tc.status, exec)
			job.DatabaseCheck = tc.check
			srv.jobStore.Save(job)
			runFailedSwitchBack(srv, job)

			if db.restores != tc.restores || len(db.fittedFor) != 1 || db.fittedFor[0] != "payram-previous" {
				t.Errorf("restores %d, made to fit %v; want %d and payram-previous once", db.restores, db.fittedFor, tc.restores)
			}
			if len(exec.calls) != 0 || docker.did("start payram-failed") {
				t.Errorf("nothing of the newer version may run over a restored database: %v %v", exec.calls, docker.calls)
			}
			if c := docker.get("payram"); c.image != "payramapp/payram:3.12.0" || c.status != "running" {
				t.Errorf("payram = %+v, want the older version running (%v)", c, docker.calls)
			}
		})
	}
}

// The second step of an update that began before v3.14 goes back to v3.14, on
// data from before it: v3.14 converts it again, so only the marks go.
func TestPutPayramBack_SecondStepGoesBackToAConvertingVersion(t *testing.T) {
	for backupFrom, want := range map[string]string{"3.12.0": "payram-previous (login kept)", "3.14.0": "", "develop": ""} {
		t.Run(backupFrom, func(t *testing.T) {
			db := &switchBackDatabase{now: stateMigrated("w1")}
			exec := &prepareExec{}
			srv, _, job, _ := failedV314UpdateOn(t, db, "running", exec)
			srv.versionLabel = func(_ context.Context, name string) (string, error) {
				return map[string]string{"payram": "3.15.0", "payram-previous": "3.14.0"}[name], nil
			}
			job.BackupPath = "/backups/payram-backup-20261222-100000-" + backupFrom + "-to-3.14.0.dump"
			srv.jobStore.Save(job)
			runFailedSwitchBack(srv, job)
			if got := strings.Join(db.fittedFor, ","); got != want || db.restores != 1 || len(exec.prepareCalls()) != 0 {
				t.Errorf("made to fit %q, want %q (restores %d, %v)", got, want, db.restores, exec.calls)
			}
		})
	}
}

// The power failed after the containers had their names back, while v3.14 was
// being checked: it is the good one, and must not be stopped.
func TestPutPayramBack_ARepairLeavesTheVersionAlreadySwitchedBack(t *testing.T) {
	db := &switchBackDatabase{now: stateAtBackup()}
	srv, docker, job, _ := failedV314UpdateOn(t, db, "running", &prepareExec{})
	docker.containers["payram-failed"] = docker.containers["payram-previous"]
	delete(docker.containers, "payram-previous")
	job.PreviousImage = "payramapp/payram:3.14.0"
	job.BackupPath = "/backups/payram-backup-20261222-100000-3.12.0-to-3.14.0.dump"
	job.DatabaseCheck, job.SwitchStage = jobs.DatabaseCheckRestored, jobs.SwitchStageReverting
	srv.jobStore.Save(job)
	runFailedSwitchBack(srv, job)
	if len(db.fittedFor) != 0 || docker.did("stop payram") || docker.get("payram").status != "running" {
		t.Errorf("fitted %v, payram %+v, calls %v", db.fittedFor, docker.get("payram"), docker.calls)
	}
}

// Putting the locked container back was cut off: nothing is guessed or started,
// also when that it had begun could not be saved.
func TestPutPayramBack_ACutOffUndoIsLeftForAPerson(t *testing.T) {
	for _, prepare := range []string{jobs.RollbackPrepareUndoing, jobs.RollbackPrepareStarted} {
		srv, docker, job, _ := failedV314UpdateOn(t, &switchBackDatabase{now: stateAtBackup()}, "created", &prepareExec{})
		job.DatabaseCheck, job.RollbackPrepare = jobs.DatabaseCheckUnchanged, prepare
		srv.jobStore.Save(job)
		runFailedSwitchBack(srv, job)
		saved, _ := srv.jobStore.LoadLatest()
		if saved.FailureCode != jobs.FailureRollbackPrepareRefused || docker.did("start payram") || docker.did("start payram-previous") {
			t.Errorf("%s: job %s, calls %v", prepare, saved.FailureCode, docker.calls)
		}
	}
}

// prepare-rollback locks the container, and only the job can tell an updater
// that starts again after a power cut.
func TestPutPayramBack_APowerCutAroundPrepareRollback(t *testing.T) {
	for state, wantImage := range map[string]string{jobs.RollbackPrepareDone: "payramapp/payram:3.12.0", jobs.RollbackPrepareStarted: "payramapp/payram:3.14.0"} {
		t.Run(state, func(t *testing.T) {
			exec := &prepareExec{}
			srv, docker, job, _ := failedV314UpdateOn(t, &switchBackDatabase{now: stateAtBackup()}, "exited", exec)
			job.RollbackPrepare, job.StoppedForCheck = state, true
			srv.jobStore.Save(job)
			runFailedSwitchBack(srv, job)
			if docker.did("start payram") && state == jobs.RollbackPrepareStarted && docker.get("payram-prepared").image == "" {
				t.Errorf("a container that may be locked was started: %v", docker.calls)
			}
			if c := docker.get("payram"); c.image != wantImage || c.status != "running" {
				t.Errorf("payram = %+v, want %s running (%v)", c, wantImage, docker.calls)
			}
			if len(exec.prepareCalls()) != 0 {
				t.Errorf("the command ran again: %v", exec.calls)
			}
			saved, _ := srv.jobStore.LoadLatest()
			if told := strings.Contains(saved.Message, "payram-prepared"); told != (state == jobs.RollbackPrepareStarted) {
				t.Errorf("what became of the locked container must be said: %s", saved.Message)
			}
		})
	}
}

// failedUpdateBetween is a failed update whose new container runs newImage and
// whose older one runs oldImage, both recorded in the job as well.
func failedUpdateBetween(t *testing.T, exec *prepareExec, oldVersion, newVersion string) (*Server, *switchDocker, *jobs.Job) {
	t.Helper()
	srv, docker, job := failedUpdateServer(t, &switchBackDatabase{now: stateAtBackup()}, "running")
	docker.containers["payram"].image = "payramapp/payram:" + newVersion
	docker.containers["payram-previous"].image = "payramapp/payram:" + oldVersion
	job.PreviousImage = "payramapp/payram:" + oldVersion
	job.FromVersion = oldVersion
	job.ResolvedTarget = newVersion
	if err := srv.jobStore.Save(job); err != nil {
		t.Fatal(err)
	}
	exec.docker = docker
	wire := srv.switchWiring
	srv.switchWiring = func(sw *switchover.Switch) { wire(sw); sw.Exec = exec }
	return srv, docker, job
}

// 3.13.x is the Smart Bridge hotfix, released from 3.12: it has no
// prepare-rollback (an unknown command prints its error on stdout and exits 0,
// which would read as "prepared"), so a rollback from it never sends the
// command, and a rollback from the security release (3.14.0 or later) to it
// still prepares in the 3.14 container first.
func TestPutPayramBack_TheHotfixIsNeverSentPrepareRollback(t *testing.T) {
	unknownCommand := dockerexec.ExecResult{Stdout: []byte(`Error: unknown command "prepare-rollback" for "myapp"` + "\n")}
	exec := &prepareExec{result: unknownCommand}
	srv, docker, job := failedUpdateBetween(t, exec, "3.12.4", "3.13.0")
	runFailedSwitchBack(srv, job)

	if calls := exec.prepareCalls(); len(calls) != 0 {
		t.Fatalf("prepare-rollback was sent to a 3.13.0 container, which has no such command: %v", calls)
	}
	if saved, _ := srv.jobStore.LoadLatest(); saved.FailureCode != jobs.FailureUpgradeRolledBack && saved.FailureCode != jobs.FailureUpgradeRolledBackRestored {
		t.Errorf("job %s: %s", saved.FailureCode, saved.Message)
	}
	if c := docker.get("payram"); c.image != "payramapp/payram:3.12.4" || c.status != "running" {
		t.Errorf("payram = %+v, want 3.12.4 switched back and running", c)
	}
}

func TestPutPayramBack_FromTheSecurityReleaseToTheHotfixStillPrepares(t *testing.T) {
	exec := &prepareExec{result: dockerexec.ExecResult{Stdout: []byte(`{"ok":true,"changed":true}` + "\n")}}
	srv, docker, job := failedUpdateBetween(t, exec, "3.13.0", "3.14.0")
	runFailedSwitchBack(srv, job)

	calls := exec.prepareCalls()
	if len(calls) != 1 || calls[0][0] != "payram" {
		t.Fatalf("prepare-rollback must run once, in the 3.14.0 container: %v", exec.calls)
	}
	if c := docker.get("payram"); c.image != "payramapp/payram:3.13.0" || c.status != "running" {
		t.Errorf("payram = %+v, want 3.13.0 switched back and running", c)
	}
}

func TestPutPayramBack_NoPrepareWhenBothVersionsAreOnTheSameSideOfV314(t *testing.T) {
	// 3.1.3 -> 3.10.0 (the shared fixture): nothing to prepare.
	db := &switchBackDatabase{now: stateAtBackup()}
	srv, _, job := failedUpdateServer(t, db, "running")
	exec := &prepareExec{result: dockerexec.ExecResult{ExitCode: 2}}
	wire := srv.switchWiring
	srv.switchWiring = func(sw *switchover.Switch) { wire(sw); sw.Exec = exec }
	runFailedSwitchBack(srv, job)

	if len(exec.calls) != 0 {
		t.Errorf("prepare-rollback ran for a rollback that does not cross v3.14: %v", exec.calls)
	}
	if saved, _ := srv.jobStore.LoadLatest(); saved.FailureCode != jobs.FailureUpgradeRolledBack {
		t.Errorf("job %s: %s", saved.FailureCode, saved.Message)
	}
}

func TestPutPayramBack_NewVersionThatNeverRanIsSwitchedBackWithoutPrepare(t *testing.T) {
	// A container that was created but never started changed nothing: there
	// is nothing to prepare and nothing to run the command in.
	exec := &prepareExec{result: dockerexec.ExecResult{ExitCode: 2}}
	srv, docker, job, _ := failedV314Update(t, "created", exec)
	runFailedSwitchBack(srv, job)

	if len(exec.calls) != 0 {
		t.Errorf("prepare-rollback ran in a container that never started: %v", exec.calls)
	}
	if c := docker.get("payram"); c.status != "running" || c.image != "payramapp/payram:3.12.0" {
		t.Errorf("payram = %+v, want 3.12.0 running", c)
	}
}

// One version rule: the image's label, then its tag, then what the job
// recorded. An install whose previous image is tagged latest (the installer
// falls back to it when it cannot look the version up) is still prepared.
func TestPutPayramBack_PreparesWhenThePreviousImageIsTaggedLatest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		label       map[string]string // container -> version label ("" = unreadable)
		fromVersion string
		wantPrepare bool
	}{
		{"label says 3.12.0", map[string]string{"payram-previous": "3.12.0"}, "", true},
		{"no label, the job recorded 3.12.0", nil, "3.12.0", true},
		{"nothing can be told: counts as old", nil, "", true},
		{"label says the previous one is 3.15.0: same line, nothing to prepare", map[string]string{"payram-previous": "3.15.0"}, "3.12.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &prepareExec{result: dockerexec.ExecResult{Stdout: []byte(`{"ok":true,"changed":true}` + "\n")}}
			srv, _, job, _ := failedV314Update(t, "running", exec)
			job.PreviousImage = "payramapp/payram:latest"
			job.FromVersion = tc.fromVersion
			srv.jobStore.Save(job)
			srv.versionLabel = func(_ context.Context, name string) (string, error) {
				if v := tc.label[name]; v != "" {
					return v, nil
				}
				return "", errors.New("no version label")
			}
			runFailedSwitchBack(srv, job)
			if got := len(exec.prepareCalls()) == 1; got != tc.wantPrepare {
				t.Fatalf("prepare-rollback ran = %v, want %v: %v", got, tc.wantPrepare, exec.calls)
			}
		})
	}
}
