package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/dbexec"
)

// dockerAnswers plays the docker CLI for DockerInspector: daemon up, the
// container exists, its environment names dbHost, and it runs when running.
func dockerAnswers(dbHost string, running bool, daemonUp bool) *mockExecutor {
	return dockerAnswersWithMounts(dbHost, "", running, daemonUp, "[]")
}

// dockerAnswersWithMounts is dockerAnswers for a container with these mounts
// (docker inspect's Mounts JSON).
func dockerAnswersWithMounts(dbHost, sslMode string, running bool, daemonUp bool, mountsJSON string) *mockExecutor {
	return &mockExecutor{executeFunc: func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		joined := strings.Join(args, " ")
		envJSON := `["POSTGRES_HOST=` + dbHost + `","POSTGRES_PORT=5432","POSTGRES_DATABASE=payram","POSTGRES_USERNAME=payram","POSTGRES_PASSWORD=s3cret-pw","POSTGRES_SSLMODE=` + sslMode + `","PAYRAM_DATA_DIR=/root/payram"]`
		switch {
		case args[0] == "info":
			if !daemonUp {
				return []byte("Cannot connect to the Docker daemon at unix:///var/run/docker.sock"), &mockError{msg: "exit status 1"}
			}
			return []byte("ok"), nil
		case strings.Contains(joined, "{{json .Mounts}}"):
			return []byte(envJSON + "\n" + mountsJSON), nil
		case strings.Contains(joined, "{{json .Config.Env}}"):
			return []byte(envJSON), nil
		case strings.Contains(joined, "{{.State.Running}}"):
			if running {
				return []byte("true\n"), nil
			}
			return []byte("false\n"), nil
		case args[0] == "inspect":
			return []byte("[{}]"), nil
		}
		return nil, nil
	}}
}

func newTestContainerBackupExecutor(t *testing.T, docker *mockExecutor, runner dbexec.Runner) *ContainerBackupExecutor {
	t.Helper()
	e := NewContainerBackupExecutor("docker", "pg_dump", filepath.Join(t.TempDir(), "backups"), &mockLogger{})
	e.DockerInspector = NewDockerInspector("docker", docker)
	e.Runner = runner
	if execer, ok := runner.(ContainerExecer); ok {
		e.ContainerExec = execer
	}
	return e
}

