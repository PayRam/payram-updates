package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/dbexec"
	"github.com/payram/payram-updater/internal/dockerexec"
)

// KeysArchiveSuffix ends the name of the keys archive that belongs to a
// database backup: payram-backup-<ts>-<from>-to-<to>.keys.tar next to
// payram-backup-<ts>-<from>-to-<to>.dump.
const KeysArchiveSuffix = ".keys.tar"

// KeysBackupWarning is what the dashboard's backup card shows next to a
// backup that has a keys archive. It is plain text, one paragraph.
const KeysBackupWarning = "This backup is two files: the database dump (.dump) and a keys archive (.keys.tar) next to it. The keys archive holds PayRam's install key and, from v3.14, the wallet key. The database cannot be opened without it, and anyone who has both files can open your hot wallets. Keep both, store them apart from each other, and never send the keys archive to anyone you do not trust, support included. Restoring a backup restores both."

// ErrNoKeysFolder means the container has no keys folder (PayRam v3.12 and
// older keep their key in the environment), so there is nothing to archive.
var ErrNoKeysFolder = errors.New("the container has no keys folder")

// KeysArchive is a keys archive that was written.
type KeysArchive struct {
	Path string
	Size int64
}

// KeysArchivePath is the keys archive that belongs to a database backup. The
// archive is a separate file, never inside the dump: the dump is handed
// around for support and tooling, the keys are not.
func KeysArchivePath(backupPath string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(backupPath, ".dump"), ".sql")
	return base + KeysArchiveSuffix
}

// keysArchiver copies PayRam's keys folder between a running container and
// a file on the host, with tar run inside the container (`docker exec`), so
// no path of the host's mount, and no secret, is ever on a command line.
type keysArchiver struct {
	exec      ContainerExecer
	inspector *DockerInspector
	logger    Logger
}

// ContainerExecer runs a program in a running container, with data flowing in
// and out. dockerexec.Runner is the updater's one way to do it.
type ContainerExecer interface {
	ExecStream(ctx context.Context, container string, stdin io.Reader, stdout io.Writer, argv ...string) (dockerexec.ExecResult, error)
}

// defaultContainerExec is the updater's docker-exec runner.
func defaultContainerExec(dockerBin string, logger Logger) ContainerExecer {
	if dockerBin == "" {
		dockerBin = "docker"
	}
	return &dockerexec.Runner{DockerBin: dockerBin, Logger: logger}
}

// run runs argv in the container. A program that exits non-zero is an error
// (what it wrote to stderr is returned), as it is for every command here.
func (a keysArchiver) run(ctx context.Context, containerName string, stdin io.Reader, stdout io.Writer, argv ...string) (stderr []byte, err error) {
	result, err := a.exec.ExecStream(ctx, containerName, stdin, stdout, argv...)
	if err != nil {
		return result.Stderr, err
	}
	if result.ExitCode != 0 {
		return result.Stderr, fmt.Errorf("exit status %d", result.ExitCode)
	}
	return result.Stderr, nil
}

// containerKeysDirs returns the data directory and keys folder of a container.
func (a keysArchiver) dirs(ctx context.Context, containerName string) (dataDir, keysDir string, err error) {
	env, err := a.inspector.GetContainerEnv(ctx, containerName)
	if err != nil {
		return "", "", err
	}
	list := []string{}
	if dir := env[container.DataDirEnv]; dir != "" {
		list = append(list, container.DataDirEnv+"="+dir)
	}
	return container.DataDir(list), container.KeysDir(list), nil
}

