// Package selfupdate lets the updater install a newer release of itself, on
// request (the dashboard's button or `payram-updater self-update`).
//
// It does not install anything itself. It runs the target release's own
// setup_payram_updater.sh, pinned to that release's tag and binary checksum:
// the script already downloads, checksums and test-runs the new binary, keeps
// the previous one, restarts the service and puts the previous binary back
// when the new one does not answer. Before running a byte of it, the release's
// SHA256SUMS must carry a valid signature from ReleasePublicKey and the script
// must match its line there.
//
// The script restarts this process, so it runs outside it (systemd-run on
// Linux, a launchd job on macOS) and writes its exit code to a file. Whichever
// updater is running when that file appears (the new one, or the previous one
// the script put back) records the result.
package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	goversion "github.com/hashicorp/go-version"
	"github.com/payram/payram-updater/internal/atomicfile"
	"github.com/payram/payram-updater/internal/fetch"
	"github.com/payram/payram-updater/internal/logger"
)

// State is where a self-update is. The moves are idle|succeeded|failed ->
// running (Begin) and running -> succeeded|failed (finish); nothing else.
type State string

const (
	StateIdle      State = "idle"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
)

const (
	// DefaultReleaseBaseURL is where release assets are downloaded from
	// (<base>/<tag>/<asset>), the same place setup_payram_updater.sh uses.
	DefaultReleaseBaseURL = "https://github.com/PayRam/payram-updates/releases/download"
	// ScriptAsset is the installer each release publishes next to its binaries.
	ScriptAsset = "setup_payram_updater.sh"
	// SumsAsset and SignatureAsset are the release's checksums and their signature.
	SumsAsset      = "SHA256SUMS"
	SignatureAsset = "SHA256SUMS.sig"

	stateFile = "self-update.json"
	workDir   = "self-update"
	// Files in the work folder: the installer's output, its exit code (written
	// by the wrapper when it ends) and the mark that it was handed to the
	// launcher (written just before).
	logFileName  = "output.log"
	exitFileName = "exit-code"
	launchedFile = "launched"
	// maxAssetSize bounds every download (the script is about 50 KB).
	maxAssetSize = 1 << 20
	// defaultFinishWithin is how long the script has to write its exit code.
	defaultFinishWithin = 20 * time.Minute
	// defaultTargetGrace is how long an updater that already runs the target
	// release waits for the exit code before it records success anyway (the
	// installer ends within about a minute of starting it, or puts the
	// previous release back).
	defaultTargetGrace = 5 * time.Minute
	// installerBusyWait (seconds) bounds the installer's wait for a PayRam
	// update in progress, well inside defaultFinishWithin. None should be
	// running: the update slot refuses PayRam updates during a self-update.
	installerBusyWait = "300"
)

var (
	// ErrRunning: a self-update is already in progress.
	ErrRunning = errors.New("the updater is already updating itself")
	// ErrNotNewer: the target is not newer than this updater (or this is a
	// local build, which has no release version to compare).
	ErrNotNewer = errors.New("no newer updater release to install")
)