func TestExecuteBackup_BundledDBWritesCompressedVerifiedPrivateDump(t *testing.T) {
	runner := &fakeRunner{handle: postgresTools(nil)}
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "1.7.0", TargetVersion: "1.8.0"})
	if !result.Success {
		t.Fatalf("backup failed: %s %s", result.FailureCode, result.ErrorMessage)
	}
	if !strings.HasSuffix(result.Filename, "-1.7.0-to-1.8.0.dump") {
		t.Errorf("filename = %s, want a custom-format .dump", result.Filename)
	}
	info, err := os.Stat(result.Path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("backup missing or not 0600: %v", err)
	}
	if dirInfo, _ := os.Stat(e.BackupDir); dirInfo.Mode().Perm() != 0700 {
		t.Errorf("backup dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}

	dump := runner.callsOf("pg_dump")[0].Cmd
	if dump.Name != "docker" || !cmdHasArg(dump, "-Fc") || !cmdHasArg(dump, "payram") {
		t.Errorf("expected docker exec pg_dump -Fc, got %s %v", dump.Name, dump.Args)
	}
	// The bundled database is reached as the container's postgres user over
	// its local socket: no password is passed at all (v3.14 has none to pass).
	if !cmdHasArg(dump, "-u") || !cmdHasArg(dump, "postgres") || cmdHasArg(dump, "PGPASSWORD") || cmdHasEnv(dump, "PGPASSWORD=s3cret-pw") {
		t.Errorf("a bundled dump must run as the postgres user without a password: %v", dump.Args)
	}
	if len(runner.callsOf("pg_restore --list")) != 1 {
		t.Errorf("the backup must be verified with pg_restore --list: %v", runner.steps())
	}
	runner.assertNoSecretInArgs(t, "s3cret-pw")
}

// A container whose PostgreSQL refuses the postgres OS user on the local
// socket is still backed up the way every release before v3.14 was.
func TestExecuteBackup_BundledDBFallsBackToThePasswordLogin(t *testing.T) {
	runner := &fakeRunner{handle: postgresTools(func(step string, cmd dbexec.Command, stdin []byte, stdout io.Writer) (bool, []byte, error) {
		if cmdHasArg(cmd, "-u") {
			return true, []byte(`psql: error: FATAL:  Peer authentication failed for user "postgres"`), &mockError{msg: "exit status 2"}
		}
		return false, nil, nil
	})}
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.12.0", TargetVersion: "3.14.0"})
	if !result.Success {
		t.Fatalf("backup failed: %s %s", result.FailureCode, result.ErrorMessage)
	}
	dump := runner.callsOf("pg_dump")[0].Cmd
	if cmdHasArg(dump, "-u") || !cmdHasArg(dump, "PGPASSWORD") || !cmdHasEnv(dump, "PGPASSWORD=s3cret-pw") {
		t.Errorf("expected the old password login: %v", dump.Args)
	}
	runner.assertNoSecretInArgs(t, "s3cret-pw")
}

func TestExecuteBackup_ExternalDBUsesHostTools(t *testing.T) {
	runner := &fakeRunner{handle: postgresTools(nil)}
	e := newTestContainerBackupExecutor(t, dockerAnswers("db.example.com", true, true), runner)
	e.PGDumpBin = "/usr/lib/postgresql/17/bin/pg_dump"

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "1.7.0", TargetVersion: "1.8.0"})
	if !result.Success {
		t.Fatalf("backup failed: %s", result.ErrorMessage)
	}
	if got := runner.callsOf("pg_dump")[0].Cmd.Name; got != "/usr/lib/postgresql/17/bin/pg_dump" {
		t.Errorf("pg_dump = %s", got)
	}
	if got := runner.callsOf("pg_restore --list")[0].Cmd.Name; got != "/usr/lib/postgresql/17/bin/pg_restore" {
		t.Errorf("pg_restore = %s", got)
	}
}

func TestExecuteBackup_RetryableOnlyForTransientFailures(t *testing.T) {
	cases := []struct {
		name      string
		stderr    string
		code      string
		retryable bool
	}{
		{"missing pg_dump", `OCI runtime exec failed: exec: "pg_dump": executable file not found in $PATH`, FailureBackupFailed, false},
		{"wrong password", `pg_dump: error: connection to server at "localhost" failed: FATAL:  password authentication failed for user "payram"`, FailureInvalidDBConfig, false},
		{"disk full", `pg_dump: error: could not write to output file: No space left on device`, FailureDiskSpaceLow, false},
		{"starting up", `pg_dump: error: connection to server at "localhost" failed: FATAL:  the database system is starting up`, FailureBackupFailed, true},
		{"refused", `pg_dump: error: connection to server at "localhost" (127.0.0.1), port 5432 failed: Connection refused`, FailureBackupFailed, true},
		{"unknown", `pg_dump: error: query failed: something odd`, FailureBackupFailed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{handle: func(cmd dbexec.Command, stdin []byte, stdout io.Writer) ([]byte, error) {
				return []byte(tc.stderr), &mockError{msg: "exit status 1"}
			}}
			e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)
			result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "1.7.0", TargetVersion: "1.8.0"})
			if result.Success {
				t.Fatal("expected failure")
			}
			if result.FailureCode != tc.code || result.Retryable != tc.retryable {
				t.Errorf("got code=%s retryable=%v, want %s/%v (%s)", result.FailureCode, result.Retryable, tc.code, tc.retryable, result.ErrorMessage)
			}
			entries, _ := os.ReadDir(e.BackupDir)
			if len(entries) != 0 {
				t.Errorf("a failed backup must leave nothing, found %d files", len(entries))
			}
		})
	}
}

