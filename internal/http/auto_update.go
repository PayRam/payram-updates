package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/payram/payram-updater/internal/autoupdate"
	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/coreclient"
	"github.com/payram/payram-updater/internal/history"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
	"github.com/payram/payram-updater/internal/manifest"
	"github.com/payram/payram-updater/internal/policy"
)

const (
	// autoUpdateDecisionFor is how long GET /auto-update reuses the last
	// decision, so a dashboard left open does not fetch the policy each time.
	autoUpdateDecisionFor = 10 * time.Minute
	// historyTypeSettings marks a change of the updater's own settings.
	historyTypeSettings = "settings"
	// settingsAnswerWithin is how long a saved setting waits for what it means
	// (the policy, PayRam's version). PayRam stops waiting after 30 seconds and
	// then says "not saved" about a setting that is.
	settingsAnswerWithin = 5 * time.Second
)

// errTurnedOff: the merchant turned automatic updates off while one was being
// prepared.
var errTurnedOff = errors.New("automatic updates were turned off")

// autoUpdateCache keeps the last decision. mu makes one check at a time run,
// and is held while it waits for the network and Docker.
type autoUpdateCache struct {
	mu        sync.Mutex
	checkedAt time.Time
	// saved guards decision and the settings and state files. It is only held
	// for moments, never while something slow is asked, so the merchant's
	// switch does not wait for a check. Whoever needs both takes mu first.
	saved    sync.Mutex
	decision *autoupdate.Decision
	// wake makes the loop check at once.
	wake chan struct{}
}

// wakeAutoUpdate is called when an update ended: the next step of the way to
// the newest release, if there is one, does not wait for the hour.
func (s *Server) wakeAutoUpdate() {
	select {
	case s.autoUpdate.wake <- struct{}{}:
	default: // it is about to look, or does not run
	}
}

// AutoUpdateResponse is the body of GET /auto-update and of a settings change.
type AutoUpdateResponse struct {
	Enabled bool `json:"enabled"`
	autoupdate.Decision
	// CheckedAt is when the policy was last read for this answer.
	CheckedAt time.Time `json:"checkedAt,omitzero"`
}

// runAutoUpdateLoop checks whether an update should install by itself, until
// ctx ends: every hour, and at the time a release was promised for, so "installs
// now" is never said for an hour. It always runs: the merchant's setting is read at
// each check, so turning it on or off needs no restart, and while it is off
// nothing is fetched.
func (s *Server) runAutoUpdateLoop(ctx context.Context) {
	for {
		next := time.NewTimer(s.runAutoUpdateCheck(ctx))
		select {
		case <-ctx.Done():
			next.Stop()
			return
		case <-next.C:
		case <-s.autoUpdate.wake:
			next.Stop()
		}
	}
}

// nextAutoUpdateCheck is how long the loop waits after decision.
func nextAutoUpdateCheck(decision autoupdate.Decision, now time.Time) time.Duration {
	if decision.Status == autoupdate.StatusCheckFailed {
		return autoUpdateDecisionFor
	}
	if until := decision.InstallAt.Sub(now); !decision.InstallAt.IsZero() && until < autoupdate.CheckEvery {
		return max(until, time.Second)
	}
	return autoupdate.CheckEvery
}

// runAutoUpdateCheck decides once, starts the update when it is due, and
// returns how long to wait before the next check.
func (s *Server) runAutoUpdateCheck(ctx context.Context) time.Duration {
	if ctx.Err() != nil {
		return autoupdate.CheckEvery
	}
	s.autoUpdate.mu.Lock()
	defer s.autoUpdate.mu.Unlock()

	decision, signed, current := s.decideAutoUpdate(ctx)
	if decision.Status != autoupdate.StatusOff {
		logger.Infof("Server", "runAutoUpdateCheck", "Automatic updates: %s %s %s", decision.Status, decision.Target, decision.Reason)
	}
	if decision.Status != autoupdate.StatusDue {
		return nextAutoUpdateCheck(decision, s.currentTime())
	}
	if err := s.startAutomaticUpdate(ctx, decision, signed, current); errors.Is(err, errTurnedOff) {
		logger.Infof("Server", "runAutoUpdateCheck", "The automatic update to %s was not started: %v", decision.Target, err)
		return autoupdate.CheckEvery
	} else if err != nil {
		decision = autoupdate.Decision{
			Status: autoupdate.StatusCheckFailed,
			Target: decision.Target,
			Reason: fmt.Sprintf("The update to %s could not be prepared, so nothing was changed. It is tried again within an hour.", decision.Target),
		}
		logger.Warnf("Server", "runAutoUpdateCheck", "The automatic update to %s was not started: %v; it is checked again in %s", decision.Target, err, autoUpdateDecisionFor)
		s.autoUpdate.saved.Lock()
		s.autoUpdate.decision = &decision
		s.autoUpdate.saved.Unlock()
	}
	return nextAutoUpdateCheck(decision, s.currentTime())
}

