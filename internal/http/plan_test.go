package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
)

// minimalManifest is a valid manifest JSON that satisfies the manifest client.
const minimalManifest = `{
  "image": {"repo": "payramapp/payram"},
  "defaults": {"container_name": "payram-core", "restart_policy": "unless-stopped", "ports": [], "volumes": []}
}`

// buildPolicyFile writes a policy file and returns its path.
// releases should include every version that might be used as a cap.
// breakpoints and stopPoints are slices of maps with keys: version, reason, docs.
func buildPolicyFile(t *testing.T, latest string, releases []string, breakpoints []map[string]string) string {
	return buildPolicyFileWithStopPoints(t, latest, releases, breakpoints, nil)
}

// buildPolicyFileWithStopPoints is like buildPolicyFile but also accepts stop_points.
func buildPolicyFileWithStopPoints(t *testing.T, latest string, releases []string, breakpoints []map[string]string, stopPoints []map[string]string) string {
	t.Helper()
	type entry struct {
		Version string `json:"version"`
		Reason  string `json:"reason"`
		Docs    string `json:"docs,omitempty"`
	}
	type pol struct {
		Latest      string   `json:"latest"`
		Releases    []string `json:"releases"`
		Breakpoints []entry  `json:"breakpoints"`
		StopPoints  []entry  `json:"stop_points"`
	}

	toEntries := func(ms []map[string]string) []entry {
		out := make([]entry, 0, len(ms))
		for _, m := range ms {
			out = append(out, entry{Version: m["version"], Reason: m["reason"], Docs: m["docs"]})
		}
		return out
	}

	p := pol{
		Latest:      latest,
		Releases:    releases,
		Breakpoints: toEntries(breakpoints),
		StopPoints:  toEntries(stopPoints),
	}

	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal policy: %v", err)
	}
	f := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(f, data, 0600); err != nil {
		t.Fatalf("write policy: %v", err)
	}
	return f
}

