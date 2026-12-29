package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/backup"
	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/dockerexec"
	"github.com/payram/payram-updater/internal/inspect"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
	"github.com/payram/payram-updater/internal/switchover"
)

// diskDocker writes a docker whose PayRam container has a bundled database.
// sizeAnswer is the shell command that answers the database size query.
func diskDocker(t *testing.T, sizeAnswer string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
case "$*" in
info*) exit 0 ;;
inspect*Config.Env*) echo '["POSTGRES_HOST=localhost","POSTGRES_DATABASE=payram","POSTGRES_USERNAME=payram"]' ;;
inspect*) echo running ;;
exec*pg_database_size*) ` + sizeAnswer + ` ;;
exec*) echo 1 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func diskServer(t *testing.T, docker, backupDir string) *Server {
	t.Helper()
	cfg := &config.Config{DockerBin: docker, Backup: config.BackupConfig{Dir: backupDir}}
	return &Server{
		config:              cfg,
		jobStore:            jobs.NewStore(t.TempDir()),
		containerBackupExec: backup.NewContainerBackupExecutor(docker, "pg_dump", backupDir, logger.StdLogger()),
	}
}

var measuredGB = regexp.MustCompile(`\d+\.\d\d GB (available|short)`)

// What stops an update, with which code, and what its log says: the disk check
// in /upgrade/inspect shares the numbers and must never change them.
func TestPreflightChecks_DiskLimitsCodesAndLogLines(t *testing.T) {
	const lowMessage = "There is not enough free disk space for the backup and the new image (free space with `docker image prune` for unused image layers, and check `df -h`)"
	dockerLine := "  ✓ Docker storage: # GB available (required: 4.00 GB)"
	if _, err := os.Stat("/var/lib/docker"); os.IsNotExist(err) {
		dockerLine = "  ✗ Docker storage: path does not exist (/var/lib/docker)"
	}
	backupDir := t.TempDir()
	missing := filepath.Join(backupDir, "missing")

	for _, tc := range []struct {
		name       string
		dir        string
		sizeAnswer string
		sizeLine   string
		backupLine string
		wantCode   string
	}{
		{"1.5 times the database", backupDir, "echo 2147483648",
			"Database size: 2.00 GB, requiring 3.00 GB backup space (1.5x for safety)",
			"  ✓ Backup directory: # GB available (required: 3.00 GB)", ""},
		{"at least 1 GB", backupDir, "echo 10485760",
			"Database size: 0.01 GB, requiring 1.00 GB backup space (1.5x for safety)",
			"  ✓ Backup directory: # GB available (required: 1.00 GB)", ""},
		{"2 GB when the size is not known", backupDir, "exit 1",
			"Warning: Unable to query database size, assuming 2.0 GB for backup space calculation",
			"  ✓ Backup directory: # GB available (required: 2.00 GB)", ""},
		{"2 GB when the size is zero", backupDir, "echo 0",
			"Warning: Unable to query database size, assuming 2.0 GB for backup space calculation",
			"  ✓ Backup directory: # GB available (required: 2.00 GB)", ""},
		{"not enough room", backupDir, "echo 1125899906842624",
			"Database size: 1048576.00 GB, requiring 1572864.00 GB backup space (1.5x for safety)",
			"  ✗ Backup directory: # GB available, need 1572864.00 GB (# GB short)", "DISK_SPACE_LOW"},
		{"no backup folder", missing, "echo 10485760",
			"Database size: 0.01 GB, requiring 1.00 GB backup space (1.5x for safety)",
			"  ✗ Backup directory: path does not exist (" + missing + ")", "DISK_SPACE_LOW"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := diskServer(t, diskDocker(t, tc.sizeAnswer), tc.dir)
			err := s.preflightChecks(context.Background(), nil, "payram")

			want := []string{
				"Pre-flight: Checking Docker daemon...",
				"Docker daemon is running",
				"Pre-flight: Querying database size...",
				tc.sizeLine,
				"Pre-flight: Checking disk space availability...",
				tc.backupLine,
				dockerLine,
				"  ✓ System root: # GB available (required: 0.50 GB)",
			}
			if tc.wantCode == "" {
				want = append(want, "Disk space checks passed")
			}
			logs, readErr := s.jobStore.ReadLogs()
			if readErr != nil {
				t.Fatal(readErr)
			}
			got := measuredGB.ReplaceAllString(strings.TrimRight(logs, "\n"), "# GB $1")
			if got != strings.Join(want, "\n") {
				t.Errorf("log:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
			}

			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			var step *switchover.StepError
			if !errors.As(err, &step) || step.Code != tc.wantCode || step.Message != lowMessage {
				t.Errorf("err = %#v, want %s with the usual message", err, tc.wantCode)
			}
		})
	}
}

