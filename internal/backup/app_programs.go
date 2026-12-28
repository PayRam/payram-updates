package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/payram/payram-updater/internal/dbexec"
)

// supervisorStates are the states supervisorctl status prints.
var supervisorStates = map[string]bool{
	"RUNNING": true, "STARTING": true, "STOPPED": true, "STOPPING": true,
	"BACKOFF": true, "EXITED": true, "FATAL": true, "UNKNOWN": true,
}

// programsStartTimeout bounds starting PayRam's programs again. It does not
// use the restore's context, which may already be cancelled.
const programsStartTimeout = 2 * time.Minute

// ProgramsWait is how long StartPrograms watches the programs it started:
// they must all be RUNNING within RunningWithin, and still RUNNING at least
// Settle after the start (a program that cannot reach Redis exits after a few
// seconds and ends FATAL while /health still says ok).
type ProgramsWait struct {
	RunningWithin time.Duration
	Settle        time.Duration
	PollEvery     time.Duration
}

// DefaultProgramsWait is what servers use.
var DefaultProgramsWait = ProgramsWait{RunningWithin: 30 * time.Second, Settle: 10 * time.Second, PollEvery: 2 * time.Second}

// programsWait is replaced in this package's tests.
var programsWait = DefaultProgramsWait

// Supervisorctl runs supervisorctl with args inside a container and returns
// its output.
type Supervisorctl func(ctx context.Context, args ...string) (string, error)

// ProgramsNotRunningError says which of the programs that were started again
// are not RUNNING, and how to start them.
type ProgramsNotRunningError struct {
	Container string
	// States are the programs that are not RUNNING, by name.
	States map[string]string
	// Cause is what supervisorctl start said, when it failed.
	Cause error
}

// PayramDown reports whether PayRam itself is down: its API, the Redis that
// every program needs, or what serves the dashboard and the payment pages
// (nginx and payram-web; the health check asks the API directly and does not
// see them). Any other program can keep stopping for a reason of its own (a
// blockchain node that does not answer).
func (e *ProgramsNotRunningError) PayramDown() bool {
	for name, state := range e.States {
		if state == "UNKNOWN" || isRedis(name) || name == "nginx" || name == "payram-web" || strings.Contains(name, "payram-core") {
			return true
		}
	}
	return false
}