// buildManifestFile writes a minimal manifest file and returns its path.
func buildManifestFile(t *testing.T) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(f, []byte(minimalManifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return f
}

// newTestServer builds a minimal Server wired to local policy/manifest files.
func newTestServer(t *testing.T, policyPath, manifestPath string) *Server {
	t.Helper()
	cfg := &config.Config{
		PolicyURL:           policyPath,
		RuntimeManifestURL:  manifestPath,
		FetchTimeoutSeconds: 5,
	}
	return &Server{config: cfg}
}

// TestPlanUpgrade_BreakpointCapping covers the full breakpoint logic in DASHBOARD mode.
func TestPlanUpgrade_BreakpointCapping(t *testing.T) {
	// Releases available in the policy. Ordered arbitrarily — code must sort by semver.
	releases := []string{"1.7.0", "1.7.5", "1.7.9", "1.8.0", "1.9.0", "1.9.9", "2.0.0"}
	breakpoints := []map[string]string{
		{"version": "1.8.0", "reason": "Breaking change at 1.8.0.", "docs": "https://docs.example.com/1.8.0"},
		{"version": "2.0.0", "reason": "Breaking change at 2.0.0.", "docs": "https://docs.example.com/2.0.0"},
	}

	tests := []struct {
		name              string
		currentVersion    string // empty = caller did not provide it
		requestedTarget   string
		wantState         jobs.JobState
		wantFailureCode   string
		wantResolved      string
		wantSteppingStone string // non-empty when a two-hop chain is expected
	}{
		// --- below stepping stone: chain through stepping stone to breakpoint in one job ---
		{
			name:              "1.7.5 to 1.9.9: chains through 1.7.9 (stepping stone) to 1.8.0 (breakpoint)",
			currentVersion:    "1.7.5",
			requestedTarget:   "1.9.9",
			wantState:         jobs.JobStateReady,
			wantResolved:      "1.8.0",
			wantSteppingStone: "1.7.9",
		},
		{
			name:              "1.7.0 to latest (1.9.9): chains through 1.7.9 to 1.8.0",
			currentVersion:    "1.7.0",
			requestedTarget:   "latest",
			wantState:         jobs.JobStateReady,
			wantResolved:      "1.8.0",
			wantSteppingStone: "1.7.9",
		},
		{
			name:              "1.7.5 to 2.0.0: first breakpoint (1.8.0) wins, chains through 1.7.9",
			currentVersion:    "1.7.5",
			requestedTarget:   "2.0.0",
			wantState:         jobs.JobStateReady,
			wantResolved:      "1.8.0",
			wantSteppingStone: "1.7.9",
		},

		// --- at stepping stone → direct advance through the breakpoint version (no chain) ---
		{
			name:            "1.7.9 to 1.9.9: at stepping stone, advances through 1.8.0 directly",
			currentVersion:  "1.7.9",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.8.0",
		},
		{
			name:            "1.7.9 to 1.8.0: at stepping stone, advances through 1.8.0 directly",
			currentVersion:  "1.7.9",
			requestedTarget: "1.8.0",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.8.0",
		},

		// --- already past first breakpoint, no second crossing → normal upgrade ---
		{
			name:            "1.8.0 to 1.9.9 proceeds normally (no breakpoint crossed)",
			currentVersion:  "1.8.0",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.9.9",
		},
		{
			name:            "1.9.0 to 1.9.9 proceeds normally",
			currentVersion:  "1.9.0",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.9.9",
		},

		// --- below stepping stone before second breakpoint → chain through 1.9.9 to 2.0.0 ---
		{
			name:              "1.9.0 to 2.0.0: chains through 1.9.9 (stepping stone) to 2.0.0 (breakpoint)",
			currentVersion:    "1.9.0",
			requestedTarget:   "2.0.0",
			wantState:         jobs.JobStateReady,
			wantResolved:      "2.0.0",
			wantSteppingStone: "1.9.9",
		},

		// --- at stepping stone before second breakpoint → advance through it ---
		{
			name:            "1.9.9 to 2.0.0: at stepping stone, advances through 2.0.0 directly",
			currentVersion:  "1.9.9",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateReady,
			wantResolved:    "2.0.0",
		},

		// --- already on latest, no upgrade needed ---
		{
			name:            "already on 1.9.9, target 1.9.9 proceeds (no crossing)",
			currentVersion:  "1.9.9",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.9.9",
		},

		// --- the running version is unknown: refused, never a guess ---
		{
			name:            "no currentVersion, targeting 1.8.0 (breakpoint) is refused",
			currentVersion:  "",
			requestedTarget: "1.8.0",
			wantState:       jobs.JobStateFailed,
			wantFailureCode: "CURRENT_VERSION_UNKNOWN",
		},
		{
			name:            "no currentVersion, targeting 1.9.9 is refused",
			currentVersion:  "",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateFailed,
			wantFailureCode: "CURRENT_VERSION_UNKNOWN",
		},
		{
			name:            "a branch build crosses a breakpoint: nothing to compare, stays ready",
			currentVersion:  "develop",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.9.9",
		},
		// --- arm64 builds report "<version>-arm64": the same release, not a pre-release ---
		{
			name:            "1.8.0-arm64 (past the breakpoint) to 1.9.9 goes straight to 1.9.9",
			currentVersion:  "1.8.0-arm64",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.9.9",
		},
		{
			name:            "1.7.9-arm64 (the stepping stone) to 1.9.9 advances through 1.8.0 without re-installing 1.7.9",
			currentVersion:  "1.7.9-arm64",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.8.0",
		},
	}

	manifestPath := buildManifestFile(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policyPath := buildPolicyFile(t, "1.9.9", releases, breakpoints)
			srv := newTestServer(t, policyPath, manifestPath)

			plan := srv.PlanUpgrade(context.Background(), jobs.JobModeDashboard, tt.requestedTarget, tt.currentVersion)

			if plan.State != tt.wantState {
				t.Errorf("State: got %q, want %q (failureCode=%q, message=%q)",
					plan.State, tt.wantState, plan.FailureCode, plan.Message)
			}

			if tt.wantFailureCode != "" && plan.FailureCode != tt.wantFailureCode {
				t.Errorf("FailureCode: got %q, want %q", plan.FailureCode, tt.wantFailureCode)
			}

			if tt.wantResolved != "" && plan.ResolvedTarget != tt.wantResolved {
				t.Errorf("ResolvedTarget: got %q, want %q", plan.ResolvedTarget, tt.wantResolved)
			}

			if plan.SteppingStone != tt.wantSteppingStone {
				t.Errorf("SteppingStone: got %q, want %q", plan.SteppingStone, tt.wantSteppingStone)
			}
		})
	}
}

