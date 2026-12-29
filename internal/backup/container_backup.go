// Package backup provides database backup and restore functionality.
package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/dbexec"
	"github.com/payram/payram-updater/internal/diskspace"
)

// Failure codes in BackupResult.FailureCode. They match the recovery
// playbook entries.
const (
	FailureDockerDaemonDown  = "DOCKER_DAEMON_DOWN"
	FailureDockerError       = "DOCKER_ERROR"
	FailureContainerNotFound = "CONTAINER_NOT_FOUND"
	FailureInvalidDBConfig   = "INVALID_DB_CONFIG"
	FailureBackupFailed      = "BACKUP_FAILED"
	FailureBackupTimeout     = "BACKUP_TIMEOUT"
	FailureDiskSpaceLow      = "DISK_SPACE_LOW"
)

// readinessTimeout bounds CheckBackupReady.
const readinessTimeout = 2 * time.Minute

// ContainerBackupExecutor handles pg_dump backups with container-sourced credentials.
// It supports both local (inside container) and external database backups.
type ContainerBackupExecutor struct {
	DockerBin string
	PGDumpBin string // Used for external DB backups
	BackupDir string
	// BackupTimeout is how long a backup may go without writing anything
	// before it is given up. It is not a limit on the whole backup: a large
	// database takes as long as it needs.
	BackupTimeout   time.Duration
	Logger          Logger
	DockerInspector *DockerInspector
	// Runner runs pg_dump, pg_restore and psql; nil means dbexec.OSRunner.
	Runner dbexec.Runner
	// ContainerExec runs tar and test in the PayRam container for the keys
	// folder; nil means the updater's docker-exec runner (dockerexec.Runner).
	ContainerExec ContainerExecer
}

// NewContainerBackupExecutor creates a new ContainerBackupExecutor.
func NewContainerBackupExecutor(dockerBin, pgDumpBin, backupDir string, logger Logger) *ContainerBackupExecutor {
	if dockerBin == "" {
		dockerBin = "docker"
	}
	if pgDumpBin == "" {
		pgDumpBin = "pg_dump"
	}
	return &ContainerBackupExecutor{
		DockerBin:       dockerBin,
		PGDumpBin:       pgDumpBin,
		BackupDir:       backupDir,
		BackupTimeout:   60 * time.Second,
		Logger:          logger,
		DockerInspector: NewDockerInspector(dockerBin, nil),
		Runner:          dbexec.OSRunner{},
	}
}

// BackupResult contains the result of a backup operation.
type BackupResult struct {
	Success      bool
	Path         string
	Filename     string
	Size         int64
	FailureCode  string
	ErrorMessage string
	// Retryable is true only when the failure looks transient (the database
	// was starting up, a connection dropped, a lock was busy) and the same
	// backup may succeed if tried again. A timeout, a missing pg_dump, bad
	// database settings or credentials, and a full disk are never retryable:
	// retrying them only keeps PayRam stopped longer.
	Retryable bool
	DBConfig  *ContainerDBConfig // For metadata purposes
	// KeysPath is the archive of PayRam's keys folder written next to the
	// dump (KeysArchivePath), "" when the container has no keys folder
	// (v3.12 and older). KeysWarning is the text the dashboard's backup card
	// shows for it.
	KeysPath    string
	KeysSize    int64
	KeysWarning string
}

func failedBackup(code, message string, retryable bool) *BackupResult {
	return &BackupResult{Success: false, FailureCode: code, ErrorMessage: message, Retryable: retryable}
}

func (e *ContainerBackupExecutor) runner() dbexec.Runner {
	if e.Runner == nil {
		return dbexec.OSRunner{}
	}
	return e.Runner
}

