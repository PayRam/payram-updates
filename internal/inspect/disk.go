package inspect

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/payram/payram-updater/internal/diskspace"
)

// diskMargin: the disk check warns when less than 25% above the need is free.
const diskMargin = 1.25

// How long the disk check waits for the database size before it assumes one,
// as the pre-flight does, and how long the whole check may take (a folder on a
// network disk that is gone can hang) before it is left out.
var (
	databaseSizeTimeout = diskspace.DatabaseSizeTimeout
	diskCheckTimeout    = databaseSizeTimeout + time.Second
)

// measureFolders is replaced in tests.
var measureFolders = diskspace.CheckAvailableSpace

// DiskDetails are the numbers of the tightest folder in the disk check.
type DiskDetails struct {
	Path   string  `json:"path"`
	FreeGB float64 `json:"freeGB"`
	// NeedGB is what the pre-flight asks for in Path when the check FAILED;
	// otherwise what all folders on Path's disk need together.
	NeedGB float64 `json:"needGB"`
}

// DatabaseSizeFunc is the size in bytes of a container's database.
type DatabaseSizeFunc func(ctx context.Context, containerName string) (int64, error)

// WithDiskCheck makes the inspector say whether the next update has enough
// free disk space for its backup in backupDir and its image.
func (i *Inspector) WithDiskCheck(backupDir string, databaseSize DatabaseSizeFunc) *Inspector {
	i.backupDir = backupDir
	i.databaseSize = databaseSize
	return i
}

// startDiskCheck starts the disk check and returns the function that waits for
// its answer: nil when there is none to give.
func (i *Inspector) startDiskCheck(ctx context.Context) func() *CheckResult {
	if i.backupDir == "" || i.databaseSize == nil {
		return func() *CheckResult { return nil }
	}
	ctx, cancel := context.WithTimeout(ctx, diskCheckTimeout)
	done := make(chan *CheckResult, 1)
	measure := measureFolders
	go func() {
		need := diskspace.ForUpdate(i.backupDir, i.databaseSizeInTime(ctx))
		results, enough := measure(need.Requirements)
		done <- diskCheck(i.backupDir, results, enough, need.DatabaseGB > 0)
	}()
	return func() *CheckResult {
		defer cancel()
		select {
		case check := <-done:
			return check
		case <-ctx.Done():
		}
		// The other checks may have taken longer than the limit: an answer
		// that came in time still counts.
		select {
		case check := <-done:
			return check
		default:
			return nil
		}
	}
}

// databaseSizeInTime is the database size, or 0 (not known) when it cannot be
// read within databaseSizeTimeout.
func (i *Inspector) databaseSizeInTime(ctx context.Context) int64 {
	ctx, cancel := context.WithTimeout(ctx, databaseSizeTimeout)
	defer cancel()
	answer := make(chan int64, 1)
	go func() {
		size, err := i.databaseSize(ctx, i.containerName)
		if err != nil {
			size = 0
		}
		answer <- size
	}()
	select {
	case size := <-answer:
		return size
	case <-ctx.Done():
		return 0
	}
}