// TestPlanUpgrade_StopPoints covers stop point logic: cap at stepping stone then
// block with MANUAL_UPGRADE_REQUIRED when the user reaches it.
func TestPlanUpgrade_StopPoints(t *testing.T) {
	releases := []string{"1.7.0", "1.7.5", "1.7.9", "1.8.0", "1.9.0", "1.9.9", "2.0.0"}
	stopPoints := []map[string]string{
		{"version": "2.0.0", "reason": "Major release: SSH required."},
	}

	tests := []struct {
		name            string
		currentVersion  string
		requestedTarget string
		wantState       jobs.JobState
		wantFailureCode string
		wantResolved    string
	}{
		// below stepping stone → redirect there (same as breakpoint)
		{
			name:            "1.9.0 to 2.0.0 is capped at 1.9.9 (stepping stone before stop point)",
			currentVersion:  "1.9.0",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.9.9",
		},
		// at stepping stone → MANUAL_UPGRADE_REQUIRED (unlike breakpoint which auto-advances)
		{
			name:            "1.9.9 to 2.0.0 requires SSH (at stepping stone for stop point)",
			currentVersion:  "1.9.9",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateFailed,
			wantFailureCode: "MANUAL_UPGRADE_REQUIRED",
		},
		// not crossing the stop point → proceeds normally
		{
			name:            "1.9.0 to 1.9.9 proceeds normally (stop point not crossed)",
			currentVersion:  "1.9.0",
			requestedTarget: "1.9.9",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.9.9",
		},
		// no currentVersion → refused: the stop point may lie on the way
		{
			name:            "no currentVersion, targeting 2.0.0 (stop point) is refused",
			currentVersion:  "",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateFailed,
			wantFailureCode: "CURRENT_VERSION_UNKNOWN",
		},
		{
			name:            "a branch build crosses a stop point: nothing to compare, stays ready",
			currentVersion:  "develop",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateReady,
			wantResolved:    "2.0.0",
		},
	}

	manifestPath := buildManifestFile(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policyPath := buildPolicyFileWithStopPoints(t, "2.0.0", releases, nil, stopPoints)
			srv := newTestServer(t, policyPath, manifestPath)

			plan := srv.PlanUpgrade(context.Background(), jobs.JobModeDashboard, tt.requestedTarget, tt.currentVersion)

			if plan.State != tt.wantState {
				t.Errorf("State: got %q, want %q (failureCode=%q, message=%q)",
					plan.State, tt.wantState, plan.FailureCode, plan.Message)
			}
			if tt.wantFailureCode != "" && plan.FailureCode != tt.wantFailureCode {
				t.Errorf("FailureCode: got %q, want %q", plan.FailureCode, tt.wantFailureCode)
			}
			if tt.wantResolved != "" && plan.ResolvedTarget != tt.wantResolved {
				t.Errorf("ResolvedTarget: got %q, want %q", plan.ResolvedTarget, tt.wantResolved)
			}
		})
	}
}

