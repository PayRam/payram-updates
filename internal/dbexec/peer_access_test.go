package dbexec

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// autoDB is the database as the backup flow finds it: bundled, access not
// yet decided, the password read from the container's settings (v3.12) or
// empty (v3.14, where the password lives in a file only the application reads).
func autoDB(password string) DBContext {
	db := containerDB()
	db.Access = AccessAuto
	db.Creds.Password = password
	return db
}

// isPeerCommand reports whether a docker exec runs as the postgres OS user.
func isPeerCommand(cmd Command) bool {
	for i, a := range cmd.Args {
		if a == "-u" && i+1 < len(cmd.Args) && cmd.Args[i+1] == "postgres" {
			return true
		}
	}
	return false
}

func envHasPGPassword(cmd Command) bool {
	for _, e := range cmd.Env {
		if strings.HasPrefix(e, "PGPASSWORD=") {
			return true
		}
	}
	return false
}

func TestPeerDump_RunsAsPostgresOverTheSocketWithNoPassword(t *testing.T) {
	out := filepath.Join(t.TempDir(), "b.dump")
	runner := &fakeRunner{handle: func(cmd Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		switch {
		case toolOf(cmd) == "psql":
			io.WriteString(stdout, "1\n")
		case toolOf(cmd) == "pg_dump":
			io.WriteString(stdout, "PGDMP-archive")
		case toolOf(cmd) == "pg_restore":
			io.WriteString(stdout, "; Archive\n218; 1259 16385 TABLE public payments payram\n")
		}
		return nil, nil
	}}

	// The container no longer carries a password (v3.14): there is none to pass.
	if err := NewDockerPGExecutor(runner, &mockLogger{}).Dump(context.Background(), autoDB(""), out, "dump"); err != nil {
		t.Fatalf("Dump: %v", err)
	}

	dump := runner.find(t, "pg_dump", "")
	want := []string{"exec", "-u", "postgres", "payram", "pg_dump", "-p", "5432", "-d", "payramdb", "-Fc", "--no-owner", "--no-acl"}
	if strings.Join(dump.Cmd.Args, " ") != strings.Join(want, " ") {
		t.Errorf("pg_dump args:\n got %v\nwant %v", dump.Cmd.Args, want)
	}
	for _, flag := range []string{"-h", "-U", "-e"} {
		if hasArg(dump.Cmd, flag) {
			t.Errorf("a peer dump must not name a host, a user or an environment variable (%s): %v", flag, dump.Cmd.Args)
		}
	}
	if envHasPGPassword(dump.Cmd) {
		t.Error("a peer dump must not carry PGPASSWORD at all")
	}
	// The read-back of the archive runs as postgres too.
	list := runner.find(t, "pg_restore", "--list")
	if !isPeerCommand(list.Cmd) || !hasArg(list.Cmd, "-i") {
		t.Errorf("pg_restore --list should run as the postgres user with stdin: %v", list.Cmd.Args)
	}
}

func TestPeerAccess_ProbeThatWorksIgnoresTheConfiguredPassword(t *testing.T) {
	// A v3.12 container that still reports its password: peer is preferred
	// anyway, so the password is never sent.
	runner := &fakeRunner{handle: func(cmd Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		io.WriteString(stdout, "1\n")
		return nil, nil
	}}
	if err := NewDockerPGExecutor(runner, &mockLogger{}).Ping(context.Background(), autoDB("s3cret-pw")); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	for _, c := range runner.calls {
		if !isPeerCommand(c.Cmd) {
			t.Errorf("expected only peer commands: %v", c.Cmd.Args)
		}
		if hasEnv(c.Cmd, "PGPASSWORD=s3cret-pw") {
			t.Error("the configured password must not be sent over a working peer login")
		}
	}
	assertNoSecretInArgs(t, runner)
}