// decideAutoUpdate gathers what the decision depends on, decides, and saves
// the new state. The caller holds autoUpdate.mu. It also returns the signed
// policy and the running version the decision was made on.
func (s *Server) decideAutoUpdate(ctx context.Context) (autoupdate.Decision, *policy.Policy, string) {
	statePath := autoupdate.StatePath(s.config.StateDir)
	in := autoupdate.Input{
		Enabled:        s.autoUpdateEnabled(),
		UpdaterVersion: s.config.UpdaterVersion,
		Now:            s.currentTime().UTC(),
	}
	rememberLocked := func(d autoupdate.Decision) autoupdate.Decision {
		if ctx.Err() != nil {
			return d // the asker went away in the middle: not what the next one should see
		}
		s.autoUpdate.decision, s.autoUpdate.checkedAt = &d, in.Now
		return d
	}
	remember := func(d autoupdate.Decision) autoupdate.Decision {
		s.autoUpdate.saved.Lock()
		defer s.autoUpdate.saved.Unlock()
		return rememberLocked(d)
	}
	// PayRam may answer a moment later (it starts with the server), so the next
	// one who asks looks again.
	notAnswering := func(reason string) autoupdate.Decision {
		s.autoUpdate.saved.Lock()
		defer s.autoUpdate.saved.Unlock()
		s.autoUpdate.decision, s.autoUpdate.checkedAt = nil, in.Now
		return autoupdate.Decision{Status: autoupdate.StatusCheckFailed, Reason: reason}
	}
	if !in.Enabled {
		return remember(autoupdate.Decide(in)), nil, ""
	}
	damagedState := func(err error) autoupdate.Decision {
		logger.Error("Server", "decideAutoUpdate", err)
		return autoupdate.Decision{Status: autoupdate.StatusCheckFailed, Reason: fmt.Sprintf("The updater cannot read what it noted about earlier updates, so nothing is installed by itself. Start the update yourself, and delete %s to let automatic updates begin again.", statePath)}
	}
	if _, err := autoupdate.LoadState(statePath); err != nil {
		return remember(damagedState(err)), nil, ""
	}
	job, err := s.jobStore.LoadLatest()
	if err != nil {
		// Without the last update's result nothing may start.
		logger.Error("Server", "decideAutoUpdate", err)
		return remember(autoupdate.Decision{Status: autoupdate.StatusCheckFailed, Reason: "The result of the last update could not be read."}), nil, ""
	}
	in.LastJob = job

	if job == nil || !job.IsActive() {
		timeout := time.Duration(s.config.FetchTimeoutSeconds) * time.Second
		fetchCtx, cancel := context.WithTimeout(ctx, 2*timeout) // the policy and its signature
		defer cancel()
		in.Policy, err = policy.NewClient(timeout).FetchSigned(fetchCtx, s.config.PolicyURL, s.policyKey())
		if errors.Is(err, policy.ErrUntrusted) {
			logger.Warnf("Server", "decideAutoUpdate", "%v", err)
			return remember(autoupdate.Decision{Status: autoupdate.StatusUntrusted, Reason: "The updater could not confirm that the list of versions comes from PayRam, so nothing is installed by itself."}), nil, ""
		}
		if err != nil {
			logger.Error("Server", "decideAutoUpdate", err)
		} else if in.CurrentVersion, err = s.answeringVersion(ctx); errors.Is(err, errDataBeingPutBack) {
			logger.Error("Server", "decideAutoUpdate", err)
			return remember(autoupdate.Decision{Status: autoupdate.StatusCheckFailed, Reason: sentence(err.Error()) + ", so no update is started by itself. Nothing is lost; please contact PayRam support."}), nil, ""
		} else if err != nil {
			// Never on top of a PayRam that is stopped or not answering.
			logger.Warnf("Server", "decideAutoUpdate", "PayRam's version could not be read: %v", err)
			return notAnswering("PayRam is not answering, so no update is started by itself."), nil, ""
		}
	}

	// The merchant may have used the switch while the above was asked, which
	// also changes the state: both are read now, and stay until this is saved.
	s.autoUpdate.saved.Lock()
	defer s.autoUpdate.saved.Unlock()
	in.Enabled = s.autoUpdateEnabled()
	if in.State, err = autoupdate.LoadState(statePath); err != nil {
		return rememberLocked(damagedState(err)), nil, ""
	}
	decision := autoupdate.Decide(in)
	if !reflect.DeepEqual(decision.State, in.State) {
		if err := autoupdate.SaveState(statePath, decision.State); err != nil {
			// Without it the wait could not survive a restart.
			logger.Error("Server", "decideAutoUpdate", err)
			return rememberLocked(autoupdate.Decision{Status: autoupdate.StatusCheckFailed, Target: decision.Target, Reason: "The updater could not save its state, so no update is started by itself."}), nil, ""
		}
	}
	return rememberLocked(decision), in.Policy, in.CurrentVersion
}