// resolveDatabase reads the database settings from the PayRam container and
// picks the executor that reaches the database. It changes nothing.
func (e *ContainerBackupExecutor) resolveDatabase(ctx context.Context, containerName string) (dbexec.DBContext, dbexec.PGExecutor, *ContainerDBConfig, *BackupResult) {
	e.Logger.Printf("Checking Docker daemon...")
	if err := e.DockerInspector.CheckDaemon(ctx); err != nil {
		return dbexec.DBContext{}, nil, nil, failedBackup(FailureDockerDaemonDown,
			fmt.Sprintf("Docker daemon is not running: %s. Start Docker (sudo systemctl start docker) and retry.", dbexec.TruncateOutput([]byte(err.Error()))), false)
	}

	e.Logger.Printf("Checking container %s exists...", containerName)
	exists, err := e.DockerInspector.ContainerExists(ctx, containerName)
	if err != nil {
		return dbexec.DBContext{}, nil, nil, failedBackup(FailureDockerError, fmt.Sprintf("Failed to check container: %v", err), false)
	}
	if !exists {
		return dbexec.DBContext{}, nil, nil, failedBackup(FailureContainerNotFound,
			fmt.Sprintf("Container %s not found. Check TARGET_CONTAINER_NAME or start PayRam.", containerName), false)
	}

	e.Logger.Printf("Extracting database configuration from container...")
	dbConfig, err := e.DockerInspector.GetDBConfig(ctx, containerName)
	if err != nil {
		advice := "Check its POSTGRES_* environment variables."
		if dbConfig != nil && container.BundledDatabase(dbConfig.Host) {
			advice = "It uses PayRam's bundled database, which the updater finds through the container's POSTGRES_HOST, POSTGRES_DATABASE and POSTGRES_USERNAME (no password is needed on v3.14 and later: PayRam sets that login itself). The installer sets them: re-run it with --update to recreate the container."
		}
		return dbexec.DBContext{}, nil, nil, failedBackup(FailureInvalidDBConfig,
			fmt.Sprintf("Failed to get database config from container %s: %v. %s", containerName, err, advice), false)
	}
	e.Logger.Printf("Database config: host=%s, port=%s, database=%s, user=%s",
		dbConfig.Host, dbConfig.Port, dbConfig.Database, dbConfig.Username)

	db := dbexec.DBContext{
		Mode:       dbexec.DBModeExternal,
		CredSource: dbexec.CredFromRunningContainer,
		Creds: dbexec.DBCreds{
			Host:     dbConfig.Host,
			Port:     dbConfig.Port,
			Database: dbConfig.Database,
			Username: dbConfig.Username,
			Password: dbConfig.Password,
			SSLMode:  dbConfig.SSLMode,
		},
		AppContainer: containerName,
	}
	if container.BundledDatabase(dbConfig.Host) {
		db.Mode = dbexec.DBModeInContainer
		db.ContainerName = containerName
		docker := dbexec.NewDockerPGExecutor(e.runner(), e.Logger)
		docker.DockerBin = e.DockerBin
		return db, docker, dbConfig, nil
	}
	caFile, note := dbexec.ResolveHostSSLRootCert(ctx, e.DockerInspector.Executor, e.DockerBin, containerName, dbConfig.SSLMode)
	if note != "" {
		e.Logger.Printf("Warning: %s", note)
	}
	if caFile != "" {
		e.Logger.Printf("Database TLS: %s, CA certificate %s", dbConfig.SSLMode, caFile)
	}
	db.Creds.SSLRootCert = caFile
	host := dbexec.NewHostPGExecutor(e.runner(), e.Logger)
	host.UseToolsNextTo(e.PGDumpBin)
	return db, host, dbConfig, nil
}

// ResolveDatabase returns the database containerName's PayRam uses and the
// executor that reaches it, by the same rules as ExecuteBackup: a check or a
// restore made with it works on the database the backup came from. It
// changes nothing. The bundled database (Context.Mode in_container) can only
// be reached while the container runs.
func (e *ContainerBackupExecutor) ResolveDatabase(ctx context.Context, containerName string) (*ResolvedDatabase, error) {
	db, pgExec, _, failure := e.resolveDatabase(ctx, containerName)
	if failure != nil {
		return nil, errors.New(failure.ErrorMessage)
	}
	return &ResolvedDatabase{Context: db, Executor: pgExec}, nil
}

