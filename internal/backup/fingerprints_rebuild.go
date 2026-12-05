package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/dbexec"
)

// fingerprintsRebuildTimeout bounds `payram fingerprints rebuild`, which signs
// every payout and secret again from what the database holds.
// RebuildFingerprints holds the command and the programs' restart to this one
// limit together, so PayRam core, which waits longer than five minutes for
// the answer, never sees a rebuild that worked reported as failed.
const fingerprintsRebuildTimeout = 5 * time.Minute

// FingerprintsRebuildResult is what running `payram fingerprints rebuild`
// came to, in the shape the updater's API and CLI return it: ok, the command's
// output (core's one JSON line first, then what it said on stderr) and, when
// it did not work, why. OK is true only when the rebuild succeeded and the
// signing programs that needed it are running again.
type FingerprintsRebuildResult struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
	Error  string `json:"error"`
}

// RebuildFingerprints runs `payram fingerprints rebuild` in the PayRam
// container, as root, then restarts the signing programs that are running or
// failed (never one that was stopped on purpose), through supervisorctl:
// the container itself is never restarted. It refuses with the same words as a
// restore while an update, a rollback or a restore holds the container.
func (m *Manager) RebuildFingerprints(ctx context.Context, containerName string) FingerprintsRebuildResult {
	if containerName == "" {
		return FingerprintsRebuildResult{Error: "the PayRam container is not known, so its fingerprints cannot be rebuilt"}
	}
	release, err := m.lockContainer()
	if err != nil {
		if errors.Is(err, ErrRestoreLocked) {
			return FingerprintsRebuildResult{Error: MessageRestoreLocked}
		}
		return FingerprintsRebuildResult{Error: err.Error()}
	}
	defer release()

	ctx, cancel := context.WithTimeout(ctx, fingerprintsRebuildTimeout)
	defer cancel()
	result := m.execFingerprintsRebuild(ctx, containerName)
	if !result.OK {
		return result
	}
	restarted, err := m.restartSigningPrograms(ctx, containerName)
	if err != nil {
		result.OK = false
		result.Error = fmt.Sprintf("The fingerprints were rebuilt, but the signing programs could not be restarted: %v. Restart them with: docker exec %s supervisorctl restart %s",
			err, containerName, strings.Join(restarted, " "))
		return result
	}
	if len(restarted) > 0 {
		m.Logger.Printf("Restarted %s in %s so they read the rebuilt fingerprints", strings.Join(restarted, ", "), containerName)
	}
	return result
}

// execFingerprintsRebuild runs the command and nothing else. A restore calls
// it while PayRam's programs are stopped (they start again afterwards), and
// RebuildFingerprints calls it with the container lock held.
func (m *Manager) execFingerprintsRebuild(ctx context.Context, containerName string) FingerprintsRebuildResult {
	exec := m.ContainerExec
	if exec == nil {
		exec = defaultContainerExec(m.Config.DockerBin, m.Logger)
	}
	ctx, cancel := context.WithTimeout(ctx, fingerprintsRebuildTimeout)
	defer cancel()

	var stdout bytes.Buffer
	run, err := exec.ExecStream(ctx, containerName, nil, &stdout, "/payram", "fingerprints", "rebuild")
	output := strings.TrimSpace(stdout.String())
	if stderr := strings.TrimSpace(string(run.Stderr)); stderr != "" {
		if output != "" {
			output += "\n"
		}
		output += stderr
	}
	switch {
	case err != nil:
		return FingerprintsRebuildResult{Output: output, Error: fmt.Sprintf("could not run payram fingerprints rebuild in %s: %v", containerName, err)}
	case run.ExitCode != 0:
		return FingerprintsRebuildResult{Output: output, Error: fmt.Sprintf("payram fingerprints rebuild failed in %s (exit status %d): %s", containerName, run.ExitCode, dbexec.TruncateOutput([]byte(output)))}
	}
	// Core's last non-empty stdout line is its JSON answer, and says ok. A
	// line that says it did not work is a failure whatever the exit code was;
	// a last line without ok (an older core, or a log line) leaves the exit
	// code to decide.
	var line struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
	}
	if last := lastNonEmptyLine(stdout.String()); json.Unmarshal([]byte(last), &line) == nil && line.OK != nil && !*line.OK {
		return FingerprintsRebuildResult{Output: output, Error: fmt.Sprintf("payram fingerprints rebuild in %s said it did not work: %s", containerName, dbexec.TruncateOutput([]byte(output)))}
	}
	return FingerprintsRebuildResult{OK: true, Output: output}
}

// restartSigningPrograms restarts the signing programs supervisord has that
// are RUNNING, STARTING, BACKOFF, EXITED or FATAL, so they take the rebuilt
// fingerprints and the spent ledger as they are now. STOPPED ones stay
// stopped: something stopped them on purpose (a restore whose keys did not come
// back). It returns the programs it tried to restart.
func (m *Manager) restartSigningPrograms(ctx context.Context, containerName string) ([]string, error) {
	status, err := m.runSupervisorctl(ctx, containerName, "status")
	programs, parsed := ParseSupervisorStatus(status)
	if err != nil && !parsed {
		return container.SigningPrograms, fmt.Errorf("supervisorctl is not usable in %s (%s)", containerName, dbexec.TruncateOutput([]byte(err.Error())))
	}
	var restart []string
	for _, name := range container.SigningPrograms {
		switch programs[name] {
		case "RUNNING", "STARTING", "BACKOFF", "EXITED", "FATAL":
			restart = append(restart, name)
		}
	}
	if len(restart) == 0 {
		return nil, nil
	}
	restartCtx, cancel := context.WithTimeout(ctx, programsStartTimeout)
	defer cancel()
	if _, err := m.runSupervisorctl(restartCtx, containerName, append([]string{"restart"}, restart...)...); err != nil {
		return restart, err
	}
	return restart, nil
}

// lastNonEmptyLine is the last line of text that holds more than whitespace.
func lastNonEmptyLine(text string) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