// blockingRunner never finishes a command before its context ends.
type blockingRunner struct{}

func (blockingRunner) Run(ctx context.Context, cmd dbexec.Command, stdin io.Reader, stdout io.Writer) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestExecuteBackup_TimeoutIsNotRetryable(t *testing.T) {
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), blockingRunner{})
	e.BackupTimeout = 50 * time.Millisecond

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "1.7.0", TargetVersion: "1.8.0"})
	if result.Success || result.FailureCode != FailureBackupTimeout || result.Retryable {
		t.Fatalf("got success=%v code=%s retryable=%v", result.Success, result.FailureCode, result.Retryable)
	}
	entries, _ := os.ReadDir(e.BackupDir)
	if len(entries) != 0 {
		t.Errorf("a timed-out backup must leave nothing, found %d files", len(entries))
	}
}

// slowRunner answers pg_dump with one chunk per interval: longer in total than
// BackupTimeout, never silent for that long. Everything else goes to inner.
type slowRunner struct {
	inner    dbexec.Runner
	chunks   int
	interval time.Duration
}

func (r slowRunner) Run(ctx context.Context, cmd dbexec.Command, stdin io.Reader, stdout io.Writer) ([]byte, error) {
	if stepOf(cmd) != "pg_dump" {
		return r.inner.Run(ctx, cmd, stdin, stdout)
	}
	for i := 0; i < r.chunks; i++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(r.interval):
		}
		if _, err := stdout.Write([]byte("PGDMP chunk")); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// Reported 2026-12-17: a merchant's update failed because the whole backup had 10
// minutes. A large database takes longer than that without anything being wrong.
func TestExecuteBackup_ALongBackupThatKeepsWritingIsNotStopped(t *testing.T) {
	runner := slowRunner{inner: &fakeRunner{}, chunks: 8, interval: 100 * time.Millisecond}
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)
	e.BackupTimeout = 400 * time.Millisecond

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "1.7.0", TargetVersion: "1.8.0"})
	if !result.Success {
		t.Fatalf("a backup that kept writing was stopped: %s %s", result.FailureCode, result.ErrorMessage)
	}
}

// lateRunner finishes pg_dump just after the backup was given up.
type lateRunner struct{ inner dbexec.Runner }

func (r lateRunner) Run(ctx context.Context, cmd dbexec.Command, stdin io.Reader, stdout io.Writer) ([]byte, error) {
	if stepOf(cmd) == "pg_dump" {
		<-ctx.Done()
		stdout.Write([]byte("PGDMP"))
		return nil, nil
	}
	return r.inner.Run(ctx, cmd, stdin, stdout)
}

func TestExecuteBackup_AFinishedBackupIsKeptEvenAtTheLimit(t *testing.T) {
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), lateRunner{inner: &fakeRunner{}})
	e.BackupTimeout = 100 * time.Millisecond
	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{})
	if !result.Success {
		t.Fatalf("a finished, verified backup was thrown away: %s %s", result.FailureCode, result.ErrorMessage)
	}
	if _, err := os.Stat(result.Path); err != nil {
		t.Error(err)
	}
}