// startAutomaticUpdate plans the update as the dashboard's button does, on
// the policy whose signature was checked, and starts it.
func (s *Server) startAutomaticUpdate(ctx context.Context, decision autoupdate.Decision, signed *policy.Policy, current string) error {
	if err := s.claimUpgradeSlot(); err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			s.releaseUpgradeSlot()
		}
	}()
	// The decision was made before the slot was held.
	if last, err := s.jobStore.LoadLatest(); err != nil {
		return err
	} else if last != nil && last.IsActive() {
		return errUpgradeBusy
	}

	planCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	plan := s.planWithPolicy(planCtx, &UpgradePlan{
		Mode:            jobs.JobModeDashboard,
		RequestedTarget: decision.Next,
	}, signed, current)
	if plan.State == jobs.JobStateFailed {
		return fmt.Errorf("%s: %s", plan.FailureCode, plan.Message)
	}
	// The manifest is not signed: of it only the image's name counts here, and
	// planning accepts PayRam's alone. Ports or folders in it are left out.
	plan.Manifest = &manifest.Manifest{Image: plan.Manifest.Image}

	job := newUpgradeJob(plan, jobs.SourceAutomatic)
	if err := s.saveAutomaticJob(job, decision); err != nil {
		return err
	}
	s.jobStore.AppendLog(fmt.Sprintf("Starting automatic update %s: %s to %s", job.JobID, current, plan.ResolvedTarget))
	started = true
	s.startUpgrade(job, plan)
	return nil
}

// saveAutomaticJob saves the job of an automatic update that starts now, unless
// the merchant turned automatic updates off since decision was made.
func (s *Server) saveAutomaticJob(job *jobs.Job, decision autoupdate.Decision) error {
	s.autoUpdate.saved.Lock()
	defer s.autoUpdate.saved.Unlock()
	path := autoupdate.StatePath(s.config.StateDir)
	state, err := autoupdate.LoadState(path)
	if err != nil {
		return err
	}
	// Off and on again leaves its mark in the state: no release is waited for,
	// and this one waits its full time again.
	if !s.autoUpdateEnabled() || state.Target != decision.State.Target {
		return errTurnedOff
	}
	// Counted before it starts: an updater that dies on the way must not try
	// again without end.
	state.Attempts++
	if err := autoupdate.SaveState(path, state); err != nil {
		return err
	}
	return s.jobStore.Save(job)
}

// newUpgradeJob is the job for a plan that is ready to run.
func newUpgradeJob(plan *UpgradePlan, source jobs.Source) *jobs.Job {
	job := jobs.NewJob(fmt.Sprintf("job-%d", time.Now().UnixNano()), plan.Mode, plan.RequestedTarget)
	job.Source = source
	job.ResolvedTarget = plan.ResolvedTarget
	job.State = jobs.JobStateExecuting
	job.Message = "Preparing the update"
	return job
}

