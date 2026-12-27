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

	"github.com/payram/payram-updater/internal/container"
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

	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.12.0", TargetVersion: "3.14.0"})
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
	if n, err := VerifyKeysArchive(result.KeysPath); err != nil || n != 6 {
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
	result := e.ExecuteBackup(context.Background(), "payram", BackupMeta{FromVersion: "3.14.0", TargetVersion: "3.14.1"})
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
		// tar -xp as root would restore these bits: a setuid file in the
		// keys folder is a way to run as its owner.
		{"setuid file", tarOf(t, tar.Header{Name: "keys/helper", Size: 3, Mode: 0o4755}), "setuid"},
		{"setgid file", tarOf(t, tar.Header{Name: "keys/helper", Size: 3, Mode: 0o2755}), "setuid"},
		{"sticky file", tarOf(t, tar.Header{Name: "keys/helper", Size: 3, Mode: 0o1644}), "setuid"},
		{"setgid folder", tarOf(t, tar.Header{Name: "keys/sub/", Typeflag: tar.TypeDir, Mode: 0o2775}), "setuid"},
		{"plain modes are fine", tarOf(t, tar.Header{Name: "keys/install.key", Size: 3, Mode: 0o440}, tar.Header{Name: "keys/", Typeflag: tar.TypeDir, Mode: 0o750}), ""},
	}
	for _, tc := range cases {
		_, err := VerifyKeysArchive(write(tc.data))
		switch {
		case tc.name == "good" || tc.wantErr == "" && tc.name != "parent traversal":
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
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
		dump := filepath.Join(dir, "payram-backup-"+ts+"-3.12.0-to-3.14.0.dump")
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

// entryNames lists the entries of a tar stream.
func entryNames(t *testing.T, stream []byte) []string {
	t.Helper()
	var names []string
	r := tar.NewReader(bytes.NewReader(stream))
	for {
		h, err := r.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatalf("tar stream: %v", err)
		}
		names = append(names, h.Name)
	}
}

// keysRestore describes a restore of a backup that has a keys archive.
type keysRestore struct {
	ledgerExists bool     // the container already has signed-payouts.log (and .size, unless noSizeFile)
	noSizeFile   bool     // ... but not signed-payouts.size
	onlySizeFile bool     // the container has signed-payouts.size but no .log
	exclude      []string // SUPERVISOR_EXCLUDE
	status       string   // supervisorctl status output; "" is the default
	noSupervisor bool     // supervisorctl cannot be run at all
	failExtract  bool     // tar cannot write the keys back
	noKeysFile   bool     // the backup has no keys archive
}

// run restores and returns what tar was given, the runner and the error.
func (k keysRestore) run(t *testing.T) (extracted []byte, runner *fakeRunner, err error) {
	t.Helper()
	mgr, runner, backupPath := newRestoreManager(t, nil)
	if k.exclude != nil {
		mgr.Config.SupervisorExclude = k.exclude
	}
	base := withKeysFolder(t, postgresTools(nil), &extracted)
	runner.handle = func(cmd dbexec.Command, stdin []byte, stdout io.Writer) ([]byte, error) {
		switch step := stepOf(cmd); {
		case step == "test payout ledger":
			if k.ledgerExists && !k.onlySizeFile {
				return nil, nil
			}
			return nil, &mockError{msg: "exit status 1"}
		case step == "test payout ledger size":
			if (k.ledgerExists && !k.noSizeFile) || k.onlySizeFile {
				return nil, nil
			}
			return nil, &mockError{msg: "exit status 1"}
		case step == "tar keys extract" && k.failExtract:
			return []byte("tar: Cannot open: No space left on device"), &mockError{msg: "exit status 2"}
		case strings.HasPrefix(step, "supervisorctl") && k.noSupervisor:
			return []byte("exec: \"supervisorctl\": executable file not found"), &mockError{msg: "exit status 127"}
		case step == "supervisorctl status" && k.status != "":
			io.WriteString(stdout, k.status)
			return nil, nil
		}
		return base(cmd, stdin, stdout)
	}
	if !k.noKeysFile {
		if err := os.WriteFile(KeysArchivePath(backupPath), keysTar(t), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err = mgr.RestoreBackup(context.Background(), backupPath, RestoreOptions{Confirmed: true})
	return extracted, runner, err
}

func TestRestoreKeys_NeverRollsBackThePayoutLedger(t *testing.T) {
	// signed-payouts.log is core's append-only record of payouts already
	// signed. An older copy would let a payout be signed twice.
	extracted, runner, err := keysRestore{ledgerExists: true}.run(t)
	if err != nil {
		t.Fatal(err)
	}
	names := entryNames(t, extracted)
	for _, n := range names {
		if n == "keys/signed-payouts.log" || n == "keys/signed-payouts.size" {
			t.Fatalf("the payout ledger of the running container must not be overwritten, nor its length record: %v", names)
		}
	}
	for _, want := range []string{"keys/install.key", "keys/wallet.key", "keys/.install-key-in-file"} {
		found := false
		for _, n := range names {
			found = found || n == want
		}
		if !found {
			t.Errorf("%s must still be restored: %v", want, names)
		}
	}
	if got := runner.callsOf("test payout ledger")[0].Cmd.Args; strings.Join(got, " ") != "exec payram-test test -e /root/payram/keys/signed-payouts.log" {
		t.Errorf("the ledger is looked for with %v", got)
	}
}

// signed-payouts.size is core's floor for the ledger's length: it is what
// catches a truncated or swapped ledger. Restoring an older, smaller one over
// the current would lower that floor to the backup's length, so the two files
// are one unit: kept together whichever of them the container has.
func TestRestoreKeys_LedgerAndItsLengthRecordAreOneUnit(t *testing.T) {
	for _, tc := range []struct {
		name string
		k    keysRestore
	}{
		{"both files exist", keysRestore{ledgerExists: true}},
		{"the log exists, the length record does not", keysRestore{ledgerExists: true, noSizeFile: true}},
		{"only the length record exists", keysRestore{ledgerExists: true, onlySizeFile: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extracted, _, err := tc.k.run(t)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range entryNames(t, extracted) {
				if n == "keys/signed-payouts.log" || n == "keys/signed-payouts.size" {
					t.Errorf("%s must not be restored over the container's own ledger unit", n)
				}
			}
		})
	}
}

func TestRestoreKeys_LedgerComesBackOnlyWhereThereIsNoneToRollBack(t *testing.T) {
	// A fresh container being restored from a backup has no ledger yet: the
	// archive's copy is the only one there is.
	extracted, _, err := keysRestore{}.run(t)
	if err != nil {
		t.Fatal(err)
	}
	if string(extracted) != string(keysTar(t)) {
		t.Error("with no ledger (and no length record) in the container the archive is streamed unchanged")
	}
}

func TestRestoreKeys_SigningProgramsAreStoppedWhateverTheExcludeListSays(t *testing.T) {
	var status strings.Builder
	for _, p := range container.SigningPrograms {
		status.WriteString(p + "   RUNNING   pid 20, uptime 1:00:00\n")
	}
	status.WriteString("postgres   RUNNING   pid 9, uptime 1:00:00\n")
	_, runner, err := keysRestore{
		ledgerExists: true,
		exclude:      append([]string{"postgres"}, container.SigningPrograms...),
		status:       status.String(),
	}.run(t)
	if err != nil {
		t.Fatal(err)
	}
	stop := strings.Join(runner.callsOf("supervisorctl stop")[0].Cmd.Args, " ")
	for _, p := range container.SigningPrograms {
		if !strings.Contains(stop, p) {
			t.Errorf("%s keeps running during the keys restore: %s", p, stop)
		}
	}
	if strings.Contains(stop, "postgres") {
		t.Errorf("the database must keep running: %s", stop)
	}
	start := strings.Join(runner.callsOf("supervisorctl start")[0].Cmd.Args, " ")
	for _, p := range container.SigningPrograms {
		if !strings.Contains(start, p) {
			t.Errorf("%s is not started again: %s", p, start)
		}
	}
}

func TestRestoreKeys_RefusedWhileSigningProgramsCannotBeStopped(t *testing.T) {
	_, runner, err := keysRestore{ledgerExists: true, noSupervisor: true}.run(t)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("a keys restore without a way to stop the signers must refuse before changing anything: %v", err)
	}
	for _, step := range runner.steps() {
		if step == "psql restore" || step == "tar keys extract" {
			t.Errorf("%s ran although the signing programs could not be stopped: %v", step, runner.steps())
		}
	}
}

func runningPrograms(names ...string) string {
	var status strings.Builder
	for _, name := range names {
		status.WriteString(name + "   RUNNING   pid 20, uptime 1:00:00\n")
	}
	return status.String()
}

// With keys to restore the exclude list is not consulted at all: a signing
// program core adds later must not be excludable by accident.
func TestRestoreKeys_ExcludeListIsIgnoredWhileKeysAreRestored(t *testing.T) {
	_, runner, err := keysRestore{
		ledgerExists: true,
		exclude:      []string{"web-ui", "newly-added-signer-processor"},
		status:       runningPrograms("web-ui", "newly-added-signer-processor", "account-processor", "postgres"),
	}.run(t)
	if err != nil {
		t.Fatal(err)
	}
	stop := strings.Join(runner.callsOf("supervisorctl stop")[0].Cmd.Args, " ")
	for _, want := range []string{"web-ui", "newly-added-signer-processor", "account-processor"} {
		if !strings.Contains(stop, want) {
			t.Errorf("%s keeps running during a keys restore: %s", want, stop)
		}
	}
	if strings.Contains(stop, "postgres") {
		t.Errorf("the database keeps running: %s", stop)
	}
}

// Without keys to restore the exclude list is honoured, as it always was.
func TestRestore_ExcludeListIsHonouredWhenThereAreNoKeysToRestore(t *testing.T) {
	_, runner, err := keysRestore{
		noKeysFile: true,
		exclude:    []string{"web-ui"},
		status:     runningPrograms("web-ui", "account-processor", "postgres"),
	}.run(t)
	if err != nil {
		t.Fatal(err)
	}
	stop := strings.Join(runner.callsOf("supervisorctl stop")[0].Cmd.Args, " ")
	if strings.Contains(stop, "web-ui") || !strings.Contains(stop, "account-processor") {
		t.Errorf("stop = %s: web-ui is excluded, the rest is stopped", stop)
	}
}

// The database was restored but its keys were not: nothing may sign on it as
// it is. The signing programs stay stopped, and the message says so and how to
// start them; the other programs start again.
func TestRestoreKeys_FailedKeysRestoreLeavesTheSigningProgramsStopped(t *testing.T) {
	_, runner, err := keysRestore{
		ledgerExists: true,
		failExtract:  true,
		status:       runningPrograms("web-ui", "account-processor", "erc20-sweep-approval-processor", "postgres"),
	}.run(t)
	var restoreErr *dbexec.RestoreError
	if !asRestoreError(err, &restoreErr) {
		t.Fatalf("err = %v", err)
	}
	starts := runner.callsOf("supervisorctl start")
	if len(starts) != 1 {
		t.Fatalf("the programs that may run start again, once: %v", starts)
	}
	started := strings.Join(starts[0].Cmd.Args, " ")
	if !strings.Contains(started, "web-ui") {
		t.Errorf("programs that do not sign start again: %s", started)
	}
	for _, p := range container.SigningPrograms {
		if strings.Contains(started, p) {
			t.Errorf("%s must stay stopped on a half-restored keys folder: %s", p, started)
		}
	}
	for _, want := range []string{"account-processor", "erc20-sweep-approval-processor", "stopped", "supervisorctl start account-processor erc20-sweep-approval-processor", "--exclude=keys/signed-payouts.log", "--exclude=keys/signed-payouts.size"} {
		if !strings.Contains(restoreErr.Reason, want) {
			t.Errorf("reason misses %q: %s", want, restoreErr.Reason)
		}
	}
	if strings.Contains(restoreErr.Reason, "before starting PayRam") {
		t.Errorf("reason says nothing is running, but the other programs are: %s", restoreErr.Reason)
	}
}

// versionedDocker answers `docker inspect` of a container's image version
// (label|image) and its environment, like Docker does.
func versionedDocker(label, image string) *mockExecutor {
	return &mockExecutor{executeFunc: func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
		for _, arg := range args {
			if strings.Contains(arg, "image.version") {
				return []byte(label + "|" + image + "\n"), nil
			}
		}
		return []byte(`["POSTGRES_HOST=localhost","POSTGRES_PORT=5432","POSTGRES_DATABASE=testdb","POSTGRES_USERNAME=testuser","POSTGRES_PASSWORD=testpass"]`), nil
	}}
}

// Core keeps a marker in the keys folder that the data restored from before
// v3.14 was never cut over, so v3.14 refuses its retired-format secrets
// until `payram fingerprints rebuild` has run as root in the container.
func TestRestore_DumpFromBeforeV314IntoV314TellsToRebuildFingerprints(t *testing.T) {
	for _, tc := range []struct {
		name        string
		backupFile  string // the dump holds the version in "from"
		label       string
		image       string
		wantCommand bool
		ownVersion  bool
	}{
		{"3.12 dump, running 3.14 by label", "payram-backup-20260101-100000-3.12.0-to-3.14.0.dump", "3.14.0", "payramapp/payram:latest", true, false},
		{"3.12 dump, running 3.14 by tag", "payram-backup-20260101-100000-3.12.0-to-3.14.0.dump", "", "payramapp/payram:3.14.1", true, false},
		{"3.14 dump, running 3.14", "payram-backup-20260101-100000-3.14.0-to-3.14.1.dump", "3.14.1", "payramapp/payram:3.14.1", false, false},
		{"3.12 dump, running 3.12", "payram-backup-20260101-100000-3.11.0-to-3.12.0.dump", "3.12.0", "payramapp/payram:3.12.0", false, false},
		{"running version cannot be told", "payram-backup-20260101-100000-3.12.0-to-3.14.0.dump", "", "payramapp/payram:develop", false, false},
		{"3.12 dump, going back to 3.12", "payram-backup-20260101-100000-3.12.0-to-3.14.0.dump", "3.14.0", "payramapp/payram:3.14.0", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The restore runs the rebuild itself; the note to run it by hand
			// is what is left when that fails.
			mgr, runner, backupPath := newRestoreManager(t, rebuildTools(&mockError{msg: "exit status 1"}, nil))
			named := filepath.Join(filepath.Dir(backupPath), tc.backupFile)
			if err := os.Rename(backupPath, named); err != nil {
				t.Fatal(err)
			}
			mgr.Executor = versionedDocker(tc.label, tc.image)
			result, err := mgr.RestoreBackup(context.Background(), named, RestoreOptions{Confirmed: true, ForItsOwnVersion: tc.ownVersion})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(runner.callsOf("payram fingerprints rebuild")) == 1; got != tc.wantCommand {
				t.Fatalf("the rebuild ran = %v, want %v (steps %v)", got, tc.wantCommand, runner.steps())
			}
			if got := result.FingerprintsRebuild != ""; got != tc.wantCommand {
				t.Fatalf("FingerprintsRebuild = %q, want a command: %v", result.FingerprintsRebuild, tc.wantCommand)
			}
			if tc.wantCommand {
				for _, want := range []string{"docker exec " + restoreContainer + " /payram fingerprints rebuild", "root"} {
					if !strings.Contains(result.FingerprintsRebuild, want) {
						t.Errorf("the note misses %q: %s", want, result.FingerprintsRebuild)
					}
				}
			}
		})
	}
}

