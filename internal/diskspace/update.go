package diskspace

import "time"

// DatabaseSizeTimeout is how long an update and the disk check wait for the
// database to say its size. One limit for both: with two, a slow database gets
// a check that promises what the update then refuses.
const DatabaseSizeTimeout = 10 * time.Second

const (
	bytesPerGB = 1024 * 1024 * 1024

	// unknownDatabaseBackupGB is the room asked for the backup when the
	// database size is not known.
	unknownDatabaseBackupGB = 2.0
)

// UpdateNeed is the free space an update needs. The pre-flight that stops an
// update and the disk check in /upgrade/inspect both use it, so they can never
// disagree about the limits.
type UpdateNeed struct {
	DatabaseGB   float64 // 0 when the size is not known
	BackupGB     float64
	Requirements []SpaceRequirement
}

// ForUpdate is what an update needs for a database of databaseBytes (0 or less:
// not known) that is backed up to backupDir.
func ForUpdate(backupDir string, databaseBytes int64) UpdateNeed {
	need := UpdateNeed{BackupGB: unknownDatabaseBackupGB}
	if databaseBytes > 0 {
		need.DatabaseGB = float64(databaseBytes) / bytesPerGB
		// Require 1.5x database size for backup (accounts for compression variation and safety margin)
		need.BackupGB = max(need.DatabaseGB*1.5, 1.0)
	}
	need.Requirements = []SpaceRequirement{
		{
			Path:          backupDir,
			MinFreeGB:     need.BackupGB,
			PurposeDesc:   "Backup directory",
			FailIfMissing: true,
		},
		{
			Path:          DockerDir,
			MinFreeGB:     4.0, // ~4GB for typical Payram image
			PurposeDesc:   "Docker storage",
			FailIfMissing: false, // Don't fail if custom Docker root
		},
		{
			Path:          "/",
			MinFreeGB:     0.5, // At least 500MB for general operations
			PurposeDesc:   "System root",
			FailIfMissing: true,
		},
	}
	return need
}

// DockerDir is where Docker keeps images unless it was given another folder.
const DockerDir = "/var/lib/docker"
