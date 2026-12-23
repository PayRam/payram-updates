package diskspace

import (
	"os"
	"path/filepath"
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
