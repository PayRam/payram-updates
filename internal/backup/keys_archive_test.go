package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/dbexec"
)

func tarOf(t *testing.T, entries ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for i := range entries {
		h := entries[i]
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg && h.Size > 0 {
			w.Write(bytes.Repeat([]byte("x"), int(h.Size)))
		}
	}
	w.Close()
	return buf.Bytes()
}

func TestExecuteBackup_KeysFolderIsASeparatePrivateArchiveNextToTheDump(t *testing.T) {
	runner := &fakeRunner{handle: withKeysFolder(t, postgresTools(nil), nil)}
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.12.0", TargetVersion: "3.13.0"})
	if !result.Success {
		t.Fatalf("backup failed: %s %s", result.FailureCode, result.ErrorMessage)
	}
	wantKeys := strings.TrimSuffix(result.Path, ".dump") + ".keys.tar"
	if result.KeysPath != wantKeys || KeysArchivePath(result.Path) != wantKeys {
		t.Fatalf("keys archive = %s, want %s next to the dump", result.KeysPath, wantKeys)
	}
	info, err := os.Stat(result.KeysPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the keys archive must exist with mode 0600: %v %v", err, info)
	}
	if result.KeysSize != info.Size() || result.KeysWarning != KeysBackupWarning || !strings.Contains(result.KeysWarning, "keys") {
		t.Errorf("result = %+v", result)
	}
	if n, err := VerifyKeysArchive(result.KeysPath); err != nil || n != 4 {
		t.Errorf("the archive must be readable: %d entries, %v", n, err)
	}

	// Never inside the dump, never in the dump's directory listing as a backup.
	dump, _ := os.ReadFile(result.Path)
	if strings.Contains(string(dump), "install-key-secret") || strings.Contains(string(dump), "wallet-key-secret") {
		t.Error("key material must not be inside the database dump")
	}
	if _, err := os.Stat(result.KeysPath + ".partial"); !os.IsNotExist(err) {
		t.Error("partial keys file left behind")
	}

	tarCall := runner.callsOf("tar keys create")[0].Cmd
	if got := strings.Join(tarCall.Args, " "); got != "exec payram tar -C /root/payram -cf - keys" {
		t.Errorf("tar ran as %q", got)
	}
	runner.assertNoSecretInArgs(t, "install-key-secret")
	runner.assertNoSecretInArgs(t, "wallet-key-secret")
}

func TestExecuteBackup_KeysFolderFollowsPayramDataDir(t *testing.T) {
	docker := &mockExecutor{executeFunc: func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "info":
			return []byte("ok"), nil
		case strings.Contains(joined, "{{json .Config.Env}}"):
			return []byte(`["POSTGRES_HOST=localhost","POSTGRES_PORT=5432","POSTGRES_DATABASE=payram","POSTGRES_USERNAME=payram","PAYRAM_DATA_DIR=/srv/pay"]`), nil
		case strings.Contains(joined, "{{.State.Running}}"):
			return []byte("true\n"), nil
		}
		return []byte("[{}]"), nil
	}}
	runner := &fakeRunner{handle: withKeysFolder(t, postgresTools(nil), nil)}
	e := newTestContainerBackupExecutor(t, docker, runner)
	if result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{}); !result.Success {
		t.Fatal(result.ErrorMessage)
	}
	if got := strings.Join(runner.callsOf("tar keys create")[0].Cmd.Args, " "); got != "exec payram tar -C /srv/pay -cf - keys" {
		t.Errorf("tar ran as %q, want the data dir from PAYRAM_DATA_DIR", got)
	}
	if got := strings.Join(runner.callsOf("test keys folder")[0].Cmd.Args, " "); got != "exec payram test -d /srv/pay/keys" {
		t.Errorf("folder check = %q", got)
	}
}

func TestExecuteBackup_V312ContainerHasNoKeysArchive(t *testing.T) {
	runner := &fakeRunner{handle: postgresTools(nil)} // `test -d keys` fails
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)
	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.11.0", TargetVersion: "3.12.0"})
	if !result.Success || result.KeysPath != "" || result.KeysWarning != "" {
		t.Fatalf("an older container backs up as before, with no keys archive: %+v", result)
	}
	if len(runner.callsOf("tar keys create")) != 0 {
		t.Error("tar must not run when there is no keys folder")
	}
	entries, _ := os.ReadDir(e.BackupDir)
	if len(entries) != 1 {
		t.Errorf("only the dump should exist, found %d files", len(entries))
	}
}