// DatabaseSize is the size in bytes of containerName's database, asked the way
// the backup reaches it (so with the same TLS mode and CA certificate).
func (e *ContainerBackupExecutor) DatabaseSize(ctx context.Context, containerName string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, diskspace.DatabaseSizeTimeout)
	defer cancel()
	target, err := e.ResolveDatabase(ctx, containerName)
	if err != nil {
		return 0, err
	}
	out, err := target.Executor.Query(ctx, target.Context, "SELECT pg_database_size(current_database())")
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// ExecuteBackup performs a database backup from the specified container.
// It automatically detects whether the database is local or external and
// uses the appropriate backup strategy.
//
// The backup is a custom-format (compressed) pg_dump, written to a .partial
// file with mode 0600, read back with pg_restore --list, synced to disk and
// only then renamed to payram-backup-<ts>-<from>-to-<to>.dump. On failure no
// file is left behind.
//
// Database credentials are extracted from the running container's environment
// variables (POSTGRES_HOST, POSTGRES_PORT, POSTGRES_DATABASE, POSTGRES_USERNAME,
// POSTGRES_PASSWORD, POSTGRES_SSLMODE).
//
// The backup is given up when it writes nothing for BackupTimeout.
func (e *ContainerBackupExecutor) ExecuteBackup(ctx context.Context, containerName string, meta BackupMeta) *BackupResult {
	dumpCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(e.BackupTimeout, func() { cancel(errBackupIdle) })
	defer idle.Stop()

	db, pgExec, dbConfig, failure := e.resolveDatabase(dumpCtx, containerName)
	if failure != nil {
		return failure
	}

	if err := SecureBackupDir(e.BackupDir, e.Logger); err != nil {
		return failedBackup(FailureBackupFailed, err.Error(), false)
	}

	filename := backupFilename(time.Now(), meta)
	backupPath := filepath.Join(e.BackupDir, filename)
	if db.Mode == dbexec.DBModeInContainer {
		e.Logger.Printf("Database is local - executing pg_dump inside container")
	} else {
		e.Logger.Printf("Database is external - executing pg_dump on host")
	}
	e.Logger.Printf("Creating backup: %s", backupPath)

	var written atomic.Int64
	started := time.Now()
	lastLog := started
	db.DumpProgress = func(bytes int64) {
		idle.Reset(e.BackupTimeout)
		written.Store(bytes)
		if time.Since(lastLog) >= progressLogInterval {
			lastLog = time.Now()
			e.Logger.Printf("Backup running: %.0f MB written", float64(bytes)/(1024*1024))
		}
	}
	err := pgExec.Dump(dumpCtx, db, backupPath, "dump")
	idle.Stop()
	if err != nil && errors.Is(context.Cause(dumpCtx), errBackupIdle) {
		e.endLeftoverDump(ctx, db, pgExec, started)
		return failedBackup(FailureBackupTimeout,
			fmt.Sprintf("The backup wrote nothing for %v (%.0f MB were written before that). The database is not answering, something keeps one of its tables locked, or a disk is too slow.", e.BackupTimeout, float64(written.Load())/(1024*1024)), false)
	}
	if err != nil {
		code, retryable := classifyBackupError(err)
		return failedBackup(code, fmt.Sprintf("pg_dump failed: %s", errorMessage(err)), retryable)
	}

	fileInfo, err := os.Stat(backupPath)
	if err != nil {
		return failedBackup(FailureBackupFailed, fmt.Sprintf("Backup file not created: %v", err), false)
	}

	// The keys folder is a second file, never part of the dump. A backup of a
	// database whose sealed secrets cannot be opened is not a backup, so a
	// failed keys archive fails the whole backup and removes the dump.
	keysCtx, cancelKeys := context.WithTimeout(ctx, e.BackupTimeout)
	defer cancelKeys()
	keys, err := e.keys().backUp(keysCtx, containerName, backupPath)
	if err != nil && !errors.Is(err, ErrNoKeysFolder) {
		os.Remove(backupPath)
		if errors.Is(keysCtx.Err(), context.DeadlineExceeded) {
			return failedBackup(FailureBackupTimeout, fmt.Sprintf("The keys folder could not be copied within %v.", e.BackupTimeout), false)
		}
		code, retryable := classifyBackupError(err)
		return failedBackup(code, fmt.Sprintf("The keys folder could not be backed up: %s", errorMessage(err)), retryable)
	}

	e.Logger.Printf("Backup completed successfully: %s (%.2f MB)", filename, float64(fileInfo.Size())/(1024*1024))

	result := &BackupResult{
		Success:  true,
		Path:     backupPath,
		Filename: filename,
		Size:     fileInfo.Size(),
		DBConfig: dbConfig,
	}
	if keys != nil {
		result.KeysPath, result.KeysSize, result.KeysWarning = keys.Path, keys.Size, KeysBackupWarning
	}
	return result
}

