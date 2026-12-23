package http

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/backup"
	"github.com/payram/payram-updater/internal/config"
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
