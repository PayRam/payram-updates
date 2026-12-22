package autoupdate

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/payram/payram-updater/internal/atomicfile"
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
	// Sequence is the highest signed policy sequence seen.
	Sequence int64 `json:"sequence,omitempty"`
}

// StatePath is the state's file in the updater's state directory.
func StatePath(stateDir string) string {
	return filepath.Join(stateDir, "auto-update-state.json")
}

// LoadState reads the state; a missing or unreadable file is an empty state,
// with which the full wait starts again.
func LoadState(path string) State {
	var state State
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &state) != nil {
		return State{}
	}
	return state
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

// randomShare is replaced in tests.
var randomShare = rand.Float64