// TestPlanUpgrade_MixedGates verifies that when a breakpoint and a stop point both
// exist, the lowest-version gate wins and its specific behaviour applies.
func TestPlanUpgrade_MixedGates(t *testing.T) {
	// breakpoint at 1.8.0 (auto-advance), stop point at 2.0.0 (SSH required)
	releases := []string{"1.7.9", "1.8.0", "1.9.9", "2.0.0"}
	breakpoints := []map[string]string{
		{"version": "1.8.0", "reason": "Step through 1.8.0."},
	}
	stopPoints := []map[string]string{
		{"version": "2.0.0", "reason": "SSH required for 2.0.0."},
	}
	manifestPath := buildManifestFile(t)

	tests := []struct {
		name            string
		currentVersion  string
		requestedTarget string
		wantState       jobs.JobState
		wantFailureCode string
		wantResolved    string
	}{
		// breakpoint (1.8.0) is lower → auto-advance wins
		{
			name:            "1.7.9 to 2.0.0: lowest gate is breakpoint 1.8.0, auto-advances through it",
			currentVersion:  "1.7.9",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateReady,
			wantResolved:    "1.8.0",
		},
		// past breakpoint, now hits stop point
		{
			name:            "1.9.9 to 2.0.0: lowest gate is stop point 2.0.0, SSH required",
			currentVersion:  "1.9.9",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateFailed,
			wantFailureCode: "MANUAL_UPGRADE_REQUIRED",
		},
		// past both gates
		{
			name:            "2.0.0 to 2.0.0: already on target, no gate",
			currentVersion:  "2.0.0",
			requestedTarget: "2.0.0",
			wantState:       jobs.JobStateReady,
			wantResolved:    "2.0.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policyPath := buildPolicyFileWithStopPoints(t, "2.0.0", releases, breakpoints, stopPoints)
			srv := newTestServer(t, policyPath, manifestPath)

			plan := srv.PlanUpgrade(context.Background(), jobs.JobModeDashboard, tt.requestedTarget, tt.currentVersion)

			if plan.State != tt.wantState {
				t.Errorf("State: got %q, want %q (failureCode=%q, message=%q)",
					plan.State, tt.wantState, plan.FailureCode, plan.Message)
			}
			if tt.wantFailureCode != "" && plan.FailureCode != tt.wantFailureCode {
				t.Errorf("FailureCode: got %q, want %q", plan.FailureCode, tt.wantFailureCode)
			}
			if tt.wantResolved != "" && plan.ResolvedTarget != tt.wantResolved {
				t.Errorf("ResolvedTarget: got %q, want %q", plan.ResolvedTarget, tt.wantResolved)
			}
		})
	}
}

// TestPlanUpgrade_ManualModeIgnoresBreakpoints ensures MANUAL mode bypasses all gate logic.
func TestPlanUpgrade_ManualModeIgnoresBreakpoints(t *testing.T) {
	releases := []string{"1.7.0", "1.7.9", "1.8.0", "1.9.9"}
	breakpoints := []map[string]string{
		{"version": "1.8.0", "reason": "SSH required.", "docs": "https://docs.example.com/1.8.0"},
	}

	tests := []struct {
		name            string
		currentVersion  string
		requestedTarget string
	}{
		{"manual mode: target is a breakpoint", "1.7.9", "1.8.0"},
		{"manual mode: crosses a breakpoint", "1.7.5", "1.9.9"},
		{"manual mode: no currentVersion, target is breakpoint", "", "1.8.0"},
	}

	manifestPath := buildManifestFile(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policyPath := buildPolicyFile(t, "1.9.9", releases, breakpoints)
			srv := newTestServer(t, policyPath, manifestPath)

			plan := srv.PlanUpgrade(context.Background(), jobs.JobModeManual, tt.requestedTarget, tt.currentVersion)

			// MANUAL mode fetches policy on a best-effort basis and continues even
			// on failure, so any non-breakpoint failure (e.g. manifest fetch) would
			// still result in a failed plan — but the failure code must NOT be
			// MANUAL_UPGRADE_REQUIRED.
			if plan.FailureCode == "MANUAL_UPGRADE_REQUIRED" {
				t.Errorf("MANUAL mode should never return MANUAL_UPGRADE_REQUIRED, got it for target %q", tt.requestedTarget)
			}
		})
	}
}