// Record is the saved state of the last self-update.
type Record struct {
	State       State      `json:"state"`
	FromVersion string     `json:"fromVersion,omitempty"`
	ToVersion   string     `json:"toVersion,omitempty"`
	Error       string     `json:"error,omitempty"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
}

// LaunchSpec is what a Launcher starts: `bash Script`, its output in
// LogFile, its exit code written to ExitFile when it ends.
type LaunchSpec struct {
	Name     string
	Script   string
	LogFile  string
	ExitFile string
	Env      map[string]string
}

// Launcher starts a LaunchSpec outside the updater's own service, so the
// script's restart of the updater does not stop it. It returns once started.
type Launcher interface {
	Launch(ctx context.Context, spec LaunchSpec) error
}

// Manager owns the self-update state machine.
type Manager struct {
	// StateDir holds self-update.json and the self-update/ work folder.
	StateDir string
	// CurrentVersion is this binary's release ("dev" for a local build).
	CurrentVersion string
	// ReleaseBaseURL defaults to DefaultReleaseBaseURL.
	ReleaseBaseURL string
	// PublicKey defaults to ReleasePublicKey.
	PublicKey string
	// HTTPClient downloads release assets; nil uses a 30s client.
	HTTPClient *http.Client
	// Launcher defaults to the one for this OS.
	Launcher Launcher
	// GOOS and GOARCH name the binary to pin; default to this build's.
	GOOS, GOARCH string
	// FinishWithin, PollEvery: how long and how often to wait for the exit
	// code. TargetGrace: see defaultTargetGrace.
	FinishWithin time.Duration
	PollEvery    time.Duration
	TargetGrace  time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	mu sync.Mutex
}

// NewManager returns a Manager with the production defaults.
func NewManager(stateDir, currentVersion string) *Manager {
	return &Manager{StateDir: stateDir, CurrentVersion: currentVersion}
}

// Status returns the saved state (idle when nothing was ever run).
func (m *Manager) Status() Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.load()
}

// IsRunning reports whether a self-update is in progress.
func (m *Manager) IsRunning() bool {
	return m.Status().State == StateRunning
}

// UpdateAvailable reports whether latest is a release newer than this one.
func UpdateAvailable(current, latest string) bool {
	have, err := goversion.NewVersion(strings.TrimPrefix(strings.TrimSpace(current), "v"))
	if err != nil {
		return false
	}
	want, err := goversion.NewVersion(strings.TrimPrefix(strings.TrimSpace(latest), "v"))
	if err != nil {
		return false
	}
	return want.GreaterThan(have)
}

// Begin moves idle|succeeded|failed -> running for toVersion and starts the
// self-update in the background. The caller makes sure no PayRam update runs.
func (m *Manager) Begin(toVersion string) (Record, error) {
	toVersion = strings.TrimSpace(toVersion)
	m.mu.Lock()
	current := m.load()
	if current.State == StateRunning {
		m.mu.Unlock()
		return current, ErrRunning
	}
	// No updater_latest in the policy is "nothing newer", not a bad tag.
	if toVersion != "" && !ValidTag(toVersion) {
		m.mu.Unlock()
		return current, fmt.Errorf("%w: the release policy names %q", ErrBadTag, toVersion)
	}
	if !UpdateAvailable(m.CurrentVersion, toVersion) {
		m.mu.Unlock()
		return current, fmt.Errorf("%w (this updater is %s, the latest release is %s)", ErrNotNewer, m.CurrentVersion, orNone(toVersion))
	}
	// A result left by an earlier self-update must not be read as this one's.
	if err := m.clearWork(); err != nil {
		m.mu.Unlock()
		return current, err
	}
	started := m.now()
	record := Record{State: StateRunning, FromVersion: m.CurrentVersion, ToVersion: toVersion, StartedAt: &started}
	if err := m.save(record); err != nil {
		m.mu.Unlock()
		return current, err
	}
	m.mu.Unlock()

	logger.Infof("SelfUpdate", "Begin", "Updating the updater from %s to %s", m.CurrentVersion, toVersion)
	go m.run(toVersion)
	return record, nil
}

// Resume picks up a self-update this process did not start (the script
// restarted the updater into the new or the previous release): it waits for
// the script's exit code and records the result. A self-update whose script
// was never handed to the launcher (the updater restarted while it was being
// checked) is recorded as failed at once: nothing will ever finish it.
func (m *Manager) Resume() {
	record := m.Status()
	if record.State != StateRunning {
		return
	}
	if _, err := os.Stat(m.workFile(launchedFile)); err != nil {
		m.finish(StateFailed, fmt.Sprintf("The updater restarted before the update to %s started. Nothing was changed; start it again.", record.ToVersion))
		return
	}
	go m.watch()
}

// run prepares and launches the script, then waits for its result.
func (m *Manager) run(toVersion string) {
	defer func() {
		if r := recover(); r != nil {
			m.finish(StateFailed, fmt.Sprintf("internal error: %v", r))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	spec, err := m.prepare(ctx, toVersion)
	if err == nil {
		err = os.WriteFile(m.workFile(launchedFile), nil, 0o600)
	}
	if err == nil {
		err = m.launcher().Launch(ctx, spec)
	}
	cancel()
	if err != nil {
		logger.Warnf("SelfUpdate", "run", "Self-update to %s did not start: %v", toVersion, err)
		m.finish(StateFailed, fmt.Sprintf("The update to %s did not start: %v. Nothing was changed.", toVersion, err))
		return
	}
	m.watch()
}

// prepare downloads the release's SHA256SUMS, its signature and its script,
// checks them, and writes the script into the work folder. Nothing runs yet.
func (m *Manager) prepare(ctx context.Context, tag string) (LaunchSpec, error) {
	sums, err := m.download(ctx, tag, SumsAsset)
	if err != nil {
		return LaunchSpec{}, err
	}
	signature, err := m.download(ctx, tag, SignatureAsset)
	if err != nil {
		return LaunchSpec{}, fmt.Errorf("%w: %v", ErrBadSignature, err)
	}
	if err := VerifySums(tag, sums, signature, m.publicKey()); err != nil {
		return LaunchSpec{}, err
	}
	listed, err := ParseSums(sums)
	if err != nil {
		return LaunchSpec{}, err
	}
	binary := fmt.Sprintf("payram-updater-%s-%s", m.goos(), m.goarch())
	binarySum, ok := listed[binary]
	if !ok {
		return LaunchSpec{}, fmt.Errorf("release %s has no %s", tag, binary)
	}
	scriptSum, ok := listed[ScriptAsset]
	if !ok {
		return LaunchSpec{}, fmt.Errorf("release %s does not list %s in its SHA256SUMS", tag, ScriptAsset)
	}
	script, err := m.download(ctx, tag, ScriptAsset)
	if err != nil {
		return LaunchSpec{}, err
	}
	if got := sha256.Sum256(script); hex.EncodeToString(got[:]) != scriptSum {
		return LaunchSpec{}, fmt.Errorf("the downloaded %s does not match the release's signed SHA256SUMS", ScriptAsset)
	}

	dir := filepath.Join(m.StateDir, workDir)
	if err := makePrivateDir(dir); err != nil {
		return LaunchSpec{}, err
	}
	spec := LaunchSpec{
		Name:     "payram-updater-self-update",
		Script:   filepath.Join(dir, ScriptAsset),
		LogFile:  m.workFile(logFileName),
		ExitFile: m.workFile(exitFileName),
		Env: map[string]string{
			"PAYRAM_UPDATER_VERSION": tag,
			"PAYRAM_UPDATER_SHA256":  binarySum,
			// The script downloads the binary from where the checked
			// SHA256SUMS came from (on GitHub, the address it uses anyway).
			"PAYRAM_UPDATER_DOWNLOAD_URL": m.assetURL(tag, binary),
			"FORCE_REINSTALL":             "true",
			"SETUP_BUSY_WAIT_SECONDS":     installerBusyWait,
		},
	}
	if err := os.WriteFile(spec.Script, script, 0o700); err != nil {
		return LaunchSpec{}, fmt.Errorf("could not write %s: %w", spec.Script, err)
	}
	return spec, nil
}

// watch waits for the script's exit code (or FinishWithin from the start)
// and records the result. An updater that already runs the target release
// records success when no exit code came within TargetGrace: the installer
// started it and did not put the previous release back.
func (m *Manager) watch() {
	exitFile := m.workFile(exitFileName)
	logFile := m.workFile(logFileName)
	watching := m.now()
	for {
		record := m.Status()
		if record.State != StateRunning {
			return
		}
		if data, err := os.ReadFile(exitFile); err == nil {
			m.finishFromExitCode(record, strings.TrimSpace(string(data)), logFile)
			return
		}
		if sameVersion(m.CurrentVersion, record.ToVersion) && m.now().Sub(watching) >= m.targetGrace() {
			m.finish(StateSucceeded, "")
			return
		}
		if record.StartedAt == nil || m.now().Sub(*record.StartedAt) > m.finishWithin() {
			m.finish(StateFailed, fmt.Sprintf("The update to %s did not finish within %s. %s", record.ToVersion, m.finishWithin(), lastError(logFile)))
			return
		}
		time.Sleep(m.pollEvery())
	}
}

func (m *Manager) finishFromExitCode(record Record, code, logFile string) {
	if code != "0" {
		m.finish(StateFailed, strings.TrimSpace(fmt.Sprintf("The installer stopped (exit code %s); the updater kept or put back %s. %s", code, record.FromVersion, lastError(logFile))))
		return
	}
	if !sameVersion(m.CurrentVersion, record.ToVersion) {
		m.finish(StateFailed, fmt.Sprintf("The installer finished, but this updater is still %s, not %s. Restart it: sudo systemctl restart payram-updater", m.CurrentVersion, record.ToVersion))
		return
	}
	m.finish(StateSucceeded, "")
}

// finish moves running -> succeeded|failed; any other move is refused.
func (m *Manager) finish(state State, message string) {
	if state != StateSucceeded && state != StateFailed {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record := m.load()
	if record.State != StateRunning {
		return
	}
	finished := m.now()
	record.State, record.Error, record.FinishedAt = state, message, &finished
	if err := m.save(record); err != nil {
		logger.Error("SelfUpdate", "finish", err)
		return
	}
	if state == StateFailed {
		logger.Warnf("SelfUpdate", "finish", "Self-update to %s failed: %s", record.ToVersion, message)
	} else {
		logger.Infof("SelfUpdate", "finish", "The updater is now %s", record.ToVersion)
	}
}

func (m *Manager) assetURL(tag, asset string) string {
	return fmt.Sprintf("%s/%s/%s", strings.TrimRight(m.releaseBaseURL(), "/"), tag, asset)
}

func (m *Manager) download(ctx context.Context, tag, asset string) ([]byte, error) {
	url := m.assetURL(tag, asset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	body, err := fetch.Get(m.httpClient(), req, maxAssetSize)
	if err != nil {
		return nil, fmt.Errorf("could not download %s: %w", url, err)
	}
	return body, nil
}

// load reads self-update.json; m.mu is held. Only a missing file is idle: an
// unreadable or damaged one is failed with the reason, so it never hides a
// self-update that ran.
func (m *Manager) load() Record {
	path := filepath.Join(m.StateDir, stateFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Record{State: StateIdle}
	}
	if err != nil {
		return Record{State: StateFailed, Error: fmt.Sprintf("The saved self-update state could not be read (%v). Check the updater's log; starting the self-update again replaces it.", err)}
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil || !knownState(record.State) {
		return Record{State: StateFailed, Error: fmt.Sprintf("The saved self-update state in %s is damaged, so the last result is unknown. Check the updater's log; starting the self-update again replaces it.", path)}
	}
	return record
}

// save writes self-update.json (root only), synced to disk; m.mu is held.
func (m *Manager) save(record Record) error {
	if err := makePrivateDir(m.StateDir); err != nil {
		return err
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(m.StateDir, stateFile), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("could not save the self-update state: %w", err)
	}
	return nil
}

// clearWork removes what an earlier self-update left in the work folder.
func (m *Manager) clearWork() error {
	for _, name := range []string{exitFileName, logFileName, launchedFile} {
		if err := os.Remove(m.workFile(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("could not clear %s: %w", m.workFile(name), err)
		}
	}
	return nil
}

func (m *Manager) workFile(name string) string {
	return filepath.Join(m.StateDir, workDir, name)
}

func knownState(s State) bool {
	switch s {
	case StateIdle, StateRunning, StateSucceeded, StateFailed:
		return true
	}
	return false
}

func sameVersion(a, b string) bool {
	return strings.TrimPrefix(strings.TrimSpace(a), "v") == strings.TrimPrefix(strings.TrimSpace(b), "v")
}

// makePrivateDir creates dir for root only, and tightens one that exists
// (best effort: a filesystem without modes must not stop the self-update).
func makePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("could not create %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)
	return nil
}

// lastError is the installer's last ERROR lines (or its last line).
func lastError(logFile string) string {
	data, err := os.ReadFile(logFile)
	if err != nil {
		return ""
	}
	var errorsSeen []string
	last := ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		last = line
		if strings.Contains(line, "ERROR:") {
			errorsSeen = append(errorsSeen, strings.TrimSpace(line[strings.Index(line, "ERROR:")+len("ERROR:"):]))
		}
	}
	if len(errorsSeen) > 3 {
		errorsSeen = errorsSeen[:3]
	}
	if len(errorsSeen) > 0 {
		return "Installer: " + strings.Join(errorsSeen, " ")
	}
	if last != "" {
		return "Installer: " + last
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "not set"
	}
	return s
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) finishWithin() time.Duration {
	if m.FinishWithin > 0 {
		return m.FinishWithin
	}
	return defaultFinishWithin
}

func (m *Manager) targetGrace() time.Duration {
	if m.TargetGrace > 0 {
		return m.TargetGrace
	}
	return defaultTargetGrace
}

func (m *Manager) pollEvery() time.Duration {
	if m.PollEvery > 0 {
		return m.PollEvery
	}
	return 3 * time.Second
}

func (m *Manager) releaseBaseURL() string {
	if m.ReleaseBaseURL != "" {
		return m.ReleaseBaseURL
	}
	return DefaultReleaseBaseURL
}

func (m *Manager) publicKey() string {
	if m.PublicKey != "" {
		return m.PublicKey
	}
	return ReleasePublicKey
}

func (m *Manager) httpClient() *http.Client {
	if m.HTTPClient != nil {
		return m.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (m *Manager) launcher() Launcher {
	if m.Launcher != nil {
		return m.Launcher
	}
	return SystemLauncher{}
}

func (m *Manager) goos() string {
	if m.GOOS != "" {
		return m.GOOS
	}
	return runtime.GOOS
}

func (m *Manager) goarch() string {
	if m.GOARCH != "" {
		return m.GOARCH
	}
	return runtime.GOARCH
}

// exitCodeWrapper runs the script with its output in $2 and writes its exit
// code to $3 (through a temporary file, so a reader never sees half of it).
const exitCodeWrapper = `bash "$1" >"$2" 2>&1; rc=$?; printf '%s\n' "$rc" >"$3.tmp" && mv -f "$3.tmp" "$3"`

// wrapperArgs is the command a Launcher runs for spec.
func wrapperArgs(spec LaunchSpec) []string {
	return []string{"/bin/bash", "-c", exitCodeWrapper, "payram-updater-self-update", spec.Script, spec.LogFile, spec.ExitFile}
}
