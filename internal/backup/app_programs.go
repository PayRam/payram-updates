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
		if _, err := m.runSupervisorctl(startCtx, containerName, append([]string{"start"}, start...)...); err != nil {
			return left, fmt.Errorf("PayRam's programs (%s) could not be started again: %v. Start them with: docker exec %s supervisorctl start %s",
				strings.Join(start, ", "), err, containerName, strings.Join(start, " "))
		}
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
