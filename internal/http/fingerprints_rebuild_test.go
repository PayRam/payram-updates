package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/payram/payram-updater/internal/backup"
	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/dbexec"
	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
)

const rebuildJSONLine = `{"command":"fingerprints rebuild","payoutsSealed":2,"spentLedger":"kept"}`

// fakeContainerTools stands in for docker in the PayRam container: it answers
// `/payram fingerprints rebuild` (exec) and supervisorctl (runner).
type fakeContainerTools struct {
	mu         sync.Mutex
	rebuildErr string // when set, the command exits 1 with this on stderr
	commands   []string
}

func (f *fakeContainerTools) record(args ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, strings.Join(args, " "))
}

func (f *fakeContainerTools) ExecStream(_ context.Context, container string, _ io.Reader, stdout io.Writer, argv ...string) (dockerexec.ExecResult, error) {
	f.record(append([]string{"exec", container}, argv...)...)
	if f.rebuildErr != "" {
		return dockerexec.ExecResult{ExitCode: 1, Stderr: []byte(f.rebuildErr)}, nil
	}
	io.WriteString(stdout, rebuildJSONLine+"\n")
	return dockerexec.ExecResult{}, nil
}

func (f *fakeContainerTools) Run(_ context.Context, cmd dbexec.Command, _ io.Reader, stdout io.Writer) ([]byte, error) {
	f.record(cmd.Args...)
	if stdout != nil && strings.Contains(strings.Join(cmd.Args, " "), "status") {
		io.WriteString(stdout, "account-processor  RUNNING  pid 3, uptime 0:01:00\n")
	}
	return nil, nil
}

func (f *fakeContainerTools) ran(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.commands {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func newRebuildServer(t *testing.T, tools *fakeContainerTools) *Server {
	t.Helper()
	stateDir := t.TempDir()
	cfg := &config.Config{StateDir: stateDir, TargetContainerName: "payram"}
	mgr := backup.NewManager(backup.Config{StateDir: stateDir, TargetContainerName: "payram"}, &backup.RealExecutor{}, logger.StdLogger())
	mgr.Runner = tools
	mgr.ContainerExec = tools
	return &Server{config: cfg, jobStore: jobs.NewStore(stateDir), backupManager: mgr}
}

type rebuildAnswer struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
	Error  string `json:"error"`
}

func callRebuild(t *testing.T, srv *Server, method string) (int, rebuildAnswer) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.HandleUpgradeFingerprintsRebuild()(rec, httptest.NewRequest(method, "/upgrade/fingerprints-rebuild", nil))
	var answer rebuildAnswer
	if rec.Code != http.StatusMethodNotAllowed {
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("the answer is not JSON (%d): %q", rec.Code, rec.Body.String())
		}
	}
	return rec.Code, answer
}

func TestHandleUpgradeFingerprintsRebuild_RunsTheCommandAndReturnsItsLine(t *testing.T) {
	tools := &fakeContainerTools{}
	srv := newRebuildServer(t, tools)

	code, answer := callRebuild(t, srv, http.MethodPost)
	if code != http.StatusOK || !answer.OK || answer.Error != "" {
		t.Fatalf("answer = %d %+v", code, answer)
	}
	if !strings.HasPrefix(answer.Output, rebuildJSONLine) {
		t.Errorf("output = %q, want core's JSON line", answer.Output)
	}
	if !tools.ran("exec payram /payram fingerprints rebuild") || !tools.ran("supervisorctl restart account-processor") {
		t.Errorf("commands = %v", tools.commands)
	}
	if tools.ran("docker restart") || tools.ran(" restart payram") {
		t.Errorf("the container must not be restarted: %v", tools.commands)
	}
	if srv.upgradeRunning.Load() {
		t.Error("the update slot must be free again")
	}
}

func TestHandleUpgradeFingerprintsRebuild_AFailedCommandIsAnErrorAnswer(t *testing.T) {
	tools := &fakeContainerTools{rebuildErr: "rebuild: database is read-only"}
	srv := newRebuildServer(t, tools)

	code, answer := callRebuild(t, srv, http.MethodPost)
	if code != http.StatusInternalServerError || answer.OK || !strings.Contains(answer.Error, "database is read-only") {
		t.Fatalf("answer = %d %+v", code, answer)
	}
	if tools.ran("supervisorctl") {
		t.Errorf("no program is restarted after a failed rebuild: %v", tools.commands)
	}
}

func TestHandleUpgradeFingerprintsRebuild_RefusesWhileAJobRuns(t *testing.T) {
	t.Run("an update holds the slot", func(t *testing.T) {
		tools := &fakeContainerTools{}
		srv := newRebuildServer(t, tools)
		if err := srv.claimUpgradeSlot(); err != nil {
			t.Fatal(err)
		}
		code, answer := callRebuild(t, srv, http.MethodPost)
		if code != http.StatusConflict || answer.OK || answer.Error == "" || len(tools.commands) != 0 {
			t.Fatalf("answer = %d %+v, commands %v", code, answer, tools.commands)
		}
		if !srv.upgradeRunning.Load() {
			t.Error("a refusal must not free the slot of the update that holds it")
		}
	})
	t.Run("a job is still active on disk", func(t *testing.T) {
		tools := &fakeContainerTools{}
		srv := newRebuildServer(t, tools)
		job := jobs.NewJob("job-active", jobs.JobModeDashboard, "3.13.0")
		job.State = jobs.JobStateExecuting
		if err := srv.jobStore.Save(job); err != nil {
			t.Fatal(err)
		}
		code, answer := callRebuild(t, srv, http.MethodPost)
		if code != http.StatusConflict || answer.OK || !strings.Contains(answer.Error, "job-active") || len(tools.commands) != 0 {
			t.Fatalf("answer = %d %+v, commands %v", code, answer, tools.commands)
		}
		if srv.upgradeRunning.Load() {
			t.Error("the slot taken for the check must be freed")
		}
	})
	t.Run("a rollback or restore from the command line holds the container", func(t *testing.T) {
		tools := &fakeContainerTools{}
		srv := newRebuildServer(t, tools)
		release, err := jobs.AcquireContainerLock(srv.config.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		code, answer := callRebuild(t, srv, http.MethodPost)
		if code != http.StatusConflict || answer.OK || answer.Error == "" || len(tools.commands) != 0 {
			t.Fatalf("answer = %d %+v, commands %v", code, answer, tools.commands)
		}
	})
}

func TestHandleUpgradeFingerprintsRebuild_OnlyPost(t *testing.T) {
	srv := newRebuildServer(t, &fakeContainerTools{})
	if code, _ := callRebuild(t, srv, http.MethodGet); code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", code)
	}
}
