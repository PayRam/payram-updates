package switchover

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/jobs"
)

// core's `payram prepare-rollback` leaves a marker in the container's own
// filesystem that makes the container exit at once on every start until
// `payram cancel-rollback` removes it (or the container is recreated). These
// tests run every path that puts a prepared container back against a fake
// that refuses to start while the marker exists.

const (
	keysImage  = "payramapp/payram:3.14.0"
	olderImage = "payramapp/payram:3.12.4"
)

// markerExec runs the commands core answers in a container: prepare-rollback
// writes the marker, cancel-rollback removes it, and only a running
// container can be exec'd into.
type markerExec struct {
	d       *fakeDocker
	prepare dockerexec.ExecResult // what prepare-rollback prints, after it wrote the marker
	cancel  dockerexec.ExecResult // what cancel-rollback answers (exit 0 removes the marker)
	calls   []string
}

func (e *markerExec) Exec(_ context.Context, name string, argv ...string) (dockerexec.ExecResult, error) {
	e.d.mu.Lock()
	defer e.d.mu.Unlock()
	command := strings.Join(argv, " ")
	e.calls = append(e.calls, name+": "+command)
	e.d.calls = append(e.d.calls, "exec "+name+" "+command)
	c, ok := e.d.containers[name]
	if !ok || !c.running {
		return dockerexec.ExecResult{ExitCode: 1, Stderr: []byte("Error response from daemon: container " + name + " is not running")}, nil
	}
	switch {
	case strings.HasSuffix(command, "prepare-rollback"):
		c.locked = true
		return e.prepare, nil
	case strings.HasSuffix(command, "cancel-rollback"):
		if e.cancel.ExitCode == 0 {
			c.locked = false
		}
		return e.cancel, nil
	}
	return dockerexec.ExecResult{}, nil
}

func (e *markerExec) cancelCalls() int {
	n := 0
	for _, call := range e.calls {
		if strings.HasSuffix(call, "cancel-rollback") {
			n++
		}
	}
	return n
}

type markerWorld struct {
	d    *fakeDocker
	w    *Switch
	exec *markerExec
	job  *jobs.Job
	rec  *memoryRecorder
	// specAsked is the containers RecreateSpec was asked about.
	specAsked []string
}

// newMarkerWorld has a v3.14 container named payram that is about to be
// prepared for a rollback to v3.12.
func newMarkerWorld(t *testing.T) *markerWorld {
	t.Helper()
	d := newFakeDocker()
	d.containers["payram"].image = keysImage
	w, rec, _ := newSwitch(d)
	world := &markerWorld{d: d, w: w, rec: rec, exec: &markerExec{d: d, prepare: dockerexec.ExecResult{Stdout: answer(`{"ok":true,"changed":true}`)}}}
	w.Exec = world.exec
	w.RecreateSpec = func(_ context.Context, name string) (*container.ContainerSpec, error) {
		world.specAsked = append(world.specAsked, name)
		return &container.ContainerSpec{Options: []string{"-p", "443:443/tcp", keysImage}, RestartPolicy: "unless-stopped", Image: keysImage, ExtraNetworks: []string{"monitoring"}}, nil
	}
	world.job = newJob()
	world.job.RequestedTarget, world.job.ResolvedTarget, world.job.FromVersion = "3.12.4", "3.12.4", "3.14.0"
	return world
}

func (m *markerWorld) assertV314Runs(t *testing.T) {
	t.Helper()
	m.d.mu.Lock()
	defer m.d.mu.Unlock()
	c, ok := m.d.containers["payram"]
	if !ok || c.image != keysImage || !c.running || c.locked {
		t.Fatalf("payram must run v3.14, unlocked: %s (locked=%v)", m.d.describe(), ok && c.locked)
	}
	if c.restart != "unless-stopped" {
		t.Errorf("restart policy = %s, want unless-stopped", c.restart)
	}
	for name, other := range m.d.containers {
		if name != "payram" && other.running {
			t.Errorf("%s runs next to payram: %s", name, m.d.describe())
		}
		if name != "payram" && other.restart != "no" {
			t.Errorf("%s could restart by itself (restart %s): %s", name, other.restart, m.d.describe())
		}
	}
}

func (m *markerWorld) startedLocked() bool {
	for _, call := range m.d.calls {
		if call == "start payram-previous" || call == "start payram-prepared" {
			return true
		}
	}
	return false
}

