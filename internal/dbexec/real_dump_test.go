package dbexec

import (
	"compress/gzip"
	"io"
	"os"
	"testing"
)

// The schema of a real payram-core database (the develop image, 87 migrations,
// 83 tables, PostgreSQL 17.12) as the restore turns a backup into SQL
// (pg_dump -Fc -s --no-owner --no-acl, then pg_restore --no-owner
// --no-privileges -f -). It holds no rows. A backup the guard refuses stops
// an automatic restore, so this must keep passing unchanged. The same check on
// the full dump, rows included (83 COPY blocks, 556 KB), passed on 2026-12-05.
func TestRestoreGuard_RealPayramCoreSchemaPasses(t *testing.T) {
	f, err := os.Open("testdata/payram-core-develop-schema.sql.gz")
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
	for _, chunk := range []int{1, 4096, 1 << 20} {
		got, err := runGuard(string(sql), chunk)
		if err != nil {
			t.Fatalf("chunk %d: the guard refuses a real payram-core schema: %v", chunk, err)
		}
		if got != string(sql) {
			t.Fatalf("chunk %d: the guard changed the dump (%d bytes in, %d out)", chunk, len(sql), len(got))
		}
	}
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
