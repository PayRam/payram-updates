package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// BackupConfig holds configuration for database backups.
// Backups are always enabled.
type BackupConfig struct {
	Dir        string
	Retention  int
	PGHost     string
	PGPort     int
	PGDB       string
	PGUser     string
	PGPassword string
}

const (
	// DefaultAutoUpdateEnabled controls the default auto-update setting.
	// Change this constant to flip the default behavior globally.
	DefaultAutoUpdateEnabled = false
	// DefaultAutoUpdateIntervalHours is the default check interval in hours.
	DefaultAutoUpdateIntervalHours = 24
)

// Config holds all configuration for the payram-updater service.
// STATELESS DESIGN: This updater does not persist runtime configuration.
// Container runtime details (ports, env vars, mounts, networks) are discovered
// via Docker inspection and overlaid with manifest settings. Only job state,
// logs, and backups are persisted.
// updaterVersion is the release of the running binary, set once by main
// (SetUpdaterVersion) before any configuration is loaded.
var updaterVersion string

// SetUpdaterVersion records which release this binary is, so Load can put it
// in Config.UpdaterVersion. "dev" is a local build.
func SetUpdaterVersion(version string) { updaterVersion = version }

type Config struct {
	// UpdaterVersion is this updater's release ("dev" for a local build); the
	// policy's stop points that name a minimum updater are compared with it.
	UpdaterVersion            string
	Port                      int
	PolicyURL                 string
	RuntimeManifestURL        string
	FetchTimeoutSeconds       int
	StateDir                  string // For job state persistence only
	CoreBaseURL               string
	ExecutionMode             string
	DockerBin                 string
	TargetContainerName       string // Optional: overrides manifest container_name
	ImageRepoOverride         string // Optional: for testing with different image repos (e.g., payram-dummy)
	DebugVersionMode          bool   // When true, allows arbitrary version names and uses release list ordering
	AutoUpdateEnabled         bool
	AutoUpdateInterval        int // Hours
	BackupTimeoutSeconds      int // How long a pre-upgrade backup may write nothing (default 600s)
	HealthCheckTimeoutSeconds int // How long a new version gets to answer its health check (default 600s; it migrates first)
	SupervisorExclude         []string
	SupervisorInclude         []string
	Backup                    BackupConfig

	// SelfUpdateReleaseURL is where a self-update downloads releases from
	// (<url>/<tag>/<asset>); empty is GitHub. Testing only: a release from
	// anywhere must still be signed with the built-in key.
	SelfUpdateReleaseURL string
}