// A restore of a dump from before v3.14 into v3.14 runs the rebuild itself,
// in the container, while PayRam's programs are still stopped, and reports
// core's JSON line. When the command fails the manual note stays.
func TestRestore_DumpFromBeforeV314RunsTheFingerprintsRebuildItself(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rebuildErr error
		wantOK     bool
	}{
		{"the rebuild works", nil, true},
		{"the rebuild fails", &mockError{msg: "exit status 1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, runner, backupPath := newRestoreManager(t, rebuildTools(tc.rebuildErr, map[string]string{"payram-core": "RUNNING"}))
			named := filepath.Join(filepath.Dir(backupPath), "payram-backup-20260101-100000-3.12.0-to-3.14.0.dump")
			if err := os.Rename(backupPath, named); err != nil {
				t.Fatal(err)
			}
			mgr.Executor = versionedDocker("3.14.0", "payramapp/payram:3.14.0")

			result, err := mgr.RestoreBackup(context.Background(), named, RestoreOptions{Confirmed: true})
			if err != nil {
				t.Fatal(err)
			}
			if result.FingerprintsRebuilt == nil || result.FingerprintsRebuilt.OK != tc.wantOK {
				t.Fatalf("FingerprintsRebuilt = %+v, want ok=%v", result.FingerprintsRebuilt, tc.wantOK)
			}
			if tc.wantOK {
				if !strings.HasPrefix(result.FingerprintsRebuilt.Output, rebuildLine) {
					t.Errorf("output = %q", result.FingerprintsRebuilt.Output)
				}
				if result.FingerprintsRebuild != "" {
					t.Errorf("a rebuild that worked leaves no manual step: %s", result.FingerprintsRebuild)
				}
			} else {
				if !strings.Contains(result.FingerprintsRebuild, "/payram fingerprints rebuild") || !strings.Contains(result.FingerprintsRebuild, "root") {
					t.Errorf("a failed rebuild must leave the manual step: %q", result.FingerprintsRebuild)
				}
				if result.FingerprintsRebuilt.Error == "" {
					t.Error("the failure says nothing")
				}
			}
			steps := runner.steps()
			rebuild, restore, start := indexOf(steps, "payram fingerprints rebuild"), indexOf(steps, "psql restore"), indexOf(steps, "supervisorctl start")
			if rebuild < restore || (start >= 0 && rebuild > start) {
				t.Errorf("the rebuild runs after the restore and before PayRam's programs start again: %v", steps)
			}
			if len(runner.callsOf("supervisorctl restart")) != 0 {
				t.Error("the programs are started by the restore, not restarted by the rebuild")
			}
		})
	}
}