func TestDisconnectBlockers_OnlyTheBundledDatabase(t *testing.T) {
	oldInterval := blockedCheckInterval
	blockedCheckInterval = 10 * time.Millisecond
	defer func() { blockedCheckInterval = oldInterval }()

	for host, want := range map[string]bool{"localhost": true, "db.example.com": false} {
		runner := &fakeRunner{}
		e := newTestContainerBackupExecutor(t, dockerAnswers(host, true, true), runner)
		stop := e.DisconnectBlockers(context.Background(), "payram")
		time.Sleep(100 * time.Millisecond)
		stop()
		checks := func() (n int) {
			runner.mu.Lock()
			defer runner.mu.Unlock()
			for _, c := range runner.calls {
				if strings.Contains(strings.Join(c.Cmd.Args, " "), "pg_terminate_backend") {
					n++
				}
			}
			return n
		}
		during := checks()
		if (during > 0) != want {
			t.Errorf("%s: checked for blocking sessions %d times, want any: %v", host, during, want)
		}
		time.Sleep(50 * time.Millisecond)
		if after := checks(); after != during {
			t.Errorf("%s: the check went on after it was stopped", host)
		}
	}
}

func TestExecuteBackup_DaemonDownIsNotRetryable(t *testing.T) {
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, false), &fakeRunner{})
	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{})
	if result.Success || result.FailureCode != FailureDockerDaemonDown || result.Retryable {
		t.Fatalf("got %+v", result)
	}
}

func TestCheckBackupReady_HealthySetupChangesNothing(t *testing.T) {
	runner := &fakeRunner{handle: postgresTools(nil)}
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)

	if err := e.CheckBackupReady(context.Background(), "payram"); err != nil {
		t.Fatalf("CheckBackupReady: %v", err)
	}
	for _, step := range runner.steps() {
		switch step {
		case "pg_dump --version", "pg_restore --version", "psql --version", "psql ping":
		default:
			t.Errorf("readiness may only ask for versions and SELECT 1, ran %q", step)
		}
	}
	if len(runner.callsOf("psql ping")) < 1 {
		t.Errorf("expected a SELECT 1, got %v", runner.steps())
	}
	if _, err := os.Stat(e.BackupDir); !os.IsNotExist(err) {
		t.Error("the readiness check must not create the backup directory")
	}
	runner.assertNoSecretInArgs(t, "s3cret-pw")
}