// diskCheck turns the pre-flight's own measurements into the check: FAILED when
// the pre-flight would refuse the update (enough is false), WARNING when the
// folders on one disk together need more than is free or leave less than
// diskMargin, else OK. When the database's size is not known, the need is a
// guess: the check says so, and is never OK. A folder that cannot be read gives
// no check.
func diskCheck(backupDir string, results []diskspace.CheckResult, enough, sizeKnown bool) *CheckResult {
	guess := ""
	var disks []diskUse
	var short []diskspace.CheckResult
	for _, r := range results {
		if r.PathNotExists {
			if r.Path == backupDir {
				return &CheckResult{
					Status:  "FAILED",
					Message: fmt.Sprintf("The next update will not start: the backup folder %s does not exist. Create it: sudo mkdir -p %s", backupDir, backupDir),
				}
			}
			continue // Docker keeps its images elsewhere; the pre-flight skips it too
		}
		if r.ErrorMessage != "" {
			return nil
		}
		if r.Path == backupDir && !sizeKnown {
			guess = fmt.Sprintf(" The size of the database could not be read, so %.1f GB for its backup is a guess. Check again in a few minutes.", r.RequiredGB)
		}
		if !r.Sufficient {
			short = append(short, r)
		}
		disks = addToDisk(disks, r)
	}
	if len(disks) == 0 {
		return nil
	}

	if !enough {
		if len(short) == 0 {
			return nil
		}
		tightest := short[0]
		lines := make([]string, len(short))
		for n, r := range short {
			lines[n] = fmt.Sprintf("%s has %.1f GB free and the update needs %.1f GB there", r.Path, floorGB(r.AvailableGB), ceilGB(r.RequiredGB))
			if r.AvailableGB/r.RequiredGB < tightest.AvailableGB/tightest.RequiredGB {
				tightest = r
			}
		}
		return &CheckResult{
			Status:  "FAILED",
			Message: fmt.Sprintf("The next update will not start, there is not enough free disk space: %s. %s%s", strings.Join(lines, "; "), makeRoom(backupDir, disks, short), guess),
			Details: details(tightest.Path, tightest.AvailableGB, tightest.RequiredGB),
		}
	}

	tightest := disks[0]
	for _, d := range disks[1:] {
		if d.freeGB/d.needGB < tightest.freeGB/tightest.needGB {
			tightest = d
		}
	}
	numbers := fmt.Sprintf("the disk with %s has %.1f GB free and the update needs about %.1f GB on it",
		strings.Join(tightest.paths(), ", "), floorGB(tightest.freeGB), ceilGB(tightest.needGB))
	check := &CheckResult{
		Status:  "OK",
		Message: fmt.Sprintf("Enough free disk space for the next update: %s.", numbers),
		Details: details(tightest.neediest().Path, tightest.freeGB, tightest.needGB),
	}
	switch {
	case tightest.freeGB < tightest.needGB*diskMargin:
		check.Status = "WARNING"
		check.Message = fmt.Sprintf("The next update can start, but may run out of disk space: %s. %s%s", numbers, makeRoom(backupDir, disks, tightest.folders), guess)
	case guess != "":
		check.Status = "WARNING"
		check.Message = fmt.Sprintf("The next update can start, but it is not certain that the disk space is enough: %s.%s", numbers, guess)
	}
	return check
}

// diskUse is what an update needs on one disk.
type diskUse struct {
	id      uint64
	freeGB  float64
	needGB  float64 // of all folders together
	folders []diskspace.CheckResult
}

func addToDisk(disks []diskUse, r diskspace.CheckResult) []diskUse {
	for n := range disks {
		if disks[n].id == r.Disk {
			disks[n].needGB += r.RequiredGB
			disks[n].freeGB = min(disks[n].freeGB, r.AvailableGB)
			disks[n].folders = append(disks[n].folders, r)
			return disks
		}
	}
	return append(disks, diskUse{id: r.Disk, freeGB: r.AvailableGB, needGB: r.RequiredGB, folders: []diskspace.CheckResult{r}})
}

func (d diskUse) paths() []string {
	paths := make([]string, len(d.folders))
	for n, f := range d.folders {
		paths[n] = f.Path
	}
	return paths
}

func (d diskUse) neediest() diskspace.CheckResult {
	most := d.folders[0]
	for _, f := range d.folders[1:] {
		if f.RequiredGB > most.RequiredGB {
			most = f
		}
	}
	return most
}

// makeRoom says how to free space for the folders in short, naming only what
// helps on their disks. It never suggests `docker system prune` or any prune
// with -a (they delete the containers and images a switch back needs), nor
// deleting the newest backup.
func makeRoom(backupDir string, disks []diskUse, short []diskspace.CheckResult) string {
	helps := func(path string) bool {
		return slices.ContainsFunc(disks, func(d diskUse) bool {
			return slices.Contains(d.paths(), path) &&
				slices.ContainsFunc(short, func(r diskspace.CheckResult) bool { return r.Disk == d.id })
		})
	}

	var advice []string
	if helps(backupDir) {
		advice = append(advice, fmt.Sprintf("Old backups in %s can be moved to another machine; keep the newest one there.", backupDir))
	} else {
		advice = append(advice, fmt.Sprintf("Old backups in %s are on another disk, so moving them elsewhere does not help here.", backupDir))
	}
	if helps(diskspace.DockerDir) {
		advice = append(advice, "Unused image layers can be removed with: docker image prune")
	} else {
		advice = append(advice, "See what is full with: df -h")
	}
	return strings.Join(advice, " ")
}

func details(path string, freeGB, needGB float64) *DiskDetails {
	return &DiskDetails{Path: path, FreeGB: floorGB(freeGB), NeedGB: ceilGB(needGB)}
}

// One decimal, free space rounded down and the need up: a folder that is just
// short never reads as "3.0 GB free, 3.0 GB needed".
func floorGB(gb float64) float64 { return math.Floor(gb*10) / 10 }
func ceilGB(gb float64) float64  { return math.Ceil(gb*10-1e-6) / 10 }
