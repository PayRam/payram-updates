package dbexec

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// pgDumpSample is what pg_restore -f - writes for a PayRam-like schema
// (PostgreSQL 17: \restrict lines, COPY data with escapes and \N).
const pgDumpSample = "--\n-- PostgreSQL database dump\n--\n" +
	"\\restrict KxO9j0BEV4Q5sbnIGetDMmPl0HqKHBfWx0PxXkVFkuGXb2ILxQ3NmsUlva3eUKh\n" +
	"SET statement_timeout = 0;\nSET client_encoding = 'UTF8';\nSET standard_conforming_strings = on;\n" +
	"SELECT pg_catalog.set_config('search_path', '', false);\nSET default_table_access_method = heap;\n" +
	"CREATE TABLE public.payments (\n    id bigint NOT NULL,\n    invoice text NOT NULL,\n    amount numeric(38,18) DEFAULT 0,\n    created_at timestamp with time zone DEFAULT now(),\n    role text,\n    meta jsonb\n);\n" +
	"COMMENT ON TABLE public.payments IS 'it''s; RESET ROLE; \\ fine';\n" +
	"CREATE SEQUENCE public.payments_id_seq\n    START WITH 1\n    INCREMENT BY 1\n    NO MINVALUE\n    NO MAXVALUE\n    CACHE 1;\n" +
	"ALTER SEQUENCE public.payments_id_seq OWNED BY public.payments.id;\n" +
	"ALTER TABLE ONLY public.payments ALTER COLUMN id SET DEFAULT nextval('public.payments_id_seq'::regclass);\n" +
	"COPY public.payments (id, invoice, amount, created_at, role, meta) FROM stdin;\n" +
	"1\ta\t1.000000000000000000\t2026-12-05 05:21:26+00\tRESET ROLE;\t{\"k\": \"it's \\\\\\\\ back\"}\n" +
	"2\tb\t2.0\t2026-12-05 05:21:26+00\t\\N\t\\N\n" +
	"COMMIT;\n" +
	"\\.\n" +
	"SELECT pg_catalog.setval('public.payments_id_seq', 2, true);\n" +
	"ALTER TABLE ONLY public.payments\n    ADD CONSTRAINT payments_invoice_key UNIQUE (invoice);\n" +
	"CREATE INDEX idx_pay_created ON public.payments USING btree (created_at DESC);\n" +
	"CREATE UNIQUE INDEX idx_pay_inv ON public.payments USING btree (invoice);\n" +
	"\\unrestrict KxO9j0BEV4Q5sbnIGetDMmPl0HqKHBfWx0PxXkVFkuGXb2ILxQ3NmsUlva3eUKh\n" +
	"-- PostgreSQL database dump complete\n"

// runGuard writes input to a guard in chunks of the given size and returns
// what was forwarded and the first error.
func runGuard(input string, chunk int) (forwarded string, err error) {
	var out bytes.Buffer
	g := newRestoreGuard(&out)
	for i := 0; i < len(input) && err == nil; i += chunk {
		end := i + chunk
		if end > len(input) {
			end = len(input)
		}
		_, err = g.Write([]byte(input[i:end]))
	}
	if err == nil {
		err = g.Close()
	}
	return out.String(), err
}

func TestRestoreGuard_PassesWhatPgDumpWritesUnchanged(t *testing.T) {
	// Every chunking gives the same bytes: a write need not end on a line.
	for _, chunk := range []int{1, 7, 64, 4096, len(pgDumpSample)} {
		got, err := runGuard(pgDumpSample, chunk)
		if err != nil {
			t.Fatalf("chunk %d: %v", chunk, err)
		}
		if got != pgDumpSample {
			t.Fatalf("chunk %d: the stream was changed:\n%s", chunk, got)
		}
	}
}

