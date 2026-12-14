package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/payram/payram-updater/internal/logger"
	"github.com/payram/payram-updater/internal/policy"
	"github.com/payram/payram-updater/internal/selfupdate"
)

// updaterLatestFor is how long GET /updater/status reuses the policy's
// updater_latest before fetching the policy again (the dashboard asks on
// every visit; a new updater release is rare). A failed fetch is reused for
// updaterLatestRetryAfter, so an outage does not turn every status poll (the
// CLI follows a self-update every 3s) into a fetch.
const (
	updaterLatestFor        = 10 * time.Minute
	updaterLatestRetryAfter = time.Minute
)

// UpdaterStatusResponse is the body of GET /updater/status.
type UpdaterStatusResponse struct {
	// Version is this updater's release.
	Version string `json:"version"`
	// Latest is the policy's updater_latest ("" when the policy has none or
	// could not be read).
	Latest string `json:"latest"`
	// UpdateAvailable: Latest is a release newer than Version.
	UpdateAvailable bool              `json:"updateAvailable"`
	SelfUpdate      selfupdate.Record `json:"selfUpdate"`
}

// UpdaterUpdateResponse is the body of a POST /updater/update that started.
type UpdaterUpdateResponse struct {
	State     selfupdate.State `json:"state"`
	ToVersion string           `json:"toVersion"`
}

type updaterLatestCache struct {
	mu     sync.Mutex
	latest string    // the last updater_latest read
	err    error     // the last fetch's error (nil when it worked)
	at     time.Time // when the last fetch ended
}

// HandleUpdaterStatus answers GET /updater/status: which updater runs, the
// newest release the policy names, and the last self-update.
func (s *Server) HandleUpdaterStatus() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		latest, err := s.updaterLatestRelease(r.Context(), false)
		if err != nil {
			logger.Warnf("Server", "HandleUpdaterStatus", "Could not read updater_latest from the policy: %v", err)
		}
		writeJSON(w, http.StatusOK, UpdaterStatusResponse{
			Version:         s.config.UpdaterVersion,
			Latest:          latest,
			UpdateAvailable: selfupdate.UpdateAvailable(s.config.UpdaterVersion, latest),
			SelfUpdate:      s.selfUpdate.Status(),
		})
	}
}

// HandleUpdaterUpdate answers POST /updater/update: install the policy's
// updater_latest. Replacing the updater changes what runs as root, so only
// PayRam core (a call signed with the install key, as for the fingerprints
// rebuild) or root's payram-updater command (the CLI token) may ask; the
// address check alone is not enough. Refused with 409 while a PayRam update
// runs, while a self-update runs, or when there is nothing newer to install.
// Every refusal's "error" is a sentence for the merchant; "code" names it.
func (s *Server) HandleUpdaterUpdate() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		if !s.isRootCLIRequest(r) {
			if err := s.verifySignedCall(w, r); err != nil {
				logger.Warnf("Server", "HandleUpdaterUpdate", "Refused a self-update call: %v", err)
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": callRefused, "code": "CALL_REFUSED"})
				return
			}
		}
		// Holding the update slot while the self-update is recorded as
		// running means no PayRam update can start in between.
		if err := s.claimUpgradeSlot(); err != nil {
			writeUpdaterConflict(w, err)
			return
		}
		defer s.releaseUpgradeSlot()
		if job, err := s.jobStore.LoadLatest(); err == nil && job != nil && job.IsActive() {
			writeUpdaterConflict(w, errUpgradeBusy)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.config.FetchTimeoutSeconds)*time.Second)
		defer cancel()
		latest, err := s.updaterLatestRelease(ctx, true)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error": sentence(fmt.Sprintf("could not read the latest updater release from the policy: %v", err)),
				"code":  "POLICY_UNAVAILABLE",
			})
			return
		}
		record, err := s.selfUpdate.Begin(latest)
		switch {
		case err == nil:
		case errors.Is(err, selfupdate.ErrRunning), errors.Is(err, selfupdate.ErrNotNewer):
			writeUpdaterConflict(w, err)
			return
		case errors.Is(err, selfupdate.ErrBadTag):
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": sentence(err.Error()), "code": "POLICY_UNAVAILABLE"})
			return
		default:
			// The state file could not be written: nothing was started.
			logger.Error("Server", "HandleUpdaterUpdate", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": sentence(fmt.Sprintf("the updater could not record the self-update, so it did not start: %v", err)),
				"code":  "STATE_UNAVAILABLE",
			})
			return
		}
		writeJSON(w, http.StatusAccepted, UpdaterUpdateResponse{State: record.State, ToVersion: record.ToVersion})
	}
}

// updaterLatestRelease is the policy's updater_latest; fresh skips the cache
// (a self-update installs what the policy names now). On a failed fetch it
// returns the last value read with the error. The fetch runs outside the
// lock, so a slow policy server never holds other callers.
func (s *Server) updaterLatestRelease(ctx context.Context, fresh bool) (string, error) {
	c := &s.updaterLatest
	c.mu.Lock()
	if !fresh && !c.at.IsZero() {
		age := time.Since(c.at)
		if (c.err == nil && age < updaterLatestFor) || (c.err != nil && age < updaterLatestRetryAfter) {
			latest, err := c.latest, c.err
			c.mu.Unlock()
			return latest, err
		}
	}
	c.mu.Unlock()

	timeout := time.Duration(s.config.FetchTimeoutSeconds) * time.Second
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	data, err := policy.NewClient(timeout).Fetch(fetchCtx, s.config.PolicyURL)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.err = time.Now(), err
	if err == nil {
		c.latest = strings.TrimSpace(data.UpdaterLatest)
	}
	return c.latest, err
}

func writeUpdaterConflict(w http.ResponseWriter, err error) {
	code := "UPDATE_RUNNING"
	switch {
	case errors.Is(err, selfupdate.ErrRunning), errors.Is(err, errSelfUpdating):
		code = "SELF_UPDATE_RUNNING"
	case errors.Is(err, selfupdate.ErrNotNewer):
		code = "UP_TO_DATE"
	case errors.Is(err, errShuttingDown):
		code = "SHUTTING_DOWN"
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": sentence(err.Error()), "code": code})
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed.", "code": "METHOD_NOT_ALLOWED"})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
