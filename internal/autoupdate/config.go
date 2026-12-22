package autoupdate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/payram/payram-updater/internal/atomicfile"
)

// Settings stores auto update configuration.
type Settings struct {
	// AutoUpdateEnabled: the merchant wants releases to install by themselves.
	AutoUpdateEnabled bool
	// AutoUpdateIntervalHours is read by updaters up to v0.4.1 only. Newer
	// ones check every hour (see Decide).
	AutoUpdateIntervalHours int
	Initialized             bool
}

// settingsFile is the file's form. Updaters up to v0.4.1 read autoUpdateEnabled
// and would install at first sight, unsigned: it is always written false, so
// going back to one of them never does that. The setting is automaticUpdates.
type settingsFile struct {
	AutomaticUpdates        *bool `json:"automaticUpdates,omitempty"`
	AutoUpdateEnabled       bool  `json:"autoUpdateEnabled"`
	AutoUpdateIntervalHours int   `json:"autoUpdateIntervalHours"`
	Initialized             bool  `json:"initialized"`
}

// legacyIntervalHours is what AutoUpdateIntervalHours says when nobody set it.
const legacyIntervalHours = 24

// DefaultStateDir is the default location for updater state.
const DefaultStateDir = "/var/lib/payram-updater"

// SettingsFile is the settings' file name in the state directory.
const SettingsFile = "updater-config.json"

// DefaultPath returns the default path for auto update configuration.
// Uses STATE_DIR env var if set, otherwise falls back to /var/lib/payram.
func DefaultPath() (string, error) {
	stateDir := os.Getenv("STATE_DIR")
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	return filepath.Join(stateDir, SettingsFile), nil
}

// Load reads settings from the provided path.
func Load(path string) (*Settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var file settingsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("failed to parse auto update config: %w", err)
	}
	settings := &Settings{
		// A file from an older updater: whoever turned it on there keeps it.
		AutoUpdateEnabled:       file.AutoUpdateEnabled,
		AutoUpdateIntervalHours: file.AutoUpdateIntervalHours,
		Initialized:             file.Initialized,
	}
	if file.AutomaticUpdates != nil {
		settings.AutoUpdateEnabled = *file.AutomaticUpdates
	}
	return settings, nil
}

// Save writes settings to the provided path.
// Creates parent directories if they don't exist.
func Save(path string, settings *Settings) error {
	if settings.AutoUpdateIntervalHours < 1 {
		settings.AutoUpdateIntervalHours = legacyIntervalHours
	}

	// Ensure parent directory exists (the state directory: root only)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	data, err := json.MarshalIndent(settingsFile{
		AutomaticUpdates:        &settings.AutoUpdateEnabled,
		AutoUpdateIntervalHours: settings.AutoUpdateIntervalHours,
		Initialized:             settings.Initialized,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode auto update config: %w", err)
	}
	data = append(data, '\n')

	if err := atomicfile.Write(path, data, 0600); err != nil {
		return fmt.Errorf("failed to write auto update config: %w", err)
	}

	return nil
}
