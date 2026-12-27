package http

import (
	"context"
	"net/http"
	"time"

	"github.com/payram/payram-updater/internal/logger"
	"github.com/payram/payram-updater/internal/policy"
)

// ReleaseSummary is what a merchant is told about one release. Its texts come
// from the policy file: show them as plain text.
type ReleaseSummary struct {
	Version     string    `json:"version"`
	PublishedAt time.Time `json:"publishedAt,omitzero"`
	// AutoUpdate: the release may install by itself; ManualReason says why not.
	AutoUpdate   bool   `json:"autoUpdate"`
	ManualReason string `json:"manualReason,omitempty"`
	Summary      string `json:"summary,omitempty"`
	NotesURL     string `json:"notesUrl,omitempty"`
	// IsNewer: newer than the version PayRam runs.
	IsNewer bool `json:"isNewer"`
}

// ReleasesResponse is the body of GET /releases, newest release first.
type ReleasesResponse struct {
	CurrentVersion string           `json:"currentVersion"`
	Latest         string           `json:"latest"`
	Releases       []ReleaseSummary `json:"releases"`
}

// HandleReleases answers GET /releases: every release newer than the running
// one, and every older one the policy has notes for (the update history links
// to them).
func (s *Server) HandleReleases() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		timeout := time.Duration(s.config.FetchTimeoutSeconds) * time.Second
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		data, err := policy.NewClient(timeout).Fetch(ctx, s.config.PolicyURL)
		if err != nil {
			logger.Error("Server", "HandleReleases", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "The list of releases could not be read.", "code": "POLICY_UNAVAILABLE"})
			return
		}
		writeJSON(w, http.StatusOK, releasesResponse(data, s.lookupCurrentVersionWith(r.Context(), data.UpdaterAPIInitVersion)))
	}
}

func releasesResponse(data *policy.Policy, current string) ReleasesResponse {
	response := ReleasesResponse{CurrentVersion: current, Latest: data.Latest, Releases: []ReleaseSummary{}}
	all, _ := data.ReleasesBetween("0.0.0", data.Latest)
	for _, version := range all {
		info := data.Info(version)
		newer := isOlderVersion(current, version)
		if !newer && info == (policy.ReleaseInfo{}) {
			continue
		}
		response.Releases = append(response.Releases, ReleaseSummary{
			Version:      version,
			PublishedAt:  info.PublishedAt,
			AutoUpdate:   info.AutoUpdate,
			ManualReason: info.ManualReason,
			Summary:      info.Summary,
			NotesURL:     info.NotesURL,
			IsNewer:      newer,
		})
	}
	return response
}