// errBackupIdle ends a backup that has written nothing for BackupTimeout.
var errBackupIdle = errors.New("the backup stopped making progress")

// How often a running backup logs its size, how often it is checked for a session
// that blocks it, and how long it waits for one before disconnecting it.
var (
	progressLogInterval  = 30 * time.Second
	blockedCheckInterval = 10 * time.Second
	blockedGrace         = time.Minute
)

// endLeftoverDump ends the database session of the pg_dump of a backup that started
// at started and was given up. Giving up stops only `docker exec`; inside the container
// pg_dump would live on and keep its locks on every table. A pg_dump that started
// before this backup is not ours and is left alone.
func (e *ContainerBackupExecutor) endLeftoverDump(ctx context.Context, db dbexec.DBContext, pgExec dbexec.PGExecutor, started time.Time) {
	if db.Mode != dbexec.DBModeInContainer {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, blockedCheckInterval)
	defer cancel()
	_, err := pgExec.Query(ctx, db, fmt.Sprintf(`WITH leftover AS MATERIALIZED (
	SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'pg_dump'
	AND backend_start >= to_timestamp(%d / 1000.0))
SELECT pg_terminate_backend(pid) FROM leftover`, started.UnixMilli()))
	if err != nil {
		e.Logger.Printf("Could not end the backup that was given up; its pg_dump may still run in the container: %s", errorMessage(err))
	}
}