// TestPlanUpgrade_NoBreakpoints confirms normal operation when the policy has no breakpoints.
func TestPlanUpgrade_NoBreakpoints(t *testing.T) {
	releases := []string{"1.0.0", "1.1.0", "1.2.0"}
	manifestPath := buildManifestFile(t)
	policyPath := buildPolicyFile(t, "1.2.0", releases, nil)
	srv := newTestServer(t, policyPath, manifestPath)

	plan := srv.PlanUpgrade(context.Background(), jobs.JobModeDashboard, "1.2.0", "1.0.0")

	if plan.State != jobs.JobStateReady {
		t.Errorf("expected Ready, got %q (%s)", plan.State, plan.Message)
	}
	if plan.ResolvedTarget != "1.2.0" {
		t.Errorf("expected resolvedTarget 1.2.0, got %q", plan.ResolvedTarget)
	}
}

// TestPlanUpgrade_LatestResolution verifies "latest" is resolved from the policy.
func TestPlanUpgrade_LatestResolution(t *testing.T) {
	releases := []string{"1.0.0", "1.1.0", "1.2.0"}
	manifestPath := buildManifestFile(t)
	policyPath := buildPolicyFile(t, "1.2.0", releases, nil)
	srv := newTestServer(t, policyPath, manifestPath)

	plan := srv.PlanUpgrade(context.Background(), jobs.JobModeDashboard, "latest", "1.0.0")

	if plan.State != jobs.JobStateReady {
		t.Errorf("expected Ready, got %q (%s)", plan.State, plan.Message)
	}
	if plan.ResolvedTarget != "1.2.0" {
		t.Errorf("expected resolvedTarget 1.2.0, got %q", plan.ResolvedTarget)
	}
}

// TestHandleUpgradePlan_UsesTheRunningVersionNotTheCallers verifies the HTTP
// handler checks breakpoints and downgrades against the version PayRam runs,
// whatever version the caller claims: a request claiming an old version must
// not slip a downgrade past the check.
func TestHandleUpgradePlan_UsesTheRunningVersionNotTheCallers(t *testing.T) {
	releases := []string{"1.7.0", "1.7.5", "1.7.9", "1.8.0", "1.9.9"}
	breakpoints := []map[string]string{
		{"version": "1.8.0", "reason": "SSH required.", "docs": "https://docs.example.com/1.8.0"},
	}
	manifestPath := buildManifestFile(t)
	policyPath := buildPolicyFile(t, "1.9.9", releases, breakpoints)

	tests := []struct {
		name            string
		running         string // what PayRam reports
		body            string
		wantFailureCode string
		wantResolved    string
	}{
		{
			// 1.7.5 → 1.9.9 with breakpoint at 1.8.0: below stepping stone → chains to 1.8.0 directly
			name:         "crossing breakpoint chains to breakpoint version via API",
			running:      "1.7.5",
			body:         `{"requestedTarget":"1.9.9"}`,
			wantResolved: "1.8.0",
		},
		{
			// 1.7.9 → 1.9.9 with breakpoint at 1.8.0: at stepping stone, advances through 1.8.0
			name:         "at stepping stone via API advances through breakpoint",
			running:      "1.7.9",
			body:         `{"requestedTarget":"1.9.9","currentVersion":"1.9.9"}`,
			wantResolved: "1.8.0",
		},
		{
			// PayRam runs 1.9.9; the caller claims 1.7.0 to get 1.8.0 installed
			name:            "a claimed older version does not allow a downgrade",
			running:         "1.9.9",
			body:            `{"requestedTarget":"1.8.0","currentVersion":"1.7.0"}`,
			wantFailureCode: jobs.FailureTargetNotAllowed,
		},
		{
			// the running version cannot be told: nothing is planned on a guess
			name:            "unknown running version is refused",
			running:         "",
			body:            `{"requestedTarget":"1.9.9"}`,
			wantFailureCode: "CURRENT_VERSION_UNKNOWN",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				PolicyURL:           policyPath,
				RuntimeManifestURL:  manifestPath,
				FetchTimeoutSeconds: 5,
			}
			tmpDir := t.TempDir()
			running := tt.running
			srv := &Server{config: cfg, jobStore: jobs.NewStore(tmpDir), versionLookup: func(context.Context) string { return running }}

			req := httptest.NewRequest(http.MethodPost, "/upgrade/plan", strings.NewReader(tt.body))
			w := httptest.NewRecorder()
			srv.HandleUpgradePlan()(w, req)

			var resp PlanResponse
			if err := json.NewDecoder(w.Result().Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}

			if tt.wantFailureCode != "" {
				if resp.FailureCode != tt.wantFailureCode {
					t.Errorf("FailureCode: got %q, want %q (message: %s)", resp.FailureCode, tt.wantFailureCode, resp.Message)
				}
			}
			if tt.wantResolved != "" {
				if resp.ResolvedTarget != tt.wantResolved {
					t.Errorf("ResolvedTarget: got %q, want %q", resp.ResolvedTarget, tt.wantResolved)
				}
			}
		})
	}
}