func TestCheckBackupReady_ExplainsWhatToFix(t *testing.T) {
	missingDump := func(step string, cmd dbexec.Command, stdin []byte, stdout io.Writer) (bool, []byte, error) {
		if step == "pg_dump --version" {
			return true, []byte(`exec: "pg_dump": executable file not found in $PATH`), &mockError{msg: "exit status 127"}
		}
		return false, nil, nil
	}
	badPassword := func(step string, cmd dbexec.Command, stdin []byte, stdout io.Writer) (bool, []byte, error) {
		if step == "psql ping" {
			return true, []byte(`psql: error: FATAL:  password authentication failed for user "payram"`), &mockError{msg: "exit status 2"}
		}
		return false, nil, nil
	}
	cases := []struct {
		name     string
		docker   *mockExecutor
		override func(string, dbexec.Command, []byte, io.Writer) (bool, []byte, error)
		want     string
	}{
		{"daemon down", dockerAnswers("localhost", true, false), nil, "Start Docker"},
		{"container stopped", dockerAnswers("localhost", false, true), nil, "is not running"},
		{"pg_dump missing", dockerAnswers("localhost", true, true), missingDump, "pg_dump is not installed inside container payram"},
		{"bad password", dockerAnswers("localhost", true, true), badPassword, "did not answer SELECT 1 as user payram"},
		{"bundled login fails", dockerAnswers("localhost", true, true), badPassword, "PayRam sets its login itself (keys/db.password)"},
		{"bundled login fails, host in capitals", dockerAnswers("LocalHost", true, true), badPassword, "docker logs payram"},
		{"external login fails", dockerAnswers("db.example.com", true, true), badPassword, "the container's POSTGRES_* settings are right"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestContainerBackupExecutor(t, tc.docker, &fakeRunner{handle: postgresTools(tc.override)})
			err := e.CheckBackupReady(context.Background(), "payram")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

// A bundled database is never sent to check POSTGRES_PASSWORD: since v3.14
// PayRam sets that login itself. (In QA on 2026-12-11, before core 3.14.0
// shipped its pg_client_login wrapper, a released updater sent the user to
// POSTGRES_* and stopped with BACKUP_FAILED; with the wrapper, released
// updaters back up 3.14.0.) An external database still is.
func TestCheckBackupReady_BundledDatabaseIsNotSentToPOSTGRES(t *testing.T) {
	badLogin := func(step string, cmd dbexec.Command, stdin []byte, stdout io.Writer) (bool, []byte, error) {
		if step == "psql ping" {
			return true, []byte(`psql: error: FATAL:  password authentication failed for user "payram"`), &mockError{msg: "exit status 2"}
		}
		return false, nil, nil
	}
	e := newTestContainerBackupExecutor(t, dockerAnswers("127.0.0.1", true, true), &fakeRunner{handle: postgresTools(badLogin)})
	err := e.CheckBackupReady(context.Background(), "payram")
	if err == nil {
		t.Fatal("expected a failure")
	}
	if strings.Contains(err.Error(), "POSTGRES_* settings are right") {
		t.Errorf("a bundled database must not be sent to POSTGRES_*: %v", err)
	}
}

// When the container's database settings are incomplete, the advice depends
// on where the database is: the bundled one needs the installer's settings
// back (and no password), an external one needs its POSTGRES_* fixed.
func TestExecuteBackup_IncompleteSettingsAdviceFollowsTheDatabase(t *testing.T) {
	withEnv := func(env string) *mockExecutor {
		return &mockExecutor{executeFunc: func(ctx context.Context, name string, args []string, _ []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "info":
				return []byte("ok"), nil
			case strings.Contains(joined, "{{json .Config.Env}}"):
				return []byte(env), nil
			case strings.Contains(joined, "{{.State.Running}}"):
				return []byte("true\n"), nil
			case args[0] == "inspect":
				return []byte("[{}]"), nil
			}
			return nil, nil
		}}
	}
	cases := []struct {
		name, env, want, notWant string
	}{
		{"bundled, no database name", `["POSTGRES_HOST=localhost","POSTGRES_USERNAME=payram"]`, "re-run it with --update", "Check its POSTGRES_*"},
		{"bundled, no host at all", `["POSTGRES_DATABASE=payram","POSTGRES_USERNAME=payram"]`, "no password is needed", "Check its POSTGRES_*"},
		{"external, no database name", `["POSTGRES_HOST=db.example.com","POSTGRES_USERNAME=payram"]`, "Check its POSTGRES_* environment variables", "bundled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestContainerBackupExecutor(t, withEnv(tc.env), &fakeRunner{handle: postgresTools(nil)})
			result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.14.0", TargetVersion: "3.14.1"})
			if result.Success || result.FailureCode != FailureInvalidDBConfig {
				t.Fatalf("expected %s, got success=%v %s", FailureInvalidDBConfig, result.Success, result.FailureCode)
			}
			if !strings.Contains(result.ErrorMessage, tc.want) || strings.Contains(result.ErrorMessage, tc.notWant) {
				t.Errorf("want %q and not %q, got %s", tc.want, tc.notWant, result.ErrorMessage)
			}
		})
	}
}

func TestCheckDirWritable(t *testing.T) {
	base := t.TempDir()
	if err := checkDirWritable(filepath.Join(base, "not", "yet", "there")); err != nil {
		t.Errorf("a creatable directory must pass: %v", err)
	}
	file := filepath.Join(base, "file")
	os.WriteFile(file, []byte("x"), 0600)
	if err := checkDirWritable(file); err == nil {
		t.Error("a file is not a backup directory")
	}
	if err := checkDirWritable(""); err == nil {
		t.Error("an empty path must fail")
	}
}

func TestClassifyBackupError_ToolMissingCode(t *testing.T) {
	code, retryable := classifyBackupError(&dbexec.DBError{Code: dbexec.ErrCodeToolMissing, Message: "pg_dump is not installed"})
	if code != FailureBackupFailed || retryable {
		t.Fatalf("got %s/%v", code, retryable)
	}
	if code, retryable := classifyBackupError(errors.New("could not connect to server")); code != FailureBackupFailed || !retryable {
		t.Fatalf("connection failure should be retryable, got %s/%v", code, retryable)
	}
}

func TestDockerInspector_NotFoundIgnoresCase(t *testing.T) {
	for _, output := range []string{
		"Error: No such object: payram",
		"error: no such object: payram",
		"Error response from daemon: No such container: payram",
	} {
		missing := &mockExecutor{executeFunc: func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
			return []byte(output), &mockError{msg: "exit status 1"}
		}}
		inspector := NewDockerInspector("docker", missing)
		exists, err := inspector.ContainerExists(context.Background(), "payram")
		if err != nil || exists {
			t.Errorf("%q: ContainerExists = %v, %v; want false, nil", output, exists, err)
		}
		running, err := inspector.ContainerRunning(context.Background(), "payram")
		if err != nil || running {
			t.Errorf("%q: ContainerRunning = %v, %v; want false, nil", output, running, err)
		}
		if _, err := inspector.GetContainerEnv(context.Background(), "payram"); err == nil || !strings.Contains(err.Error(), "container not found") {
			t.Errorf("%q: GetContainerEnv error = %v", output, err)
		}
	}

	daemonDown := &mockExecutor{executeFunc: func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		return []byte("Cannot connect to the Docker daemon at unix:///var/run/docker.sock"), &mockError{msg: "exit status 1"}
	}}
	if _, err := NewDockerInspector("docker", daemonDown).ContainerExists(context.Background(), "payram"); err == nil {
		t.Error("a daemon failure must not be reported as a missing container")
	}
}