// noteUpdateEnded keeps what an ended update means for the automatic ones,
// whoever started it, and makes the next GET /auto-update decide again.
func (s *Server) noteUpdateEnded(job *jobs.Job) {
	s.autoUpdate.mu.Lock()
	defer s.autoUpdate.mu.Unlock()
	s.autoUpdate.saved.Lock()
	defer s.autoUpdate.saved.Unlock()
	s.autoUpdate.decision = nil
	path := autoupdate.StatePath(s.config.StateDir)
	before, err := autoupdate.LoadState(path)
	if err != nil {
		logger.Error("Server", "noteUpdateEnded", err) // left as it is: it blocks automatic updates
		return
	}
	after := before
	switch {
	case job.State == jobs.JobStateFailed:
		after = before.AfterUpdate(job)
	case job.State == jobs.JobStateReady && s.config.ExecutionMode != "dry-run":
		after = before.AfterSuccess(job)
	}
	if reflect.DeepEqual(before, after) {
		return
	}
	if err := autoupdate.SaveState(path, after); err != nil {
		logger.Error("Server", "noteUpdateEnded", err)
	}
}

func (s *Server) autoUpdateSettingsPath() string {
	return filepath.Join(s.config.StateDir, autoupdate.SettingsFile)
}

// autoUpdateEnabled reads the merchant's setting; unreadable means off.
func (s *Server) autoUpdateEnabled() bool {
	settings, err := autoupdate.Load(s.autoUpdateSettingsPath())
	return err == nil && settings.AutoUpdateEnabled
}

func (s *Server) policyKey() string {
	if s.policySigningKey != "" {
		return s.policySigningKey
	}
	return policy.SigningPublicKey
}

// answeringVersion is the version PayRam runs, only when its API answers.
func (s *Server) answeringVersion(ctx context.Context) (string, error) {
	if s.versionLookup != nil {
		if version := s.versionLookup(ctx); version != "" {
			return version, nil
		}
		return "", errors.New("PayRam is not answering")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, time.Duration(s.config.FetchTimeoutSeconds)*time.Second)
	defer cancel()
	name, err := s.discoverContainerName(lookupCtx)
	if err != nil {
		return "", err
	}
	if _, err := coreclient.NewClient(s.currentCoreBaseURL(lookupCtx, name)).Version(lookupCtx); err != nil {
		return "", err
	}
	state, err := container.NewInspector(s.config.DockerBin, logger.StdLogger()).ExtractRuntimeState(lookupCtx, name)
	if err != nil {
		return "", err
	}
	if installerIsPuttingDataBack(state) {
		return "", errDataBeingPutBack
	}
	version, _, err := s.resolveCoreVersion(lookupCtx, name, "")
	return version, err
}

// installerPuttingBackMarker is left by setup_payram.sh (PUTTING_BACK_MARKER,
// in the .payraminfo folder next to the data folder) while it moves PayRam's
// data back after a failed update. If it stays, the data is in two places.
const installerPuttingBackMarker = ".payraminfo/.putting-data-back"

var errDataBeingPutBack = errors.New("an earlier update stopped while it was putting PayRam's data back")

func installerIsPuttingDataBack(state *container.RuntimeState) bool {
	data, ok := container.HostPath(state.Mounts, container.DataDir(state.Env))
	if !ok {
		return false
	}
	_, err := os.Stat(filepath.Join(filepath.Dir(data), installerPuttingBackMarker))
	return !errors.Is(err, os.ErrNotExist) // a marker that cannot be looked at counts as one
}

// HandleAutoUpdate answers GET /auto-update: the setting and where automatic
// updates stand. It never starts one.
func (s *Server) HandleAutoUpdate() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		writeJSON(w, http.StatusOK, s.autoUpdateStatus(r.Context()))
	}
}

func (s *Server) autoUpdateStatus(ctx context.Context) AutoUpdateResponse {
	if !s.autoUpdateEnabled() {
		return s.autoUpdateOff()
	}
	s.autoUpdate.mu.Lock()
	defer s.autoUpdate.mu.Unlock()
	return s.autoUpdateStatusLocked(ctx)
}

// autoUpdateStatusOnceSaved answers a change of the setting. It does not wait
// for a check that runs: that one looks at the setting again by itself.
func (s *Server) autoUpdateStatusOnceSaved(ctx context.Context) AutoUpdateResponse {
	if !s.autoUpdateEnabled() {
		return s.autoUpdateOff()
	}
	if !s.autoUpdate.mu.TryLock() {
		return AutoUpdateResponse{Enabled: true, Decision: autoupdate.Decision{
			Status: autoupdate.StatusCheckFailed,
			Reason: "Automatic updates are on. The updater is still looking for the newest version; look again in a minute.",
		}}
	}
	defer s.autoUpdate.mu.Unlock()
	return s.autoUpdateStatusLocked(ctx)
}