// DisconnectBlockers watches PayRam's bundled database until stop is called, and
// disconnects every session that has kept the updater's pg_dump or psql waiting for
// a lock for longer than blockedGrace. PostgreSQL rolls back what such a session had
// not committed.
//
// Call it only while all of PayRam's programs are stopped: a session that holds a lock then
// is a leftover. With PayRam running it could be a migration. A database outside the
// container is left alone, since other programs may use it.
func (e *ContainerBackupExecutor) DisconnectBlockers(ctx context.Context, containerName string) (stop func()) {
	target, err := e.ResolveDatabase(ctx, containerName)
	if err != nil || target.Context.Mode != dbexec.DBModeInContainer {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	// The blockers are settled first (MATERIALIZED) and pg_terminate_backend is
	// called on those rows only. As a WHERE condition it could be evaluated before
	// the others, for every session of the database.
	query := fmt.Sprintf(`WITH blocker AS MATERIALIZED (
	SELECT DISTINCT unnest(pg_blocking_pids(waiting.pid)) AS pid FROM pg_stat_activity waiting
	WHERE waiting.datname = current_database() AND waiting.application_name IN ('pg_dump', 'psql')
	AND waiting.wait_event_type = 'Lock' AND now() - waiting.query_start > interval '%d milliseconds')
SELECT 'pid ' || pid || ' (' || COALESCE(NULLIF(application_name, ''), 'unnamed') || ', ' || COALESCE(state, 'unknown') || ')'
	|| CASE WHEN pg_terminate_backend(pid) THEN '' ELSE ', which PostgreSQL did not disconnect' END
FROM blocker JOIN pg_stat_activity USING (pid)`, blockedGrace.Milliseconds())
	go func() {
		defer close(done)
		ticker := time.NewTicker(blockedCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			queryCtx, cancelQuery := context.WithTimeout(ctx, blockedCheckInterval)
			out, err := target.Executor.Query(queryCtx, target.Context, query)
			cancelQuery()
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				e.Logger.Printf("Could not check for sessions that block the backup, or disconnect them: %s", errorMessage(err))
			case strings.TrimSpace(out) != "":
				e.Logger.Printf("Disconnecting what blocked the backup for over %v: %s", blockedGrace, strings.Join(strings.Fields(out), " "))
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// keys copies PayRam's keys folder out of (and back into) the container.
func (e *ContainerBackupExecutor) keys() keysArchiver {
	exec := e.ContainerExec
	if exec == nil {
		exec = defaultContainerExec(e.DockerBin, e.Logger)
	}
	return keysArchiver{exec: exec, inspector: e.DockerInspector, logger: e.Logger}
}

// CheckBackupReady confirms, before anything is stopped, that a backup of
// containerName's database can be taken: Docker answers, the container exists
// and is running, its database settings are readable, pg_dump, pg_restore and
// psql exist where they will run (inside the container for the bundled
// database, on the host for an external one), SELECT 1 succeeds and the
// backup directory is writable. It is read-only. The error says what to fix.
func (e *ContainerBackupExecutor) CheckBackupReady(ctx context.Context, containerName string) error {
	ctx, cancel := context.WithTimeout(ctx, readinessTimeout)
	defer cancel()

	db, pgExec, _, failure := e.resolveDatabase(ctx, containerName)
	if failure != nil {
		return errors.New(failure.ErrorMessage)
	}

	running, err := e.DockerInspector.ContainerRunning(ctx, containerName)
	if err != nil {
		return fmt.Errorf("could not check whether container %s is running: %v", containerName, err)
	}
	if !running {
		return fmt.Errorf("container %s is not running, so its database cannot be backed up. Start PayRam (docker start %s) and retry", containerName, containerName)
	}

	if err := pgExec.CheckTools(ctx, db); err != nil {
		return errors.New(errorMessage(err))
	}

	if err := pgExec.Ping(ctx, db); err != nil {
		return fmt.Errorf("the database did not answer SELECT 1 as user %s: %s. %s",
			db.Creds.Username, errorMessage(err), container.DatabaseLoginAdvice(db.Creds.Host, containerName))
	}

	if err := checkDirWritable(e.BackupDir); err != nil {
		return err
	}
	return nil
}

// checkDirWritable checks that dir, or the nearest directory above it that
// exists (where it would be created), is writable. It creates nothing.
func checkDirWritable(dir string) error {
	if dir == "" {
		return fmt.Errorf("the backup directory is not configured (BACKUP_DIR)")
	}
	path, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("backup directory %s: %v", dir, err)
	}
	for {
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("backup directory %s: %s is not a directory", dir, path)
			}
			if err := syscall.Access(path, 0x2 /* W_OK */); err != nil {
				return fmt.Errorf("backup directory %s is not writable (%s: %v); fix its ownership or permissions", dir, path, err)
			}
			return nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return fmt.Errorf("backup directory %s: no existing parent directory", dir)
		}
		path = parent
	}
}

// errorMessage is an error's text without a dbexec code prefix.
func errorMessage(err error) string {
	var dbErr *dbexec.DBError
	if errors.As(err, &dbErr) {
		return dbErr.Message
	}
	return err.Error()
}

// classifyBackupError maps a failed dump to a failure code and whether
// trying again can help.
func classifyBackupError(err error) (code string, retryable bool) {
	var dbErr *dbexec.DBError
	if errors.As(err, &dbErr) && dbErr.Code == dbexec.ErrCodeToolMissing {
		return FailureBackupFailed, false
	}
	text := strings.ToLower(err.Error())
	containsAny := func(needles ...string) bool {
		for _, n := range needles {
			if strings.Contains(text, n) {
				return true
			}
		}
		return false
	}
	switch {
	case errors.Is(err, syscall.ENOSPC) || containsAny("no space left on device", "disk quota exceeded"):
		return FailureDiskSpaceLow, false
	case containsAny("password authentication failed", "authentication failed", "no pg_hba.conf entry",
		"permission denied", "does not exist", "invalid port"):
		return FailureInvalidDBConfig, false
	case containsAny("connection refused", "could not connect", "the database system is starting up",
		"the database system is in recovery mode", "the database system is shutting down",
		"server closed the connection unexpectedly", "terminating connection", "connection reset",
		"deadlock detected", "could not obtain lock", "lock timeout", "could not serialize access",
		"too many clients", "too many connections", "is restarting"):
		return FailureBackupFailed, true
	}
	return FailureBackupFailed, false
}

// CheckDockerDaemon is a standalone function to verify the Docker daemon is running.
// This can be used as a pre-flight check before any upgrade/backup/recovery operations.
func CheckDockerDaemon(ctx context.Context, dockerBin string) error {
	if dockerBin == "" {
		dockerBin = "docker"
	}
	inspector := NewDockerInspector(dockerBin, nil)
	return inspector.CheckDaemon(ctx)
}