// An external database's backup verifies the server the way PayRam does: the
// host pg_dump (and pg_restore) get the data folder's CA certificate, found on
// the host through the container's bind mount, and the container's TLS mode.
func TestExecuteBackup_ExternalDBVerifiesWithTheDataFolderCA(t *testing.T) {
	hostData := t.TempDir()
	caFile := filepath.Join(hostData, "tls", "db-ca.crt")
	if err := os.MkdirAll(filepath.Dir(caFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, []byte("-----BEGIN CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mounts := `[{"Type":"bind","Source":"` + hostData + `","Destination":"/root/payram","Mode":"","RW":true}]`
	runner := &fakeRunner{handle: postgresTools(nil)}
	e := newTestContainerBackupExecutor(t, dockerAnswersWithMounts("db.example.com", "verify-full", true, true, mounts), runner)

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.14.0", TargetVersion: "3.15.0"})
	if !result.Success {
		t.Fatalf("backup failed: %s", result.ErrorMessage)
	}
	for _, tool := range []string{"pg_dump", "pg_restore --list"} {
		env := runner.callsOf(tool)[0].Cmd.Env
		if !containsString(env, "PGSSLROOTCERT="+caFile) {
			t.Errorf("%s runs without the CA certificate %s", tool, caFile)
		}
	}

	// A linked CA file is ignored, as PayRam ignores it: the backup goes on.
	if err := os.Remove(caFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", caFile); err != nil {
		t.Fatal(err)
	}
	runner = &fakeRunner{handle: postgresTools(nil)}
	e = newTestContainerBackupExecutor(t, dockerAnswersWithMounts("db.example.com", "verify-full", true, true, mounts), runner)
	result = e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.14.0", TargetVersion: "3.15.0"})
	if !result.Success {
		t.Fatalf("a linked CA file (PayRam ignores it) must not stop the backup: %s", result.ErrorMessage)
	}
	if containsString(runner.callsOf("pg_dump")[0].Cmd.Env, "PGSSLROOTCERT="+caFile) {
		t.Error("the linked file was used")
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