func TestPreflightChecks_DockerDownComesFirst(t *testing.T) {
	s := diskServer(t, "false", t.TempDir())
	var step *switchover.StepError
	if err := s.preflightChecks(context.Background(), nil, "payram"); !errors.As(err, &step) || step.Code != "DOCKER_DAEMON_DOWN" {
		t.Fatalf("err = %v, want DOCKER_DAEMON_DOWN", err)
	}
}

// A database that takes 7 seconds to say its size gets the same answer from
// both, and one that never says it gets a guess that is called one.
func TestUpgradeInspect_ASlowDatabaseSizeIsReadByBoth(t *testing.T) {
	for name, tc := range map[string]struct {
		sizeAnswer  string
		wantRefused bool
		wantGuess   bool
	}{
		"after 7 seconds": {"sleep 7; echo 1125899906842624", true, false},
		"never":           {"exit 1", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := diskServer(t, diskDocker(t, tc.sizeAnswer), t.TempDir())
			s.config.TargetContainerName = "payram"
			refused := make(chan bool, 1)
			go func() { refused <- s.preflightChecks(context.Background(), nil, "payram") != nil }()
			result := inspect.NewInspector(s.jobStore, s.config.DockerBin, "payram", "http://127.0.0.1:1", "", "", false).
				WithDiskCheck(s.config.Backup.Dir, s.containerBackupExec.DatabaseSize).Run(context.Background())
			check := result.Checks["disk"]
			if got := <-refused; got != tc.wantRefused || (check.Status == "FAILED") != got {
				t.Errorf("pre-flight refused=%v, inspect says %+v", got, check)
			}
			if strings.Contains(check.Message, "is a guess") != tc.wantGuess {
				t.Errorf("inspect says %+v", check)
			}
		})
	}
}

// The check in /upgrade/inspect says FAILED exactly when the pre-flight
// refuses the update for its disk space.
func TestUpgradeInspect_DiskAgreesWithThePreflight(t *testing.T) {
	backupDir := t.TempDir()
	for name, tc := range map[string]struct {
		dir, sizeAnswer string
		wantRefused     bool
	}{
		"small database":   {backupDir, "echo 10485760", false},
		"size not known":   {backupDir, "exit 1", false},
		"huge database":    {backupDir, "echo 1125899906842624", true},
		"no backup folder": {filepath.Join(backupDir, "missing"), "echo 10485760", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := diskServer(t, diskDocker(t, tc.sizeAnswer), tc.dir)
			s.config.TargetContainerName = "payram"
			s.config.CoreBaseURL = "http://127.0.0.1:1"
			s.config.FetchTimeoutSeconds = 1
			s.config.RuntimeManifestURL = writeManifest(t, "payramapp/payram")
			s.config.PolicyURL = buildPolicyFile(t, "3.10.0", []string{"3.10.0"}, nil)
			s.dockerRunner = &dockerexec.Runner{DockerBin: s.config.DockerBin, Logger: logger.StdLogger()}

			refused := s.preflightChecks(context.Background(), nil, "payram") != nil
			w := httptest.NewRecorder()
			s.HandleUpgradeInspect()(w, httptest.NewRequest(http.MethodGet, "/upgrade/inspect", nil))
			var result inspect.InspectResult
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			check, ok := result.Checks["disk"]
			if !ok {
				t.Fatalf("no disk check: %s", w.Body)
			}
			if refused != tc.wantRefused || (check.Status == "FAILED") != refused {
				t.Errorf("pre-flight refused=%v, inspect says %+v", refused, check)
			}
			if result.OverallState == inspect.StateBroken {
				t.Errorf("state %s: %+v", result.OverallState, result.Issues)
			}
		})
	}
}