// autoUpdateOff is the answer while automatic updates are off: nothing has to
// be looked up for it.
func (s *Server) autoUpdateOff() AutoUpdateResponse {
	return AutoUpdateResponse{Decision: autoupdate.Decision{Status: autoupdate.StatusOff}, CheckedAt: s.currentTime().UTC()}
}

// autoUpdateStatusLocked needs autoUpdate.mu.
func (s *Server) autoUpdateStatusLocked(ctx context.Context) AutoUpdateResponse {
	s.autoUpdate.saved.Lock()
	last := s.autoUpdate.decision
	s.autoUpdate.saved.Unlock()
	fresh := last != nil && last.Status != autoupdate.StatusOff && s.currentTime().Sub(s.autoUpdate.checkedAt) < autoUpdateDecisionFor
	// An update that started since then is what the merchant wants to see.
	if !fresh || s.upgradeRunning.Load() {
		decision, _, _ := s.decideAutoUpdate(ctx)
		last = &decision
	}
	if !s.autoUpdateEnabled() { // turned off meanwhile
		return s.autoUpdateOff()
	}
	return AutoUpdateResponse{Enabled: true, Decision: *last, CheckedAt: s.autoUpdate.checkedAt}
}

// HandleAutoUpdateSettings answers POST /auto-update/settings
// {"enabled": true|false}. It decides whether software installs itself on
// this server, so only PayRam core (a signed call) or root's payram-updater
// command may ask, as for POST /updater/update.
func (s *Server) HandleAutoUpdateSettings() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		body, err := s.readTrustedCall(w, r)
		if err != nil {
			logger.Warnf("Server", "HandleAutoUpdateSettings", "Refused a settings call: %v", err)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": callRefused, "code": "CALL_REFUSED"})
			return
		}
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if json.Unmarshal(body, &req) != nil || req.Enabled == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Say whether automatic updates are on: {\"enabled\": true} or {\"enabled\": false}.", "code": "INVALID_REQUEST"})
			return
		}
		if err := s.setAutoUpdateEnabled(*req.Enabled); err != nil {
			logger.Error("Server", "HandleAutoUpdateSettings", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "The updater could not save the setting. Nothing was changed. " + autoupdate.NotSavedAdvice(err, autoupdate.StatePath(s.config.StateDir)) + " The reason is in the updater's log: sudo journalctl -u payram-updater", "code": "STATE_UNAVAILABLE"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), settingsAnswerWithin)
		defer cancel()
		writeJSON(w, http.StatusOK, s.autoUpdateStatusOnceSaved(ctx))
	}
}

// setAutoUpdateEnabled saves the setting. It does not wait for a check that
// runs (see autoUpdateCache.saved).
func (s *Server) setAutoUpdateEnabled(enabled bool) error {
	s.autoUpdate.saved.Lock()
	defer s.autoUpdate.saved.Unlock()
	path := s.autoUpdateSettingsPath()
	settings, err := autoupdate.Load(path)
	if err != nil {
		return err
	}
	if settings.AutoUpdateEnabled == enabled {
		return nil
	}
	// Turned on again, a release waits its full time again. Off is saved
	// whatever happens to the wait, so on makes sure of it first.
	statePath := autoupdate.StatePath(s.config.StateDir)
	if enabled {
		if err := autoupdate.ForgetWait(statePath); err != nil {
			return err
		}
	}
	settings.AutoUpdateEnabled = enabled
	if err := autoupdate.Save(path, settings); err != nil {
		return err
	}
	if !enabled {
		if err := autoupdate.ForgetWait(statePath); err != nil {
			logger.Error("Server", "setAutoUpdateEnabled", err)
		}
	}
	s.autoUpdate.decision = nil
	message := "Automatic updates turned off"
	if enabled {
		message = "Automatic updates turned on"
	}
	logger.Infof("Server", "setAutoUpdateEnabled", "%s", message)
	s.recordHistory(history.Event{Type: historyTypeSettings, Status: "succeeded", Message: message})
	return nil
}