func TestRestoreGuard_RefusesAnythingThatCouldLeaveTheRole(t *testing.T) {
	evil := map[string]string{
		"reset role":                "RESET ROLE;\n",
		"reset all":                 "RESET ALL;\n",
		"set role":                  "SET ROLE postgres;\n",
		"set local role":            "SET LOCAL ROLE postgres;\n",
		"set session role":          "set session role postgres;\n",
		"set quoted role":           `SET "role" = 'postgres';` + "\n",
		"set session authorization": "SET SESSION AUTHORIZATION postgres;\n",
		"set authorization":         "SET LOCAL SESSION AUTHORIZATION DEFAULT;\n",
		"set split over lines":      "SET\nROLE\npostgres;\n",
		"after a comment":           "/* hi */ -- there\nRESET ROLE;\n",
		"after a statement":         "COMMENT ON TABLE t IS 'x'; RESET ROLE;\n",
		"commit":                    "COMMIT;\n",
		"begin":                     "BEGIN;\n",
		"end":                       "END;\n",
		"rollback":                  "ROLLBACK;\n",
		"savepoint":                 "SAVEPOINT a;\n",
		"prepare transaction":       "PREPARE TRANSACTION 'x';\n",
		"do block":                  "DO $$ BEGIN EXECUTE 'reset role'; END $$;\n",
		"call":                      "CALL p();\n",
		"create function":           "CREATE FUNCTION f() RETURNS void LANGUAGE sql SET role = postgres AS $$ select 1 $$;\n",
		"create or replace":         "CREATE OR REPLACE FUNCTION f() RETURNS void AS $$ select 1 $$ LANGUAGE sql;\n",
		"create trigger":            "CREATE TRIGGER t BEFORE INSERT ON x FOR EACH ROW EXECUTE FUNCTION f();\n",
		"create extension":          "CREATE EXTENSION dblink;\n",
		"create role":               "CREATE ROLE evil SUPERUSER;\n",
		"alter role":                "ALTER ROLE payram SUPERUSER;\n",
		"alter system":              "ALTER SYSTEM SET archive_command = 'id';\n",
		"copy program":              "COPY t FROM PROGRAM 'id';\n",
		"copy to a file":            "COPY t TO '/tmp/x';\n",
		"copy from a file":          "COPY t FROM '/etc/passwd';\n",
		"select":                    "SELECT 1;\n",
		"select a function":         "SELECT pg_read_file('/etc/passwd');\n",
		"set_config role":           "SELECT pg_catalog.set_config('role', 'postgres', false);\n",
		"set_config unqualified":    "SELECT set_config('role', 'postgres', false);\n",
		"set_config quoted name":    `SELECT pg_catalog."set_config"('role', 'postgres', false);` + "\n",
		"set_config twice":          "SELECT pg_catalog.set_config('search_path', '', false), pg_catalog.set_config('role', 'postgres', false);\n",
		"set_config after":          "SELECT pg_catalog.set_config('search_path', '', false) FROM pg_catalog.set_config('role', 'postgres', false);\n",
		"set_config in a default":   "CREATE TABLE t (a text DEFAULT pg_catalog.set_config('role', 'postgres', false));\n",
		"set_config in a check":     "ALTER TABLE t ADD CONSTRAINT c CHECK (set_config('role','postgres',false) <> '');\n",
		"set_config in setval":      "SELECT pg_catalog.setval('s', pg_catalog.set_config('role', 'postgres', false)::bigint, true);\n",
		"unicode-escaped name":      `SELECT U&"set\005fconfig"('role','postgres',false);` + "\n",
		"meta command":              "\\c postgres\n",
		"shell":                     "\\! id\n",
		"shell mid-line":            "CREATE TABLE t (a int) \\! id\n",
		"set a variable":            "\\set x 1\n",
		"copy meta in a statement":  "CREATE TABLE t (a int);\n\\copy t from '/etc/passwd'\n",
		"restrict with trailer":     "\\restrict abc \\! id\n",
		"data after copy header":    "COPY t (a) FROM stdin; RESET ROLE;\n",
		"drop schema":               "DROP SCHEMA public CASCADE;\n",
		"grant":                     "GRANT ALL ON ALL TABLES IN SCHEMA public TO PUBLIC;\n",
		"unterminated string":       "COMMENT ON TABLE t IS 'never closed;\n",
	}
	for name, input := range evil {
		t.Run(name, func(t *testing.T) {
			for _, chunk := range []int{1, 5, len(input)} {
				forwarded, err := runGuard("SET client_encoding = 'UTF8';\n"+input, chunk)
				var refused *guardError
				if !errors.As(err, &refused) {
					t.Fatalf("chunk %d: not refused: %v\nforwarded:\n%s", chunk, err, forwarded)
				}
				if strings.Contains(strings.ToLower(forwarded), "role") || strings.Contains(forwarded, "COMMIT") ||
					strings.Contains(forwarded, `\`) || strings.Contains(forwarded, "PROGRAM") || strings.Contains(forwarded, "FUNCTION") {
					t.Fatalf("chunk %d: the offending statement reached psql:\n%s", chunk, forwarded)
				}
				if !strings.HasPrefix(forwarded, "SET client_encoding = 'UTF8';") {
					t.Errorf("chunk %d: what came before was not forwarded: %q", chunk, forwarded)
				}
			}
		})
	}
}

func TestRestoreGuard_NothingFollowsAViolation(t *testing.T) {
	var out bytes.Buffer
	g := newRestoreGuard(&out)
	_, err := g.Write([]byte("SET client_encoding = 'UTF8';\nRESET ROLE;\nCREATE TABLE after_it (a int);\n"))
	if err == nil {
		t.Fatal("expected a refusal")
	}
	if _, err := g.Write([]byte("CREATE TABLE later (a int);\n")); err == nil {
		t.Error("a guard that refused once refuses everything after")
	}
	if strings.Contains(out.String(), "after_it") || strings.Contains(out.String(), "later") || strings.Contains(out.String(), "RESET") {
		t.Errorf("forwarded: %q", out.String())
	}
}

func TestRestoreGuard_CopyDataIsNotSQL(t *testing.T) {
	input := "COPY public.t (a) FROM stdin;\nRESET ROLE;\n\\N\nSET ROLE postgres;\n\\.\nSET client_encoding = 'UTF8';\n"
	if got, err := runGuard(input, 3); err != nil || got != input {
		t.Fatalf("rows are data, whatever they say: %v\n%s", err, got)
	}
	if _, err := runGuard("COPY public.t (a) FROM stdin;\nrow\n", 3); err == nil {
		t.Error("a backup that ends inside COPY data is cut short")
	}
}

func TestRestoreGuard_QuotedTextIsNotAStatement(t *testing.T) {
	for _, input := range []string{
		"COMMENT ON TABLE t IS 'a; RESET ROLE; b';\n",
		"COMMENT ON TABLE t IS $q$ ; RESET ROLE; \\! id $q$;\n",
		"COMMENT ON TABLE t IS E'it\\'s; RESET ROLE;';\n",
		"CREATE TABLE \"RESET ROLE\" (a int);\n",
		"CREATE TABLE t (a int DEFAULT ';'); -- RESET ROLE;\n",
		"/* RESET ROLE; /* nested */ \\! id */ CREATE TABLE t (a int);\n",
	} {
		if got, err := runGuard(input, 4); err != nil || got != input {
			t.Errorf("%q: %v (forwarded %q)", input, err, got)
		}
	}
}

// With a peer login the restore goes through the guard; with the database's
// own login (a password) it does not, as before.
func TestPeerRestore_ABackupThatLeavesTheRoleNeverReachesPsql(t *testing.T) {
	dump := writeFile(t, t.TempDir(), "b.dump", "PGDMP-archive")
	body := "CREATE TABLE public.payments (id bigint);\nRESET ROLE;\nCREATE TABLE public.after_it (id bigint);\n"
	runner := restoreRunner(t, body, nil, "", nil)
	db := containerDB()
	db.Access = AccessPeer
	db.Creds.Password = ""

	err := NewDockerPGExecutor(runner, &mockLogger{}).Restore(context.Background(), db, dump, "dump")
	var restoreErr *RestoreError
	if !errors.As(err, &restoreErr) || !restoreErr.Unchanged {
		t.Fatalf("a refused backup changes nothing: %v", err)
	}
	if !strings.Contains(restoreErr.Reason, "RESET") && !strings.Contains(restoreErr.Reason, "reset") {
		t.Errorf("the reason should name the statement: %s", restoreErr.Reason)
	}
	stream := string(runner.find(t, "psql", "").Stdin)
	for _, bad := range []string{"RESET ROLE", "after_it", "COMMIT;"} {
		if strings.Contains(stream, bad) {
			t.Errorf("psql received %q:\n%s", bad, stream)
		}
	}
	if !strings.Contains(stream, "CREATE TABLE public.payments") {
		t.Errorf("the statements before it are forwarded (the open transaction rolls back):\n%s", stream)
	}
}

func TestPeerRestore_ASqlBackupIsGuardedToo(t *testing.T) {
	file := writeFile(t, t.TempDir(), "b.sql", "CREATE TABLE public.payments (id bigint);\nSET ROLE postgres;\n-- PostgreSQL database dump complete\n")
	runner := restoreRunner(t, "", nil, "", nil)
	db := containerDB()
	db.Access = AccessPeer

	err := NewDockerPGExecutor(runner, &mockLogger{}).Restore(context.Background(), db, file, "sql")
	var restoreErr *RestoreError
	if !errors.As(err, &restoreErr) || !restoreErr.Unchanged {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(string(runner.find(t, "psql", "").Stdin), "SET ROLE") {
		t.Error("SET ROLE reached psql")
	}
}

func TestPasswordRestore_IsNotFilteredAsBefore(t *testing.T) {
	dump := writeFile(t, t.TempDir(), "b.dump", "PGDMP-archive")
	body := "CREATE FUNCTION public.f() RETURNS int LANGUAGE sql AS $$ select 1 $$;\n"
	runner := restoreRunner(t, body, nil, "", nil)
	if err := NewDockerPGExecutor(runner, &mockLogger{}).Restore(context.Background(), containerDB(), dump, "dump"); err != nil {
		t.Fatalf("a login that is the database's own user restores what it always did: %v", err)
	}
}
