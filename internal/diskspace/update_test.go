package diskspace

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestForUpdate(t *testing.T) {
	const gb = int64(1) << 30
	for name, tc := range map[string]struct {
		bytes                int64
		wantDB, wantBackupGB float64
	}{
		"1.5 times the database": {10 * gb, 10, 15},
		"at least 1 GB":          {gb / 2, 0.5, 1},
		"size not known":         {0, 0, 2},
		"negative size":          {-1, 0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			need := ForUpdate("/backups", tc.bytes)
			if need.DatabaseGB != tc.wantDB || need.BackupGB != tc.wantBackupGB {
				t.Fatalf("need = %+v", need)
			}
			want := []SpaceRequirement{
				{"/backups", tc.wantBackupGB, "Backup directory", true},
				{"/var/lib/docker", 4, "Docker storage", false},
				{"/", 0.5, "System root", true},
			}
			if len(need.Requirements) != len(want) {
				t.Fatalf("requirements = %+v", need.Requirements)
			}
			for n := range want {
				if need.Requirements[n] != want[n] {
					t.Errorf("requirement %d = %+v, want %+v", n, need.Requirements[n], want[n])
				}
			}
		})
	}
}

func TestCheckAvailableSpace_FoldersOnOneDiskShareItsID(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	results, _ := CheckAvailableSpace([]SpaceRequirement{{Path: dir}, {Path: sub}})
	if results[0].Disk == 0 || results[0].Disk != results[1].Disk {
		t.Fatalf("disks %d and %d, want the same one", results[0].Disk, results[1].Disk)
	}
}

// Volumes of one pool have a device number each and share the pool's free
// space: they count as one disk. The same free space on a disk of another size
// is a coincidence.
func TestCheckAvailableSpace_VolumesOfOnePoolAreOneDisk(t *testing.T) {
	oldStatfs, oldDevice := statfs, deviceOf
	t.Cleanup(func() { statfs, deviceOf = oldStatfs, oldDevice })
	type volume struct{ total, free uint64 }
	for name, tc := range map[string]struct {
		volumes []volume
		want    []uint64
	}{
		"one pool":          {[]volume{{100, 59}, {100, 59}, {100, 59}}, []uint64{1, 1, 1}},
		"a pool and a disk": {[]volume{{100, 59}, {40, 20}, {100, 59}}, []uint64{1, 2, 1}},
		"other free space":  {[]volume{{100, 59}, {100, 58}}, []uint64{1, 2}},
		"other size":        {[]volume{{100, 59}, {200, 59}}, []uint64{1, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var requirements []SpaceRequirement
			sizes := map[string]volume{}
			for n, v := range tc.volumes {
				path := filepath.Join(dir, string(rune('a'+n)))
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				sizes[path] = v
				requirements = append(requirements, SpaceRequirement{Path: path})
			}
			device := uint64(0)
			deviceOf = func(*syscall.Stat_t) uint64 { device++; return device }
			statfs = func(path string, stat *syscall.Statfs_t) error {
				stat.Bsize, stat.Blocks, stat.Bavail = 4096, sizes[path].total, sizes[path].free
				return nil
			}
			results, _ := CheckAvailableSpace(requirements)
			for n, r := range results {
				if r.Disk != tc.want[n] {
					t.Errorf("volume %d is on disk %d, want %d", n, r.Disk, tc.want[n])
				}
			}
		})
	}
}