// backUp writes the keys folder of containerName to KeysArchivePath(backupPath):
// mode 0600, written as .partial, read back with archive/tar and only then
// renamed, like the dump. It returns ErrNoKeysFolder when the container has
// none. On any other failure nothing is left behind.
func (a keysArchiver) backUp(ctx context.Context, containerName, backupPath string) (*KeysArchive, error) {
	dataDir, keysDir, err := a.dirs(ctx, containerName)
	if err != nil {
		return nil, err
	}
	if _, err := a.run(ctx, containerName, nil, nil, "test", "-d", keysDir); err != nil {
		return nil, ErrNoKeysFolder
	}

	target := KeysArchivePath(backupPath)
	partial := target + dbexec.PartialSuffix
	f, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("could not create the keys archive: %w", err)
	}
	_ = f.Chmod(0o600)
	fail := func(format string, args ...interface{}) (*KeysArchive, error) {
		f.Close()
		os.Remove(partial)
		return nil, fmt.Errorf(format, args...)
	}

	a.logger.Printf("Archiving the keys folder %s of %s (kept apart from the database backup)", keysDir, containerName)
	// -C <data dir> keys: the archive holds keys/..., whatever the data dir is.
	stderr, runErr := a.run(ctx, containerName, nil, f, "tar", "-C", dataDir, "-cf", "-", container.KeysFolderName)
	if runErr != nil {
		return fail("tar of the keys folder failed in %s: %s", containerName, describeToolFailure(runErr, stderr))
	}
	if err := f.Sync(); err != nil {
		return fail("could not write the keys archive to disk: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(partial)
		return nil, fmt.Errorf("could not write the keys archive to disk: %w", err)
	}
	if _, err := VerifyKeysArchive(partial); err != nil {
		os.Remove(partial)
		return nil, fmt.Errorf("the new keys archive could not be read back: %w", err)
	}
	if err := os.Rename(partial, target); err != nil {
		os.Remove(partial)
		return nil, fmt.Errorf("could not move the finished keys archive into place: %w", err)
	}
	if err := dbexec.SyncDir(filepath.Dir(target)); err != nil {
		os.Remove(target)
		return nil, fmt.Errorf("could not write the backup directory to disk: %w", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	a.logger.Printf("Keys archive written and verified: %s (%d bytes)", target, info.Size())
	return &KeysArchive{Path: target, Size: info.Size()}, nil
}

// PayoutLedgerNote is what a restore's summary says about the payout replay
// ledger, so no message claims the restore wrote it.
const PayoutLedgerNote = "The payout log (" + container.SignedPayoutsLogName + ", with its length record " + container.SignedPayoutsSizeName + ") is never rolled back: it is the record of payouts already signed, and an older copy would let one be signed twice."

// restore extracts a keys archive into containerName's data directory. Files
// the archive holds replace the ones there; files it does not hold are left
// alone. The archive is checked first (VerifyKeysArchive): only keys/... entries
// are ever extracted.
//
// The payout replay ledger is the exception: when the container already has
// one it is left exactly as it is (the archive's copy is dropped from the
// stream), because it only ever grows and the archive's copy is older. It is
// restored only into a container that has none, where there is nothing to
// roll back. keptLedger says the container's own was kept.
//
// The caller has stopped the signing programs; nothing is unlinked under a
// running signer.
func (a keysArchiver) restore(ctx context.Context, containerName, archivePath string) (keptLedger bool, err error) {
	if _, err := VerifyKeysArchive(archivePath); err != nil {
		return false, err
	}
	dataDir, keysDir, err := a.dirs(ctx, containerName)
	if err != nil {
		return false, err
	}
	src, err := os.Open(archivePath)
	if err != nil {
		return false, fmt.Errorf("cannot open the keys archive: %w", err)
	}
	defer src.Close()

	var stream io.Reader = src
	if a.hasPayoutLedger(ctx, containerName, keysDir) {
		filtered, dropped, err := withoutPayoutLedger(src)
		if err != nil {
			return false, fmt.Errorf("could not prepare the keys archive for restoring: %w", err)
		}
		if dropped {
			stream, keptLedger = filtered, true
			a.logger.Printf("Keeping the payout log and its length record in %s as they are: the ledger is never rolled back", path.Join(keysDir, container.SignedPayoutsLogName))
		} else if _, err := src.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
	}

	a.logger.Printf("Restoring the keys folder from %s into %s", archivePath, containerName)
	// -p keeps the modes (the files are 0400/0440/0444 for different owners),
	// and tar run as root in the container restores the owners too.
	stderr, err := a.run(ctx, containerName, stream, nil, "tar", "-C", dataDir, "-xpf", "-")
	if err != nil {
		return false, fmt.Errorf("tar could not extract the keys into %s: %s", containerName, describeToolFailure(err, stderr))
	}
	return keptLedger, nil
}

// hasPayoutLedger says the container holds any file of the payout ledger (the
// log or its length record): the two are one unit, so then neither is
// restored.
func (a *keysArchiver) hasPayoutLedger(ctx context.Context, containerName, keysDir string) bool {
	for _, name := range container.PayoutLedgerFiles {
		if _, err := a.run(ctx, containerName, nil, nil, "test", "-e", path.Join(keysDir, name)); err == nil {
			return true
		}
	}
	return false
}

// withoutPayoutLedger copies a tar stream without the payout ledger's entries
// (the log and its length record). dropped is false when the stream had
// none (the copy is then not needed).
func withoutPayoutLedger(archive io.Reader) (copied io.Reader, dropped bool, err error) {
	var out bytes.Buffer
	writer := tar.NewWriter(&out)
	reader := tar.NewReader(archive)
	skip := map[string]bool{}
	for _, name := range container.PayoutLedgerFiles {
		skip[path.Join(container.KeysFolderName, name)] = true
	}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, err
		}
		if skip[path.Clean(header.Name)] {
			dropped = true
			continue
		}
		if err := writer.WriteHeader(header); err != nil {
			return nil, false, err
		}
		if _, err := io.Copy(writer, reader); err != nil {
			return nil, false, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, false, err
	}
	return &out, dropped, nil
}

func describeToolFailure(err error, stderr []byte) string {
	if text := dbexec.TruncateOutput(stderr); text != "" {
		return text
	}
	return err.Error()
}

// Mode bits of a tar header (octal 04000, 02000 and 01000).
const (
	modeSetuid = 0o4000
	modeSetgid = 0o2000
	modeSticky = 0o1000
)

// VerifyKeysArchive reads a keys archive to its end and checks that it holds
// only the keys folder: every entry is keys or below it, with no absolute
// path, no ".." and no link that could point outside, and no setuid, setgid
// or sticky bit. It returns the number
// of entries. It never returns an entry's content.
func VerifyKeysArchive(archivePath string) (int, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return 0, fmt.Errorf("cannot open the keys archive: %w", err)
	}
	defer f.Close()
	reader := tar.NewReader(f)
	entries := 0
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("the keys archive is damaged or incomplete: %w", err)
		}
		name := path.Clean(header.Name)
		if name != container.KeysFolderName && !strings.HasPrefix(name, container.KeysFolderName+"/") {
			return 0, fmt.Errorf("the keys archive holds %q, which is outside the keys folder", header.Name)
		}
		if strings.Contains(header.Name, "..") {
			return 0, fmt.Errorf("the keys archive holds %q, which is not a plain path", header.Name)
		}
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		default:
			return 0, fmt.Errorf("the keys archive holds %q, which is not a plain file or folder", header.Name)
		}
		// tar -xp, run as root, restores these bits as they are.
		if header.Mode&(modeSetuid|modeSetgid|modeSticky) != 0 {
			return 0, fmt.Errorf("the keys archive holds %q with a setuid, setgid or sticky bit, which no key file has", header.Name)
		}
		if _, err := io.Copy(io.Discard, reader); err != nil {
			return 0, fmt.Errorf("the keys archive is damaged or incomplete: %w", err)
		}
		entries++
	}
	if entries == 0 {
		return 0, errors.New("the keys archive is empty")
	}
	// A tar stream ends with at least two empty blocks. archive/tar reports a
	// stream cut off exactly between two entries as a clean end, so the end
	// marker is checked as well.
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	const endMarker = 1024
	tail := make([]byte, endMarker)
	if info.Size() < endMarker {
		return 0, errors.New("the keys archive is damaged or incomplete: it has no end marker")
	}
	if _, err := f.ReadAt(tail, info.Size()-endMarker); err != nil {
		return 0, fmt.Errorf("the keys archive is damaged or incomplete: %w", err)
	}
	if len(bytes.Trim(tail, "\x00")) != 0 {
		return 0, errors.New("the keys archive is damaged or incomplete: it has no end marker")
	}
	return entries, nil
}

// removeKeysArchive deletes the keys archive that belongs to a database
// backup, for the code that deletes the backup.
func removeKeysArchive(backupPath string) error {
	err := os.Remove(KeysArchivePath(backupPath))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