// Load reads configuration with the following precedence order:
//  1. OS environment variables (highest priority)
//  2. .env file in current working directory (if present)
//  3. /etc/payram/updater.env (if present)
//  4. Default values (lowest priority)
//
// Required fields are validated.
func Load() (*Config, error) {
	// Load config files in reverse precedence order (lowest to highest priority)
	// so that higher priority sources can override lower priority ones.

	// Try to load from /etc/payram/updater.env if it exists (lowest priority file)
	etcEnvFilePath := "/etc/payram/updater.env"
	if _, err := os.Stat(etcEnvFilePath); err == nil {
		if err := loadEnvFile(etcEnvFilePath); err != nil {
			return nil, fmt.Errorf("failed to load env file: %w", err)
		}
	}

	// Try to load from .env in current working directory if it exists (higher priority)
	cwdEnvFilePath := ".env"
	if _, err := os.Stat(cwdEnvFilePath); err == nil {
		if err := loadEnvFile(cwdEnvFilePath); err != nil {
			return nil, fmt.Errorf("failed to load .env file: %w", err)
		}
	}

	// Build config from environment variables (OS env vars have highest priority).
	// EXECUTION_MODE defaults to execute, what every install runs; dry-run is a
	// testing mode that must be asked for (a missing key used to make dashboard
	// updates silently do nothing).
	cfg := &Config{
		UpdaterVersion:            updaterVersion,
		Port:                      getEnvInt("UPDATER_PORT", 2567),
		PolicyURL:                 os.Getenv("POLICY_URL"),
		RuntimeManifestURL:        os.Getenv("RUNTIME_MANIFEST_URL"),
		FetchTimeoutSeconds:       getEnvInt("FETCH_TIMEOUT_SECONDS", 10),
		StateDir:                  getEnvString("STATE_DIR", "/var/lib/payram-updater"),
		CoreBaseURL:               strings.TrimRight(os.Getenv("CORE_BASE_URL"), "/"), // Optional: discovered per job when empty
		ExecutionMode:             getEnvString("EXECUTION_MODE", "execute"),
		DockerBin:                 getEnvString("DOCKER_BIN", "docker"),
		TargetContainerName:       os.Getenv("TARGET_CONTAINER_NAME"), // Optional: no default
		ImageRepoOverride:         os.Getenv("IMAGE_REPO_OVERRIDE"),   // Optional: for testing (e.g., "payram-dummy")
		SelfUpdateReleaseURL:      strings.TrimRight(os.Getenv("SELF_UPDATE_RELEASE_URL"), "/"),
		DebugVersionMode:          getEnvString("DEBUG_VERSION_MODE", "") == "true",
		AutoUpdateEnabled:         DefaultAutoUpdateEnabled,
		AutoUpdateInterval:        DefaultAutoUpdateIntervalHours,
		BackupTimeoutSeconds:      getEnvPositiveInt("BACKUP_TIMEOUT_SECONDS", 600),
		HealthCheckTimeoutSeconds: getEnvInt("HEALTH_CHECK_TIMEOUT_SECONDS", 600),
		SupervisorExclude:         parseCSV(getEnvString("SUPERVISOR_EXCLUDE", "postgres,postgresql")),
		SupervisorInclude:         parseCSV(os.Getenv("SUPERVISOR_INCLUDE")),
		Backup: BackupConfig{
			Dir:        getEnvString("BACKUP_DIR", "/var/lib/payram/backups"),
			Retention:  getEnvInt("BACKUP_RETENTION", 10),
			PGHost:     getEnvString("PG_HOST", "127.0.0.1"),
			PGPort:     getEnvInt("PG_PORT", 5432),
			PGDB:       getEnvString("PG_DB", "payram"),
			PGUser:     getEnvString("PG_USER", "payram"),
			PGPassword: getEnvString("PG_PASSWORD", ""),
		},
	}

	// Validate required fields
	if cfg.PolicyURL == "" {
		return nil, fmt.Errorf("POLICY_URL is required")
	}
	if cfg.RuntimeManifestURL == "" {
		return nil, fmt.Errorf("RUNTIME_MANIFEST_URL is required")
	}

	// Validate EXECUTION_MODE
	if cfg.ExecutionMode != "dry-run" && cfg.ExecutionMode != "execute" {
		return nil, fmt.Errorf("EXECUTION_MODE must be 'dry-run' or 'execute', got '%s'", cfg.ExecutionMode)
	}

	if cfg.CoreBaseURL != "" && !strings.HasPrefix(cfg.CoreBaseURL, "http://") && !strings.HasPrefix(cfg.CoreBaseURL, "https://") {
		return nil, fmt.Errorf("CORE_BASE_URL must start with http:// or https://, got '%s'", cfg.CoreBaseURL)
	}

	if cfg.AutoUpdateEnabled && cfg.AutoUpdateInterval < 1 {
		return nil, fmt.Errorf("AUTO_UPDATE_INTERVAL_HOURS must be at least 1 when auto update is enabled, got %d", cfg.AutoUpdateInterval)
	}

	return cfg, nil
}

// getEnvString returns the environment variable value or a default.
func getEnvString(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// getEnvInt returns the environment variable as an integer or a default.
func getEnvInt(key string, defaultValue int) int {
	valueStr := os.Getenv(key)
	if valueStr == "" {
		return defaultValue
	}
	value, err := strconv.Atoi(valueStr)
	if err != nil {
		return defaultValue
	}
	return value
}

// getEnvPositiveInt is getEnvInt for a setting where 0 or less makes no sense.
func getEnvPositiveInt(key string, defaultValue int) int {
	if value := getEnvInt(key, defaultValue); value > 0 {
		return value
	}
	return defaultValue
}

func parseCSV(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}