// Names are the programs that are not RUNNING, sorted.
func (e *ProgramsNotRunningError) Names() []string {
	names := make([]string, 0, len(e.States))
	for name := range e.States {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Command starts them.
func (e *ProgramsNotRunningError) Command() string {
	return "docker exec " + e.Container + " supervisorctl start " + strings.Join(e.Names(), " ")
}

func (e *ProgramsNotRunningError) Error() string {
	var listed []string
	for _, name := range e.Names() {
		listed = append(listed, name+" ("+e.States[name]+")")
	}
	said := ""
	if e.Cause != nil {
		said = fmt.Sprintf(" (%v)", e.Cause)
	}
	return fmt.Sprintf("PayRam's programs did not all come back%s: %s %s not running, even if /health says ok. Start them with: %s",
		said, strings.Join(listed, ", "), map[bool]string{true: "is", false: "are"}[len(listed) == 1], e.Command())
}

// isRedis says a supervisord program is PayRam's Redis, which every other
// program needs when it starts.
func isRedis(name string) bool { return strings.Contains(strings.ToLower(name), "redis") }

// startProgramsAgain starts the programs stopAppPrograms stopped, except
// keepStopped, and returns the ones it left stopped.
type startProgramsAgain func(keepStopped []string) (left []string, err error)

// stopAppPrograms stops PayRam's own programs inside container (everything
// supervisord runs except PostgreSQL and the configured exclusions) so
// nothing writes to the database while it is replaced. Only RUNNING and
// STARTING programs are stopped. The returned function starts exactly those
// again, except any it is told to leave stopped, and says which stay stopped;
// call it once, always, whatever happened in between.
//
// With keys to restore the configured exclusions are not consulted at all:
// every program but PostgreSQL stops, so nothing signs while the keys are
// replaced, whatever programs core adds.
//
// When the container is unknown or has no supervisorctl, the restore goes
// on with a warning: PostgreSQL's locks then keep the replacement consistent,
// but a writer may see errors while it runs. With keysToRestore it does not
// go on: the signing programs would run while their keys are replaced, so it
// stops before anything was changed.
func (m *Manager) stopAppPrograms(ctx context.Context, containerName string, keysToRestore bool) (startProgramsAgain, error) {
	nothing := func([]string) ([]string, error) { return nil, nil }
	if containerName == "" {
		if keysToRestore {
			return nil, errors.New("the PayRam containerName is not known, so its signing programs cannot be stopped while the keys are restored; nothing was changed")
		}
		m.Logger.Printf("Warning: the PayRam containerName is not known, so its programs were not stopped; make sure nothing writes to the database during the restore")
		return nothing, nil
	}

	status, err := m.runSupervisorctl(ctx, containerName, "status")
	programs, parsed := ParseSupervisorStatus(status)
	if err != nil && !parsed {
		// supervisorctl exits 3 when some program is not RUNNING; that output
		// still parses. Anything else means it is not usable here.
		if keysToRestore {
			return nil, fmt.Errorf("supervisorctl is not available in %s (%s), so its signing programs cannot be stopped while the keys are restored; nothing was changed", containerName, dbexec.TruncateOutput([]byte(err.Error())))
		}
		m.Logger.Printf("Warning: supervisorctl is not available in %s (%s); PayRam's programs were not stopped for the restore", containerName, dbexec.TruncateOutput([]byte(err.Error())))
		return nothing, nil
	}

	exclude := m.Config.SupervisorExclude
	if keysToRestore {
		exclude = nil
	}
	toStop := AppPrograms(programs, nil, exclude, "RUNNING", "STARTING")
	if len(toStop) == 0 {
		m.Logger.Printf("No PayRam programs are running in %s; nothing to stop", containerName)
		return nothing, nil
	}

	startAgain := func(keepStopped []string) ([]string, error) {
		keep := make(map[string]bool, len(keepStopped))
		for _, name := range keepStopped {
			keep[name] = true
		}
		var start, left []string
		for _, name := range toStop {
			if keep[name] {
				left = append(left, name)
			} else {
				start = append(start, name)
			}
		}
		if len(left) > 0 {
			m.Logger.Printf("Leaving these programs stopped in %s: %s", containerName, strings.Join(left, ", "))
		}
		if len(start) == 0 {
			return left, nil
		}
		startCtx, cancel := context.WithTimeout(context.Background(), programsStartTimeout)
		defer cancel()
		m.Logger.Printf("Starting PayRam's programs again in %s: %s", containerName, strings.Join(start, ", "))
		supervisorctl := func(ctx context.Context, args ...string) (string, error) {
			return m.runSupervisorctl(ctx, containerName, args...)
		}
		if err := StartPrograms(startCtx, supervisorctl, containerName, start, programsWait); err != nil {
			return left, err
		}
		m.Logger.Printf("All %d PayRam programs are running in %s", len(start), containerName)
		return left, nil
	}

	m.Logger.Printf("Stopping PayRam's programs in %s so nothing writes to the database: %s", containerName, strings.Join(toStop, ", "))
	if _, err := m.runSupervisorctl(ctx, containerName, append([]string{"stop"}, toStop...)...); err != nil {
		if _, startErr := startAgain(nil); startErr != nil {
			m.Logger.Printf("Warning: %v", startErr)
		}
		return nil, fmt.Errorf("could not stop PayRam's programs in %s before the restore, so nothing was changed: %v", containerName, err)
	}
	return startAgain, nil
}

// StartPrograms is the one way PayRam's stopped programs are started again,
// after a restore and after an update that did not switch. Redis goes first,
// alone: the other programs give up when it is not there yet (supervisorctl
// start returns once it is RUNNING). Then every one of names must be RUNNING
// and stay so; a *ProgramsNotRunningError names the ones that are not.
func StartPrograms(ctx context.Context, supervisorctl Supervisorctl, containerName string, names []string, wait ProgramsWait) error {
	var redis, rest []string
	for _, name := range names {
		if isRedis(name) {
			redis = append(redis, name)
		} else {
			rest = append(rest, name)
		}
	}
	// One that does not start keeps none of the others down.
	var cause error
	for _, batch := range [][]string{redis, rest} {
		if len(batch) == 0 {
			continue
		}
		if _, err := supervisorctl(ctx, append([]string{"start"}, batch...)...); err != nil {
			cause = errors.Join(cause, err)
		}
	}

	started := time.Now()
	// The start may have used up most of ctx; what runs is still worth knowing.
	statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait.RunningWithin+programsStartTimeout)
	defer cancel()
	for {
		status, err := supervisorctl(statusCtx, "status")
		programs, parsed := ParseSupervisorStatus(status)
		notRunning := map[string]string{}
		for _, name := range names {
			switch state := programs[name]; {
			case err != nil && !parsed:
				notRunning[name] = "UNKNOWN"
			case state != "RUNNING":
				if state == "" {
					state = "UNKNOWN"
				}
				notRunning[name] = state
			}
		}
		elapsed := time.Since(started)
		if len(notRunning) == 0 && elapsed >= wait.Settle {
			return nil
		}
		unreadable := err != nil && !parsed && cause != nil // supervisorctl itself does not work
		if elapsed >= wait.RunningWithin || unreadable {
			return &ProgramsNotRunningError{Container: containerName, States: notRunning, Cause: cause}
		}
		time.Sleep(wait.PollEvery)
	}
}

// AppPrograms returns, sorted, the PayRam programs among a parsed
// `supervisorctl status` that are in one of states. PostgreSQL is never one
// of them (an update or a restore must keep the database up), nor is any
// name in exclude; when include is non-empty only those names count. The
// update engine and the restore both decide what to stop with it.
func AppPrograms(programs map[string]string, include, exclude []string, states ...string) []string {
	wanted := make(map[string]bool, len(states))
	for _, state := range states {
		wanted[state] = true
	}
	excluded := make(map[string]bool, len(exclude))
	for _, name := range exclude {
		excluded[name] = true
	}
	included := make(map[string]bool, len(include))
	for _, name := range include {
		included[name] = true
	}
	var names []string
	for name, state := range programs {
		switch {
		case strings.Contains(strings.ToLower(name), "postgres"), excluded[name]:
		case len(included) > 0 && !included[name]:
		case wanted[state]:
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// runSupervisorctl runs supervisorctl inside the container and returns its
// output (stdout and stderr together).
func (m *Manager) runSupervisorctl(ctx context.Context, container string, args ...string) (string, error) {
	cmd := dbexec.Command{
		Name: m.Config.DockerBin,
		Args: append([]string{"exec", container, "supervisorctl"}, args...),
	}
	if cmd.Name == "" {
		cmd.Name = "docker"
	}
	var out strings.Builder
	stderr, err := m.runner().Run(ctx, cmd, nil, &out)
	output := out.String() + string(stderr)
	if err != nil {
		return output, fmt.Errorf("%v: %s", err, dbexec.TruncateOutput([]byte(output)))
	}
	return output, nil
}

// ParseSupervisorStatus reads `supervisorctl status` lines ("name STATE
// ..."). parsed is false when no line looks like a program status.
func ParseSupervisorStatus(output string) (programs map[string]string, parsed bool) {
	programs = make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !supervisorStates[fields[1]] {
			continue
		}
		programs[fields[0]] = fields[1]
	}
	return programs, len(programs) > 0
}