// TestHandleUpgradeRun_UsesTheRunningVersionNotTheCallers verifies the
// /upgrade/run handler applies the breakpoint for the version PayRam runs
// before creating a job, ignoring the version the caller claims.
func TestHandleUpgradeRun_UsesTheRunningVersionNotTheCallers(t *testing.T) {
	releases := []string{"1.7.0", "1.7.5", "1.7.9", "1.8.0", "1.9.9"}
	breakpoints := []map[string]string{
		{"version": "1.8.0", "reason": "SSH required.", "docs": "https://docs.example.com/1.8.0"},
	}
	manifestPath := buildManifestFile(t)
	policyPath := buildPolicyFile(t, "1.9.9", releases, breakpoints)

	cfg := &config.Config{
		PolicyURL:           policyPath,
		RuntimeManifestURL:  manifestPath,
		FetchTimeoutSeconds: 5,
	}
	tmpDir := t.TempDir()
	srv := &Server{config: cfg, jobStore: jobs.NewStore(tmpDir), versionLookup: func(context.Context) string { return "1.7.9" }}
	t.Cleanup(func() { srv.upgradeWg.Wait() })

	// 1.7.9 → 1.9.9 with breakpoint at 1.8.0: at stepping stone → redirected to 1.8.0, job created
	// (the claimed 1.8.0 would have skipped the breakpoint).
	body := strings.NewReader(`{"requestedTarget":"1.9.9","currentVersion":"1.8.0"}`)
	req := httptest.NewRequest(http.MethodPost, "/upgrade/run", body)
	w := httptest.NewRecorder()
	srv.HandleUpgradeRun()(w, req)

	var resp RunResponse
	if err := json.NewDecoder(w.Result().Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp.FailureCode != "" {
		t.Errorf("expected no failure, got %q (message: %s)", resp.FailureCode, resp.Message)
	}

	// Confirm a job was created targeting the breakpoint version (1.8.0).
	job, _ := srv.jobStore.LoadLatest()
	if job == nil {
		t.Fatal("expected a job to be created, got nil")
	}
	if job.ResolvedTarget != "1.8.0" {
		t.Errorf("expected job resolvedTarget 1.8.0, got %q", job.ResolvedTarget)
	}
}

// Docker answers too slowly to tell which version PayRam runs, or PayRam is
// stopped. An update a person starts is then refused: installing the newest
// release could skip one that has to be passed first, or one that is only
// installed by hand.
func TestUpgrade_UnknownVersionIsRefusedNotGuessed(t *testing.T) {
	logger.Init() // as the daemon does, before the cases use it at the same time
	gate := []map[string]string{{"version": "3.15.1", "reason": "Has to be passed first."}}
	byHand := []map[string]string{{"version": "3.15.2", "reason": "Has to be installed by hand on the server."}}
	releases := []string{"3.15.0", "3.15.1", "3.15.2"}
	slow, stopped := writeDockerScript(t, "exec sleep 3"), writeDockerScript(t, "exit 0") // stopped: `docker ps` lists nothing
	for name, tc := range map[string]struct{ policyPath, docker string }{
		"slow Docker, a version to pass first": {buildPolicyFile(t, "3.15.2", releases, gate), slow},
		"slow Docker, by hand only":            {buildPolicyFileWithStopPoints(t, "3.15.2", releases, nil, byHand), slow},
		"PayRam is stopped":                    {buildPolicyFile(t, "3.15.2", releases, gate), stopped},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := New(&config.Config{
				PolicyURL: tc.policyPath, RuntimeManifestURL: buildManifestFile(t), FetchTimeoutSeconds: 1,
				StateDir: t.TempDir(), DockerBin: tc.docker, ExecutionMode: "dry-run",
			}, jobs.NewStore(t.TempDir()))
			t.Cleanup(func() { srv.upgradeWg.Wait() })
			for path, handler := range map[string]http.HandlerFunc{"/upgrade/plan": srv.HandleUpgradePlan(), "/upgrade/run": srv.HandleUpgradeRun()} {
				w := httptest.NewRecorder()
				handler(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"requestedTarget":"latest"}`)))
				var resp RunResponse
				if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
					t.Fatal(err)
				}
				if resp.State != string(jobs.JobStateFailed) || resp.FailureCode != "CURRENT_VERSION_UNKNOWN" || !strings.HasSuffix(resp.Message, "Check that PayRam is running, then try again in a minute.") {
					t.Errorf("%s: %+v, want a refusal that says what to do", path, resp)
				}
			}
			if job, _ := srv.jobStore.LoadLatest(); job != nil {
				t.Errorf("an update was started: %+v", job)
			}
			if srv.upgradeRunning.Load() {
				t.Error("the refusal must release the update slot")
			}
		})
	}
}

func writeDockerScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// PayRam takes the connection and never answers, until the time for the lookup
// is used up. Docker is fast, so the version is still read from the label.
func TestHandleUpgradePlan_HangingPayRamIsReadFromItsLabel(t *testing.T) {
	hanging, err := net.Listen("tcp", "127.0.0.1:0") // connections wait in its queue
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hanging.Close() })
	_, port, _ := net.SplitHostPort(hanging.Addr().String())
	docker := writeDockerScript(t, fmt.Sprintf(`case "$1" in
ps) echo '{"ID":"abc","Names":"payram","Image":"payramapp/payram:3.15.0","State":"running"}' ;;
inspect) echo '[{"Id":"abc","Name":"/payram","Image":"sha256:1","Config":{"Image":"payramapp/payram:3.15.0","Labels":{"org.opencontainers.image.version":"3.15.0"}},"HostConfig":{"NetworkMode":"bridge","PortBindings":{"443/tcp":[{"HostIp":"0.0.0.0","HostPort":"%s"}]}}}]' ;;
*) echo '[]' ;;
esac`, port))
	gate := []map[string]string{{"version": "3.15.1", "reason": "Has to be passed first."}}
	srv := New(&config.Config{
		PolicyURL:          buildPolicyFile(t, "3.15.2", []string{"3.15.0", "3.15.1", "3.15.2"}, gate),
		RuntimeManifestURL: buildManifestFile(t), FetchTimeoutSeconds: 1, StateDir: t.TempDir(), DockerBin: docker,
	}, jobs.NewStore(t.TempDir()))

	w := httptest.NewRecorder()
	srv.HandleUpgradePlan()(w, httptest.NewRequest(http.MethodPost, "/upgrade/plan", strings.NewReader(`{"requestedTarget":"latest"}`)))
	var plan UpgradePlan
	if err := json.NewDecoder(w.Body).Decode(&plan); err != nil {
		t.Fatal(err)
	}
	if plan.State != jobs.JobStateReady || plan.ResolvedTarget != "3.15.1" {
		t.Errorf("%+v, want 3.15.1, the version to pass first after the label's 3.15.0", plan)
	}
}
