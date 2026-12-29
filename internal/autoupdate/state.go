package autoupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/payram/payram-updater/internal/atomicfile"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/policy"
)

// State is what the updater remembers between checks, so a restart neither
// shortens the wait nor starts over after a failure.
type State struct {
	// Target is the release the rest is about.
	Target string `json:"target,omitempty"`
	// AllowedSince is when this server first saw Target marked as allowed to
	// install by itself. The wait runs from here, not from the release date:
	// the policy can reach servers later than the release.
	AllowedSince time.Time `json:"allowedSince,omitzero"`
	// DelayShare (0 to 1) is this server's share of the random extra delay,
	// so that servers do not all update at once.
	DelayShare float64 `json:"delayShare,omitempty"`
	// Attempts counts the automatic updates started to Target.
	Attempts int `json:"attempts,omitempty"`
	// Paused are the releases that are not installed by themselves any more:
	// they were switched back, or the merchant went back from them.
	Paused []string `json:"paused,omitempty"`
	// NeedsPerson: an update ended in a way a person must look at. Kept here
	// and not read from the last job, which the next job overwrites.
	NeedsPerson bool `json:"needsPerson,omitempty"`
	// HighestRun is the newest release seen running. A lower one running
	// means somebody went back on purpose, by whatever way.
	HighestRun string `json:"highestRun,omitempty"`
	// Sequence is the highest signed policy sequence seen.
	Sequence int64 `json:"sequence,omitempty"`
}

// WithoutWait forgets which release was waited for, and keeps what must
// outlive it.
func (s State) WithoutWait() State {
	return State{Paused: s.Paused, NeedsPerson: s.NeedsPerson, HighestRun: s.HighestRun, Sequence: s.Sequence}
}

// AfterUpdate is the state once an update has ended, whoever started it. The
// daemon calls it for every update it runs, and Decide for the last one (it
// may have been run by an older updater): applying it twice changes nothing.
func (s State) AfterUpdate(job *jobs.Job) State {
	if job == nil || job.State != jobs.JobStateFailed {
		return s
	}
	if !runsPreviousVersion(job) {
		s.NeedsPerson = true
	} else if changedNothing(job) {
		return s
	}
	// Also when a person is needed: once they put PayRam right, the release
	// that caused it must not install by itself again.
	return s.pause(jobTarget(job))
}

// AfterSuccess is the state once an update has succeeded. Only one that a
// person started clears NeedsPerson.
func (s State) AfterSuccess(job *jobs.Job) State {
	if job.Source != jobs.SourceAutomatic {
		s.NeedsPerson = false
		s.Paused = slices.DeleteFunc(slices.Clone(s.Paused), func(v string) bool { return sameVersion(v, job.ResolvedTarget) })
	}
	if !sameVersion(job.ResolvedTarget, s.Target) {
		s.Attempts = 0 // a breakpoint on the way was reached; the rest is a new update
	}
	s.HighestRun = newer(s.HighestRun, job.ResolvedTarget)
	return s
}

func (s State) pause(version string) State {
	if _, err := policy.ParseVersion(version); err != nil || s.isPaused(version) {
		return s
	}
	s.Paused = append(slices.Clone(s.Paused), version)
	return s
}

func (s State) isPaused(version string) bool {
	return slices.ContainsFunc(s.Paused, func(v string) bool { return sameVersion(v, version) })
}

// seenRunning takes note of the version PayRam runs now.
func (s State) seenRunning(current string) State {
	running, err := policy.ParseVersion(current)
	if err != nil {
		return s
	}
	if highest, err := policy.ParseVersion(s.HighestRun); err == nil && running.LessThan(highest) {
		s = s.pause(s.HighestRun)
	}
	s.HighestRun = current
	// What is not newer than the running release no longer matters.
	s.Paused = slices.DeleteFunc(slices.Clone(s.Paused), func(v string) bool {
		paused, err := policy.ParseVersion(v)
		return err != nil || !running.LessThan(paused)
	})
	if len(s.Paused) == 0 {
		s.Paused = nil
	}
	return s
}

func newer(a, b string) string {
	va, err := policy.ParseVersion(a)
	if err != nil {
		return b
	}
	if vb, err := policy.ParseVersion(b); err == nil && vb.GreaterThan(va) {
		return b
	}
	return a
}

// StatePath is the state's file in the updater's state directory.
func StatePath(stateDir string) string {
	return filepath.Join(stateDir, "auto-update-state.json")
}

// ErrStateUnreadable: the state's file is there but damaged, or cannot be read.
var ErrStateUnreadable = errors.New("could not read what was noted about earlier updates")

// NotSavedAdvice says what to do when automatic updates could not be turned on
// or off because of err: a full disk and an unreadable state need different things.
func NotSavedAdvice(err error, statePath string) string {
	if errors.Is(err, ErrStateUnreadable) {
		return fmt.Sprintf("The updater cannot read what it noted about earlier updates. On the server, delete %s, then try again.", statePath)
	}
	return "Check that the server's disk is not full, then try again."
}

// LoadState reads the state; a missing file is an empty state. A file that
// cannot be read is ErrStateUnreadable, not an empty state: it may hold a pause.
func LoadState(path string) (State, error) {
	var state State
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err != nil {
		return State{}, fmt.Errorf("%w (%s): %w", ErrStateUnreadable, path, err)
	}
	return state, nil
}

// SaveState writes the state, readable by root only.
func SaveState(path string, state State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("failed to create the state directory: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(path, append(data, '\n'), 0600)
}

// ForgetWait saves the state WithoutWait, unless it is that already.
func ForgetWait(path string) error {
	state, err := LoadState(path)
	if err != nil {
		return err
	}
	if cleared := state.WithoutWait(); !reflect.DeepEqual(cleared, state) {
		return SaveState(path, cleared)
	}
	return nil
}

// randomShare is replaced in tests.
var randomShare = rand.Float64