func TestExecuteBackup_FailedKeysArchiveFailsTheBackupAndLeavesNothing(t *testing.T) {
	runner := &fakeRunner{handle: withKeysFolder(t, func(cmd dbexec.Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		return postgresTools(nil)(cmd, stdin, stdout)
	}, nil)}
	base := runner.handle
	runner.handle = func(cmd dbexec.Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		if stepOf(cmd) == "tar keys create" {
			stdout.Write([]byte("partial"))
			return []byte("tar: keys/wallet.key: Cannot open: Permission denied"), &mockError{msg: "exit status 2"}
		}
		return base(cmd, stdin, stdout)
	}
	e := newTestContainerBackupExecutor(t, dockerAnswers("localhost", true, true), runner)
	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.13.0", TargetVersion: "3.13.1"})
	if result.Success || !strings.Contains(result.ErrorMessage, "keys folder could not be backed up") || !strings.Contains(result.ErrorMessage, "Permission denied") {
		t.Fatalf("got %+v", result)
	}
	entries, _ := os.ReadDir(e.BackupDir)
	if len(entries) != 0 {
		t.Errorf("a database dump without its keys is not a backup; found %d files", len(entries))
	}
}

func TestVerifyKeysArchive(t *testing.T) {
	write := func(data []byte) string {
		path := filepath.Join(t.TempDir(), "k.keys.tar")
		os.WriteFile(path, data, 0o600)
		return path
	}
	good := tarOf(t, tar.Header{Name: "keys/", Typeflag: tar.TypeDir, Mode: 0o750}, tar.Header{Name: "keys/install.key", Size: 10, Mode: 0o440})
	cases := []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{"good", good, ""},
		{"empty file", nil, "empty"},
		{"truncated", good[:len(good)-1200], "incomplete"},
		{"outside the keys folder", tarOf(t, tar.Header{Name: "etc/passwd", Size: 3}), "outside the keys folder"},
		{"parent traversal", tarOf(t, tar.Header{Name: "keys/../../etc/cron.d/x", Size: 3}), ""},
		{"absolute path", tarOf(t, tar.Header{Name: "/root/payram/keys/install.key", Size: 3}), "outside the keys folder"},
		{"symlink", tarOf(t, tar.Header{Name: "keys/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/shadow"}), "not a plain file"},
		{"similar prefix", tarOf(t, tar.Header{Name: "keys2/install.key", Size: 3}), "outside the keys folder"},
	}
	for _, tc := range cases {
		_, err := VerifyKeysArchive(write(tc.data))
		switch {
		case tc.name == "good":
			if err != nil {
				t.Errorf("good: %v", err)
			}
		case tc.name == "parent traversal":
			if err == nil {
				t.Errorf("a path with .. must be refused")
			}
		case err == nil || !strings.Contains(err.Error(), tc.wantErr):
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestRestoreBackup_RestoresTheKeysFolderToo(t *testing.T) {
	var extracted []byte
	mgr, runner, backupPath := newRestoreManager(t, nil)
	runner.handle = withKeysFolder(t, postgresTools(nil), &extracted)
	archive := KeysArchivePath(backupPath)
	if err := os.WriteFile(archive, keysTar(t), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := mgr.RestoreBackup(context.Background(), backupPath, RestoreOptions{Confirmed: true})
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	if !result.DBRestored {
		t.Fatalf("result = %+v", result)
	}
	steps := runner.steps()
	restore, keys, start := indexOf(steps, "psql restore"), indexOf(steps, "tar keys extract"), indexOf(steps, "supervisorctl start")
	if restore < 0 || keys < 0 || !(restore < keys && keys < start) {
		t.Fatalf("the keys come back after the database, before the programs start: %v", steps)
	}
	if string(extracted) != string(keysTar(t)) {
		t.Error("the archive must be streamed to tar unchanged")
	}
	if got := strings.Join(runner.callsOf("tar keys extract")[0].Cmd.Args, " "); got != "exec -i payram-test tar -C /root/payram -xpf -" {
		t.Errorf("tar ran as %q", got)
	}
	// The safety backup of the database has a safety copy of the current keys too.
	entries, _ := os.ReadDir(filepath.Dir(backupPath))
	safetyKeys := 0
	for _, e := range entries {
		if strings.Contains(e.Name(), "pre-restore-safety") && strings.HasSuffix(e.Name(), ".keys.tar") {
			safetyKeys++
		}
	}
	if safetyKeys != 1 {
		t.Errorf("expected a keys archive next to the safety dump, found %d", safetyKeys)
	}
}

func TestRestoreBackup_DamagedKeysArchiveChangesNothing(t *testing.T) {
	mgr, runner, backupPath := newRestoreManager(t, nil)
	os.WriteFile(KeysArchivePath(backupPath), []byte("not a tar archive at all"), 0o600)
	_, err := mgr.RestoreBackup(context.Background(), backupPath, RestoreOptions{Confirmed: true})
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err = %v", err)
	}
	if len(runner.steps()) != 0 {
		t.Errorf("nothing may run before the keys archive is checked: %v", runner.steps())
	}
}

func TestRestoreBackup_KeysThatCannotBeRestoredAreNotASuccess(t *testing.T) {
	mgr, runner, backupPath := newRestoreManager(t, nil)
	base := withKeysFolder(t, postgresTools(nil), nil)
	runner.handle = func(cmd dbexec.Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		if stepOf(cmd) == "tar keys extract" {
			return []byte("tar: Cannot open: No space left on device"), &mockError{msg: "exit status 2"}
		}
		return base(cmd, stdin, stdout)
	}
	os.WriteFile(KeysArchivePath(backupPath), keysTar(t), 0o600)

	_, err := mgr.RestoreBackup(context.Background(), backupPath, RestoreOptions{Confirmed: true})
	var restoreErr *dbexec.RestoreError
	if !asRestoreError(err, &restoreErr) || restoreErr.Unchanged {
		t.Fatalf("a restored database with unrestored keys is uncertain, never unchanged: %v", err)
	}
	for _, want := range []string{"keys folder", "No space left", KeysArchivePath(backupPath)} {
		if !strings.Contains(restoreErr.Reason, want) {
			t.Errorf("reason misses %q: %s", want, restoreErr.Reason)
		}
	}
}

func TestPruneBackups_RemovesTheKeysArchiveWithItsBackup(t *testing.T) {
	mgr, tmpDir := newTestManager(t, mockDockerInspectExecutor(nil))
	dir := filepath.Join(tmpDir, "backups")
	var dumps []string
	for _, ts := range []string{"20260101-100000", "20260102-100000", "20260103-100000"} {
		dump := filepath.Join(dir, "payram-backup-"+ts+"-3.12.0-to-3.13.0.dump")
		os.WriteFile(dump, []byte("PGDMP"), 0o600)
		os.WriteFile(KeysArchivePath(dump), keysTar(t), 0o600)
		dumps = append(dumps, dump)
	}
	pruned, err := mgr.PruneBackups(1)
	if err != nil || len(pruned) != 2 {
		t.Fatalf("pruned %d: %v", len(pruned), err)
	}
	for _, old := range dumps[:2] {
		if _, err := os.Stat(KeysArchivePath(old)); !os.IsNotExist(err) {
			t.Errorf("the keys archive of a pruned backup must go with it: %s", old)
		}
	}
	if _, err := os.Stat(KeysArchivePath(dumps[2])); err != nil {
		t.Error("the kept backup keeps its keys")
	}
	// The archive is not a backup of its own.
	list, _ := mgr.ListBackups()
	if len(list) != 1 || list[0].KeysFile != KeysArchivePath(dumps[2]) || list[0].KeysWarning != KeysBackupWarning {
		t.Errorf("list = %+v", list)
	}
}

func asRestoreError(err error, target **dbexec.RestoreError) bool {
	return errors.As(err, target)
}
