package inspect

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/diskspace"
	"github.com/payram/payram-updater/internal/jobs"
)

const testBackups = "/var/lib/payram/backups"

// folder is one measured folder, as the pre-flight measures it.
func folder(path string, disk uint64, freeGB, needGB float64) diskspace.CheckResult {
	return diskspace.CheckResult{Path: path, Disk: disk, AvailableGB: freeGB, RequiredGB: needGB, Sufficient: freeGB >= needGB}
}

func allEnough(results []diskspace.CheckResult) bool {
	for _, r := range results {
		if !r.Sufficient && !(r.PathNotExists && r.Path == diskspace.DockerDir) {
			return false
		}
	}
	return true
}

func TestDiskCheck(t *testing.T) {
	const docker = diskspace.DockerDir
	noDocker := diskspace.CheckResult{Path: docker, RequiredGB: 4, PathNotExists: true, ErrorMessage: "path does not exist"}
	for _, tc := range []struct {
		name    string
		results []diskspace.CheckResult
		want    string
	}{
		{"one disk, plenty", []diskspace.CheckResult{folder(testBackups, 1, 40, 3), folder(docker, 1, 40, 4), folder("/", 1, 40, 0.5)},
			`{"status":"OK","message":"Enough free disk space for the next update: the disk with /var/lib/payram/backups, /var/lib/docker, / has 40.0 GB free and the update needs about 7.5 GB on it.","details":{"path":"/var/lib/docker","freeGB":40,"needGB":7.5}}`},
		{"one disk, each fits alone but not together", []diskspace.CheckResult{folder(testBackups, 1, 6.04, 3), folder(docker, 1, 6.04, 4), folder("/", 1, 6.04, 0.5)},
			`{"status":"WARNING","message":"The next update can start, but may run out of disk space: the disk with /var/lib/payram/backups, /var/lib/docker, / has 6.0 GB free and the update needs about 7.5 GB on it. Old backups in /var/lib/payram/backups can be moved to another machine; keep the newest one there. Unused image layers can be removed with: docker image prune","details":{"path":"/var/lib/docker","freeGB":6,"needGB":7.5}}`},
		{"one folder is short", []diskspace.CheckResult{folder(testBackups, 1, 2.96, 3), folder(docker, 2, 90, 4), folder("/", 2, 90, 0.5)},
			`{"status":"FAILED","message":"The next update will not start, there is not enough free disk space: /var/lib/payram/backups has 2.9 GB free and the update needs 3.0 GB there. Old backups in /var/lib/payram/backups can be moved to another machine; keep the newest one there. See what is full with: df -h","details":{"path":"/var/lib/payram/backups","freeGB":2.9,"needGB":3}}`},
		{"every short folder is named, the tightest in details", []diskspace.CheckResult{folder(testBackups, 1, 2, 3), folder(docker, 2, 1, 4), folder("/", 2, 1, 0.5)},
			`{"status":"FAILED","message":"The next update will not start, there is not enough free disk space: /var/lib/payram/backups has 2.0 GB free and the update needs 3.0 GB there; /var/lib/docker has 1.0 GB free and the update needs 4.0 GB there. Old backups in /var/lib/payram/backups can be moved to another machine; keep the newest one there. Unused image layers can be removed with: docker image prune","details":{"path":"/var/lib/docker","freeGB":1,"needGB":4}}`},
		{"backups on a disk with room", []diskspace.CheckResult{folder(testBackups, 1, 90, 3), folder(docker, 2, 1, 4), folder("/", 2, 1, 0.5)},
			`{"status":"FAILED","message":"The next update will not start, there is not enough free disk space: /var/lib/docker has 1.0 GB free and the update needs 4.0 GB there. Old backups in /var/lib/payram/backups are on another disk, so moving them elsewhere does not help here. Unused image layers can be removed with: docker image prune","details":{"path":"/var/lib/docker","freeGB":1,"needGB":4}}`},
		{"exactly 25% above the need", []diskspace.CheckResult{folder(testBackups, 1, 5, 4), noDocker, folder("/", 2, 50, 0.5)},
			`{"status":"OK","message":"Enough free disk space for the next update: the disk with /var/lib/payram/backups has 5.0 GB free and the update needs about 4.0 GB on it.","details":{"path":"/var/lib/payram/backups","freeGB":5,"needGB":4}}`},
		{"just under 25% above the need", []diskspace.CheckResult{folder(testBackups, 1, 4.99, 4), noDocker, folder("/", 2, 50, 0.5)},
			`{"status":"WARNING","message":"The next update can start, but may run out of disk space: the disk with /var/lib/payram/backups has 4.9 GB free and the update needs about 4.0 GB on it. Old backups in /var/lib/payram/backups can be moved to another machine; keep the newest one there. See what is full with: df -h","details":{"path":"/var/lib/payram/backups","freeGB":4.9,"needGB":4}}`},
		{"no backup folder", []diskspace.CheckResult{{Path: testBackups, RequiredGB: 3, PathNotExists: true, ErrorMessage: "path does not exist"}, folder(docker, 1, 90, 4), folder("/", 1, 90, 0.5)},
			`{"status":"FAILED","message":"The next update will not start: the backup folder /var/lib/payram/backups does not exist. Create it: sudo mkdir -p /var/lib/payram/backups"}`},
		{"a folder that cannot be read", []diskspace.CheckResult{{Path: testBackups, RequiredGB: 3, ErrorMessage: "failed to stat filesystem: permission denied"}, folder(docker, 1, 1, 4), folder("/", 1, 1, 0.5)},
			`null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enough := allEnough(tc.results)
			check := diskCheck(testBackups, tc.results, enough, true)
			// Compared as text: the dashboard gets exactly this.
			got, err := json.Marshal(check)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
			if check == nil {
				return
			}
			if (check.Status == "FAILED") == enough {
				t.Errorf("status %s, but the pre-flight's answer is enough=%v", check.Status, enough)
			}
			for _, never := range []string{"system prune", "container prune", "prune -a", "prune --all", "delete"} {
				if strings.Contains(check.Message, never) {
					t.Errorf("message suggests %q: %s", never, check.Message)
				}
			}
		})
	}
}

// Without the database's size the need is a guess, and the check says so.
func TestDiskCheck_SaysWhenTheNeedIsAGuess(t *testing.T) {
	const guess = " The size of the database could not be read, so 2.0 GB for its backup is a guess. Check again in a few minutes."
	for name, tc := range map[string]struct {
		freeGB      float64
		status, has string
	}{
		"plenty": {40, "WARNING", "The next update can start, but it is not certain that the disk space is enough: the disk with "},
		"tight":  {7, "WARNING", "The next update can start, but may run out of disk space: "},
		"short":  {1, "FAILED", "The next update will not start, there is not enough free disk space: "},
	} {
		results := []diskspace.CheckResult{folder(testBackups, 1, tc.freeGB, 2), folder(diskspace.DockerDir, 1, tc.freeGB, 4)}
		check := diskCheck(testBackups, results, allEnough(results), false)
		if check.Status != tc.status || !strings.HasPrefix(check.Message, tc.has) || !strings.HasSuffix(check.Message, guess) {
			t.Errorf("%s: %+v", name, check)
		}
	}
}

func inspectDisk(t *testing.T, backupDir string, size DatabaseSizeFunc) *InspectResult {
	t.Helper()
	store := jobs.NewStore(t.TempDir())
	return NewInspector(store, writeFakeDocker(t, fakeContainers{"payram": "exited"}), "payram", "http://127.0.0.1:1", "", "", false).
		WithDiskCheck(backupDir, size).Run(context.Background())
}

func fixedSize(bytes int64) DatabaseSizeFunc {
	return func(context.Context, string) (int64, error) { return bytes, nil }
}

// A disk that is too full says so in its check only: PayRam itself is fine.
func TestInspector_FullDiskIsNotABrokenPayRam(t *testing.T) {
	dir := t.TempDir()
	const petabyte = 1 << 50
	without := inspectDisk(t, dir, nil)
	full := inspectDisk(t, dir, fixedSize(petabyte))

	if _, ok := without.Checks["disk"]; ok {
		t.Fatal("no size function, but a disk check")
	}
	check := full.Checks["disk"]
	if check.Status != "FAILED" || check.Details == nil || check.Details.Path != dir || check.Details.NeedGB != 1572864 {
		t.Fatalf("disk check = %+v, details %+v", check, check.Details)
	}
	if full.OverallState != without.OverallState || len(full.Issues) != len(without.Issues) ||
		len(full.Recommendations) != len(without.Recommendations) || full.RecoveryPlaybook != nil {
		t.Errorf("a full disk changed more than its check: %+v", full)
	}
}

// "No action required" next to a disk that will stop the next update is wrong.
func TestInspector_NoActionRequiredNeedsRoom(t *testing.T) {
	inspector := NewInspector(jobs.NewStore(t.TempDir()), "docker", "payram", "", "", "", false)
	for status, want := range map[string]bool{"": true, "OK": true, "WARNING": false, "FAILED": false} {
		result := &InspectResult{OverallState: StateOK, Checks: map[string]CheckResult{}}
		if status != "" {
			result.Checks["disk"] = CheckResult{Status: status}
		}
		inspector.generateRecommendations(result, containerFacts{})
		if hasRecommendation(result, "none") != want || result.OverallState != StateOK {
			t.Errorf("disk %q: recommendations %+v, state %s", status, result.Recommendations, result.OverallState)
		}
	}
}

func shortenDiskTimeouts(t *testing.T, size, check time.Duration) {
	t.Helper()
	oldSize, oldCheck := databaseSizeTimeout, diskCheckTimeout
	databaseSizeTimeout, diskCheckTimeout = size, check
	t.Cleanup(func() { databaseSizeTimeout, diskCheckTimeout = oldSize, oldCheck })
}

func TestDatabaseSizeInTime(t *testing.T) {
	// The pre-flight's limit, or the two could answer differently.
	if databaseSizeTimeout != diskspace.DatabaseSizeTimeout || diskCheckTimeout != databaseSizeTimeout+time.Second {
		t.Fatalf("limits are %v and %v", databaseSizeTimeout, diskCheckTimeout)
	}
	shortenDiskTimeouts(t, 50*time.Millisecond, time.Minute)
	release := make(chan struct{})
	defer close(release)
	for name, tc := range map[string]struct {
		size DatabaseSizeFunc
		want int64
	}{
		"answers": {fixedSize(42), 42},
		"fails":   {func(context.Context, string) (int64, error) { return 7, errors.New("no database") }, 0},
		"hangs and ignores its context": {func(context.Context, string) (int64, error) {
			<-release
			return 7, nil
		}, 0},
	} {
		inspector := (&Inspector{containerName: "payram"}).WithDiskCheck("/", tc.size)
		started := time.Now()
		if got := inspector.databaseSizeInTime(context.Background()); got != tc.want {
			t.Errorf("%s: size %d, want %d", name, got, tc.want)
		}
		if took := time.Since(started); took > 5*time.Second {
			t.Errorf("%s: took %v", name, took)
		}
	}
}

// A folder on a dead network disk can hang: the check is then left out, and
// inspect still answers.
func TestStartDiskCheck_GivesUpOnAHangingDisk(t *testing.T) {
	shortenDiskTimeouts(t, time.Minute, 50*time.Millisecond)
	release := make(chan struct{})
	old := measureFolders
	measureFolders = func(r []diskspace.SpaceRequirement) ([]diskspace.CheckResult, bool) {
		<-release
		return diskspace.CheckAvailableSpace(r)
	}
	t.Cleanup(func() { close(release); measureFolders = old })

	started := time.Now()
	if check := (&Inspector{}).WithDiskCheck(t.TempDir(), fixedSize(1)).startDiskCheck(context.Background())(); check != nil {
		t.Errorf("check = %+v, want none", check)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("inspect waited %v", took)
	}
}

// An answer that came in time counts even when the other checks took longer
// than the disk check may.
func TestStartDiskCheck_KeepsAnAnswerThatCameInTime(t *testing.T) {
	shortenDiskTimeouts(t, time.Minute, 2*time.Second)
	wait := (&Inspector{}).WithDiskCheck(t.TempDir(), fixedSize(1)).startDiskCheck(context.Background())
	time.Sleep(2100 * time.Millisecond)
	if wait() == nil {
		t.Error("the answer was dropped")
	}
}