func TestPeerAccess_FallsBackToThePasswordWhenThePeerLoginFails(t *testing.T) {
	// A container whose PostgreSQL does not accept the postgres OS user over
	// the local socket: the old login is still used, exactly as before.
	runner := &fakeRunner{handle: func(cmd Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		if isPeerCommand(cmd) {
			return []byte(`psql: error: connection to server on socket "/var/run/postgresql/.s.PGSQL.5432" failed: FATAL:  role "postgres" does not exist`), errors.New("exit status 2")
		}
		io.WriteString(stdout, "1\n")
		return nil, nil
	}}
	if err := NewDockerPGExecutor(runner, &mockLogger{}).Ping(context.Background(), autoDB("s3cret-pw")); err != nil {
		t.Fatalf("Ping should succeed through the old login: %v", err)
	}
	last := runner.calls[len(runner.calls)-1].Cmd
	if isPeerCommand(last) {
		t.Fatalf("the last command should be the password login: %v", last.Args)
	}
	for _, want := range []string{"-h", "-U", "PGPASSWORD"} {
		if !hasArg(last, want) {
			t.Errorf("password login lost %s: %v", want, last.Args)
		}
	}
	if !hasEnv(last, "PGPASSWORD=s3cret-pw") {
		t.Error("PGPASSWORD must be in docker's environment for the old login")
	}
	assertNoSecretInArgs(t, runner)
}

func TestPeerAccess_ExplicitAccessIsNeverProbed(t *testing.T) {
	runner := &fakeRunner{handle: func(cmd Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		io.WriteString(stdout, "1\n")
		return nil, nil
	}}
	if err := NewDockerPGExecutor(runner, &mockLogger{}).Ping(context.Background(), containerDB()); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Errorf("a database with Access set explicitly is not probed; ran %d commands", len(runner.calls))
	}
}

func TestPeerRestore_RunsTheTransactionAsTheDatabasesOwnUser(t *testing.T) {
	dump := writeFile(t, t.TempDir(), "b.dump", "PGDMP-archive")
	runner := restoreRunner(t, "CREATE TABLE public.payments (id bigint);\n", nil, "", nil)
	db := containerDB()
	db.Access = AccessPeer
	db.Creds.Password = ""

	if err := NewDockerPGExecutor(runner, &mockLogger{}).Restore(context.Background(), db, dump, "dump"); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	psql := runner.find(t, "psql", "")
	wantArgs := []string{"exec", "-i", "-u", "postgres", "payram", "psql", "-X", "-v", "ON_ERROR_STOP=1", "-p", "5432", "-d", "payramdb", "-f", "-"}
	if strings.Join(psql.Cmd.Args, " ") != strings.Join(wantArgs, " ") {
		t.Errorf("psql args:\n got %v\nwant %v", psql.Cmd.Args, wantArgs)
	}
	stream := string(psql.Stdin)
	if !strings.HasPrefix(stream, "BEGIN;\nSET LOCAL ROLE \"payram\";\n") {
		t.Errorf("a peer restore is the postgres superuser; its tables must still end up owned by payram:\n%s", stream)
	}
	if strings.Index(stream, "SET LOCAL ROLE") > strings.Index(stream, "DROP SCHEMA") {
		t.Error("the role must be set before anything is dropped or created")
	}
	if strings.Count(stream, "COMMIT;") != 1 || !strings.HasSuffix(strings.TrimSpace(stream), "COMMIT;") {
		t.Errorf("the stream must still end with its one COMMIT:\n%s", stream)
	}
}

func TestRestorePreambleFor_OnlyAPeerLoginSetsARole(t *testing.T) {
	password := containerDB()
	if got := restorePreambleFor(password); got != restorePreamble {
		t.Errorf("a password login restores as it always did:\n%s", got)
	}
	peer := password
	peer.Access = AccessPeer
	peer.Creds.Username = `we"ird`
	if got := restorePreambleFor(peer); !strings.Contains(got, `SET LOCAL ROLE "we""ird";`) {
		t.Errorf("the role must be quoted as an identifier:\n%s", got)
	}
	peer.Creds.Username = "postgres"
	if got := restorePreambleFor(peer); got != restorePreamble {
		t.Errorf("already the superuser, no role switch:\n%s", got)
	}
}

func TestPeerAccess_NeverUsedForAnExternalDatabase(t *testing.T) {
	db := externalDB()
	if db.Access != AccessAuto {
		t.Fatalf("fixture: %q", db.Access)
	}
	runner := &fakeRunner{handle: func(cmd Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		io.WriteString(stdout, "1\n")
		return nil, nil
	}}
	host := NewHostPGExecutor(runner, &mockLogger{})
	if err := host.Ping(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	for _, c := range runner.calls {
		if hasArg(c.Cmd, "-u") || c.Cmd.Name == "docker" {
			t.Errorf("an external database is reached from the host with its password: %v", c.Cmd.Args)
		}
	}
}