// Path (a), the dashboard: prepare-rollback fails (exit 3, a timeout, docker
// failing) in the container that runs. It is unlocked in place, then restarted.
func TestUndoPrepare_RunningContainerIsUnlockedThenRestarted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result dockerexec.ExecResult
	}{
		{"exit 3", dockerexec.ExecResult{ExitCode: 3, Stdout: answer(`{"ok":false,"changed":true,"error":"login not restored"}`)}},
		{"timeout", dockerexec.ExecResult{ExitCode: 124}},
		{"succeeded", dockerexec.ExecResult{Stdout: answer(`{"ok":true,"changed":true}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMarkerWorld(t)
			m.exec.prepare = tc.result
			ctx := context.Background()
			_ = m.w.PrepareRollback(ctx, "payram")
			m.d.containers["payram"].restart = "no" // as the database check leaves it

			res := m.w.UndoPrepare(ctx, "payram", "unless-stopped")
			if res.Outcome != PreparedRestarted {
				t.Fatalf("outcome = %s (%s)", res.Outcome, res.Message)
			}
			if got := m.d.containers["payram"].restart; got != "unless-stopped" {
				t.Errorf("restart policy = %q, want the merchant's back", got)
			}
			m.assertV314Runs(t)
			if m.exec.cancelCalls() != 1 {
				t.Errorf("cancel-rollback ran %d times: %v", m.exec.cancelCalls(), m.exec.calls)
			}
			if !strings.Contains(m.exec.calls[len(m.exec.calls)-1], "timeout 60 /payram cancel-rollback") {
				t.Errorf("cancel-rollback runs under a timeout: %v", m.exec.calls)
			}
			cancelAt, restartAt := -1, -1
			for i, call := range m.d.calls {
				if strings.HasSuffix(call, "cancel-rollback") {
					cancelAt = i
				}
				if call == "restart payram" {
					restartAt = i
				}
			}
			if cancelAt < 0 || restartAt < cancelAt {
				t.Errorf("the marker is removed before the restart: %v", m.d.calls)
			}
			if !strings.Contains(res.Message, "running") || strings.Contains(res.Message, "recreated") {
				t.Errorf("message must say what happened: %q", res.Message)
			}
		})
	}
}

// A container that cannot be unlocked in place is replaced by a new one from
// the same image and settings: a new container has no marker.
func TestUndoPrepare_WhenTheMarkerCannotBeRemovedTheContainerIsRecreated(t *testing.T) {
	m := newMarkerWorld(t)
	m.exec.prepare = dockerexec.ExecResult{ExitCode: 3, Stdout: answer(`{"ok":false,"changed":true}`)}
	m.exec.cancel = dockerexec.ExecResult{ExitCode: 1, Stderr: []byte("cannot remove the marker")}
	ctx := context.Background()
	_ = m.w.PrepareRollback(ctx, "payram")

	res := m.w.UndoPrepare(ctx, "payram", "")
	if res.Outcome != PreparedRecreated {
		t.Fatalf("outcome = %s (%s)", res.Outcome, res.Message)
	}
	m.assertV314Runs(t)
	if aside := m.d.containers["payram-prepared"]; aside == nil || aside.running || !aside.locked {
		t.Fatalf("the locked container is kept aside, stopped: %s", m.d.describe())
	}
	if len(m.specAsked) != 1 || m.specAsked[0] != "payram" {
		t.Errorf("the spec comes from the container being replaced: %v", m.specAsked)
	}
	for _, want := range []string{"payram-prepared", "recreated", "docker rm"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message misses %q: %s", want, res.Message)
		}
	}
	if m.d.createEnv["payram"] == nil && !contains(m.d.calls, "create payram") {
		t.Errorf("a new container is created: %v", m.d.calls)
	}
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// Path (b), the CLI rollback: prepare succeeded, the older version was
// switched in and failed its health check. The prepared container is stopped
// (as payram-previous); it must not be started (it would exit at once).
func TestRestore_PreparedContainerKeptAsideIsRecreatedNotStarted(t *testing.T) {
	m := newMarkerWorld(t)
	ctx := context.Background()
	olderSpec := newSpec()
	olderSpec.Image = olderImage
	olderSpec.Options = []string{"-p", "443:443/tcp", olderImage}
	if err := m.w.CreateNext(ctx, m.job, olderSpec); err != nil {
		t.Fatal(err)
	}
	if err := m.w.PrepareRollback(ctx, "payram"); err != nil {
		t.Fatal(err)
	}
	if err := m.w.Cutover(ctx, m.job, keysImage, "unless-stopped"); err != nil {
		t.Fatal(err)
	}
	probe := &fakeProbe{docker: m.d, healthy: map[string]bool{keysImage: true}} // the older one is not healthy
	if _, err := m.w.WaitHealthy(ctx, "payram", probe, ""); err == nil {
		t.Fatal("the older version was meant to fail its health check")
	}

	if err := m.w.Restore(ctx, m.job); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	m.assertV314Runs(t)
	if m.startedLocked() {
		t.Errorf("a locked container was started: %v", m.d.calls)
	}
	if !contains(m.d.calls, "create payram") {
		t.Errorf("v3.14 is recreated: %v", m.d.calls)
	}
	if m.d.containers["payram-failed"] == nil || m.d.containers["payram-prepared"] == nil {
		t.Errorf("the failed older version and the locked v3.14 are both kept: %s", m.d.describe())
	}
	if _, ok := m.d.containers["payram-previous"]; ok {
		t.Errorf("payram-previous is gone: %s", m.d.describe())
	}
}

// The same path, found again by an updater that restarted: it knows nothing
// of the prepare, only that the switch was below v3.14 from a v3.14 container.
func TestRestore_PreparedContainerIsRecognisedFromTheJobAlone(t *testing.T) {
	m := newMarkerWorld(t)
	ctx := context.Background()
	olderSpec := newSpec()
	olderSpec.Image = olderImage
	olderSpec.Options = []string{"-p", "443:443/tcp", olderImage}
	_ = m.w.CreateNext(ctx, m.job, olderSpec)
	_ = m.w.PrepareRollback(ctx, "payram")
	_ = m.w.Cutover(ctx, m.job, keysImage, "unless-stopped")

	repaired := &Switch{Docker: m.d, Record: m.rec, Exec: m.exec, RecreateSpec: m.w.RecreateSpec, Programs: m.w.Programs, Timing: m.w.Timing}
	if err := repaired.Restore(ctx, m.job); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	m.assertV314Runs(t)
	if m.startedLocked() {
		t.Errorf("a locked container was started: %v", m.d.calls)
	}
}

// Path (b) again, prepare refused or failed before the cutover: the container
// still holds the name and runs, locked or not. Restore unlocks it.
func TestRestore_PreparedRunningContainerIsUnlockedThenRestarted(t *testing.T) {
	m := newMarkerWorld(t)
	m.exec.prepare = dockerexec.ExecResult{ExitCode: 3, Stdout: answer(`{"ok":false,"changed":true}`)}
	ctx := context.Background()
	_ = m.w.PrepareRollback(ctx, "payram")
	if err := m.w.Restore(ctx, m.job); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	m.assertV314Runs(t)
	if m.exec.cancelCalls() != 1 {
		t.Errorf("cancel-rollback ran %d times", m.exec.cancelCalls())
	}
}

// A refusal that changed nothing wrote no marker: nothing to cancel, no
// restart, and PayRam is not touched.
func TestRestore_UnchangedContainerIsLeftAlone(t *testing.T) {
	m := newMarkerWorld(t)
	m.exec.prepare = dockerexec.ExecResult{ExitCode: 2, Stdout: answer(`{"ok":false,"changed":false,"error":"no"}`)}
	ctx := context.Background()
	_ = m.w.PrepareRollback(ctx, "payram")
	m.d.containers["payram"].locked = false // refused before the marker was written
	if err := m.w.Restore(ctx, m.job); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	m.assertV314Runs(t)
	if m.exec.cancelCalls() != 0 || contains(m.d.calls, "restart payram") {
		t.Errorf("nothing was prepared, so nothing is undone: %v", m.d.calls)
	}
}

// Path (c), a full restore whose database restore is refused after the
// container was already rolled back: the same Restore, same result.
// When the container cannot be recreated either, PayRam is not started
// (it would exit at once) and the message says what to do.
func TestRestore_WhenPreparedContainerCannotBeRecreatedItIsNotStarted(t *testing.T) {
	m := newMarkerWorld(t)
	ctx := context.Background()
	olderSpec := newSpec()
	olderSpec.Image = olderImage
	olderSpec.Options = []string{"-p", "443:443/tcp", olderImage}
	_ = m.w.CreateNext(ctx, m.job, olderSpec)
	_ = m.w.PrepareRollback(ctx, "payram")
	_ = m.w.Cutover(ctx, m.job, keysImage, "unless-stopped")
	m.w.RecreateSpec = func(context.Context, string) (*container.ContainerSpec, error) {
		return nil, errors.New("docker inspect failed")
	}

	err := m.w.Restore(ctx, m.job)
	if err == nil {
		t.Fatal("Restore must say PayRam is not running")
	}
	if m.startedLocked() {
		t.Errorf("a locked container was started: %v", m.d.calls)
	}
	for _, want := range []string{"stopped", "docker rm", "will not work"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message misses %q: %v", want, err)
		}
	}
}

// A container that was never prepared keeps its old behaviour: switched back
// and started as it is, no recreate.
func TestRestore_ContainerThatWasNeverPreparedIsStartedAsItIs(t *testing.T) {
	d := newFakeDocker()
	w, _, _ := newSwitch(d)
	job := newJob()
	probe := &fakeProbe{docker: d, healthy: map[string]bool{oldImage: true}}
	_ = runSwitch(t, w, d, probe, job)
	assertPayramRuns(t, d, oldImage, "unless-stopped")
	for _, call := range d.calls {
		if strings.HasPrefix(call, "create payram ") || strings.Contains(call, "payram-prepared") {
			t.Errorf("unexpected recreate: %v", d.calls)
		}
	}
}
