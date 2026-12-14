package dbexec

import (
	"compress/gzip"
	"io"
	"os"
	"strings"
	"testing"
)

// The schemas of real payram-core databases as the restore turns a backup
// into SQL (pg_dump -Fc -s --no-owner --no-acl, then pg_restore --no-owner
// --no-privileges -f -), with no rows. A backup the guard refuses stops an
// automatic restore, so these must keep passing unchanged.
//
//   - develop-schema: the develop image of 2026-12-05 (87 migrations, 83
//     tables, PostgreSQL 17.12). Its full dump, rows included (83 COPY
//     blocks, 556 KB), passed on 2026-12-05.
//   - v314-schema: the develop image sha-63773d2 (core 63773d25, 108
//     migrations, 89 tables, PostgreSQL 17.12), with v3.14's function and
//     trigger bridge_quote_notes_refuse_change / bridge_quote_notes_append_only.
//     Its full dump, rows included (714 KB), passed on 2026-12-14. Before that
//     fix, the updater refused every v3.14 backup (QA off-plan 19).
func TestRestoreGuard_RealPayramCoreSchemaPasses(t *testing.T) {
	for _, name := range []string{"payram-core-develop-schema.sql.gz", "payram-core-v314-schema.sql.gz"} {
		sql := readFixture(t, name)
		for _, chunk := range []int{1, 4096, 1 << 20} {
			got, err := runGuard(sql, chunk)
			if err != nil {
				t.Fatalf("%s, chunk %d: the guard refuses a real payram-core schema: %v", name, chunk, err)
			}
			if got != sql {
				t.Fatalf("%s, chunk %d: the guard changed the dump (%d bytes in, %d out)", name, chunk, len(sql), len(got))
			}
		}
	}
}

// A v3.14 dump whose function or trigger differs from PayRam's in any way
// that matters is refused: a body, a name, a table, OR REPLACE. Layout pg_dump
// does not care about (spacing, line breaks, comments outside the body) is not.
func TestRestoreGuard_OnlyPayramsOwnFunctionAndTriggerPass(t *testing.T) {
	sql := readFixture(t, "payram-core-v314-schema.sql.gz")
	const body = "\tRAISE EXCEPTION 'bridge_quote_notes is append-only: a note is never changed or removed';\n"
	const trigger = "CREATE TRIGGER bridge_quote_notes_append_only BEFORE DELETE OR UPDATE ON public.bridge_quote_notes FOR EACH ROW EXECUTE FUNCTION public.bridge_quote_notes_refuse_change();"
	if !strings.Contains(sql, body) || !strings.Contains(sql, trigger) {
		t.Fatal("the fixture no longer holds the statements this test edits")
	}
	refused := map[string]string{
		"a doctored body":              strings.Replace(sql, body, "\tPERFORM pg_catalog.set_config('role', 'postgres', false);\n"+body, 1),
		"a changed message":            strings.Replace(sql, "never changed or removed", "never changed", 1),
		"whitespace inside the body":   strings.Replace(sql, body, "  "+body, 1),
		"another function name":        strings.Replace(sql, "CREATE FUNCTION public.bridge_quote_notes_refuse_change()", "CREATE FUNCTION public.bridge_quote_notes_refuse_changes()", 1),
		"OR REPLACE":                   strings.Replace(sql, "CREATE FUNCTION public.bridge", "CREATE OR REPLACE FUNCTION public.bridge", 1),
		"the trigger on another table": strings.Replace(sql, trigger, strings.Replace(trigger, "ON public.bridge_quote_notes", "ON public.payments", 1), 1),
		"another trigger function":     strings.Replace(sql, trigger, strings.Replace(trigger, "EXECUTE FUNCTION public.bridge_quote_notes_refuse_change()", "EXECUTE FUNCTION public.other()", 1), 1),
		"a second trigger":             strings.Replace(sql, trigger, trigger+"\n"+strings.Replace(trigger, "_append_only", "_also", 1), 1),
	}
	for name, doctored := range refused {
		if doctored == sql {
			t.Fatalf("%s: the edit did not apply", name)
		}
		if _, err := runGuard(doctored, 4096); err == nil {
			t.Errorf("%s: passed", name)
		} else if !strings.Contains(err.Error(), "not one PayRam's schema creates") && !strings.Contains(err.Error(), "statements are not allowed") {
			t.Errorf("%s: refused for another reason: %v", name, err)
		}
	}

	allowed := map[string]string{
		"another layout": strings.Replace(sql, trigger, strings.Replace(strings.Replace(trigger, " FOR EACH ROW", "\n    FOR EACH ROW", 1), " BEFORE", " /* pg_dump 18 */ BEFORE", 1), 1),
	}
	for name, edited := range allowed {
		if edited == sql {
			t.Fatalf("%s: the edit did not apply", name)
		}
		if _, err := runGuard(edited, 7); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(sql)
}

// A restore as the database superuser runs a backup through the guard, so a
// backup the guard refuses stops an automatic restore. This is the manual
// check that a real payram-core dump passes: dump a migrated PayRam database
// the way the updater does, turn it into SQL the way the restore does, and
// point PAYRAM_REAL_DUMP_SQL at the result.
//
//	docker exec -u postgres <container> pg_dump -d payram -Fc --no-owner --no-acl > real.dump
//	docker exec -i <container> pg_restore --no-owner --no-privileges -f - < real.dump > real.sql
//	PAYRAM_REAL_DUMP_SQL=$PWD/real.sql go test ./internal/dbexec -run RealPayramCoreDump -v
func TestRestoreGuard_RealPayramCoreDumpPasses(t *testing.T) {
	path := os.Getenv("PAYRAM_REAL_DUMP_SQL")
	if path == "" {
		t.Skip("set PAYRAM_REAL_DUMP_SQL to the SQL of a real payram-core dump")
	}
	sql, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []int{3, 4096, 1 << 20} {
		got, err := runGuard(string(sql), chunk)
		if err != nil {
			t.Fatalf("chunk %d: the guard refuses a real payram-core dump: %v", chunk, err)
		}
		if got != string(sql) {
			t.Fatalf("chunk %d: the guard changed the dump (%d bytes in, %d out)", chunk, len(sql), len(got))
		}
	}
}
