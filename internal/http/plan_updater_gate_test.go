package http

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/jobs"
)

// v313Policy is a fixture for the min_updater mechanism: a stop point that an
// old updater reads as an ordinary stop point (it ignores the field it does
// not know) and the updater named in min_updater or later passes. It is NOT
// the shipped v3.13 entry: the owner decided (2026-12-05) that old updaters go
// straight through v3.13, so the shipped policy has no stop point for it
// (v313ShippedPolicy, TestPlanUpgrade_TheShippedV313PolicyStopsNoUpdater).
const v313Policy = `{
  "latest": "3.13.0",
  "releases": ["3.10.0", "3.11.2", "3.12.4", "3.13.0"],
  "breakpoints": [],
  "stop_points": [
    {"version": "3.13.0", "reason": "PayRam 3.13 stores its keys differently and needs payram-updater 0.4.0 or later to update to it and to go back safely. Update payram-updater first.", "docs": "https://docs.payram.com/updater", "min_updater": "0.4.0"}
  ]
}`

func gateServer(t *testing.T, updaterVersion string) *Server {
	t.Helper()
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(v313Policy), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Server{config: &config.Config{
		PolicyURL:           policyPath,
		RuntimeManifestURL:  buildManifestFile(t),
		FetchTimeoutSeconds: 5,
		UpdaterVersion:      updaterVersion,
	}}
}

func TestPlanUpgrade_StopPointNamingAMinimumUpdater(t *testing.T) {
	cases := []struct {
		name         string
		updater      string
		current      string
		wantState    jobs.JobState
		wantFailure  string
		wantResolved string
	}{
		// An updater that is new enough passes the stop point.
		{"new updater, on 3.12.4", "v0.4.0", "3.12.4", jobs.JobStateReady, "", "3.13.0"},
		{"newer updater, on 3.12.4", "v0.5.2", "3.12.4", jobs.JobStateReady, "", "3.13.0"},
		{"the minimum itself, written without a v", "0.4.0", "3.12.4", jobs.JobStateReady, "", "3.13.0"},
		{"a developer build", "dev", "3.12.4", jobs.JobStateReady, "", "3.13.0"},
		{"new updater, still far behind", "v0.4.0", "3.10.0", jobs.JobStateReady, "", "3.13.0"},
		// One that is not keeps the stop point's old behaviour, exactly.
		{"old updater, on 3.12.4: SSH required", "v0.3.1", "3.12.4", jobs.JobStateFailed, "MANUAL_UPGRADE_REQUIRED", ""},
		{"old updater, behind: stops at the stepping stone", "v0.3.1", "3.10.0", jobs.JobStateReady, "", "3.12.4"},
		{"unknown version: not trusted", "", "3.12.4", jobs.JobStateFailed, "MANUAL_UPGRADE_REQUIRED", ""},
		{"unreadable version: not trusted", "next", "3.12.4", jobs.JobStateFailed, "MANUAL_UPGRADE_REQUIRED", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := gateServer(t, tc.updater).PlanUpgrade(context.Background(), jobs.JobModeDashboard, "3.13.0", tc.current)
			if plan.State != tc.wantState || plan.FailureCode != tc.wantFailure || plan.ResolvedTarget != tc.wantResolved {
				t.Fatalf("state %s code %q resolved %q (%s), want %s %q %q", plan.State, plan.FailureCode, plan.ResolvedTarget, plan.Message, tc.wantState, tc.wantFailure, tc.wantResolved)
			}
		})
	}
}

func TestPlanUpgrade_StopPointWithoutAMinimumUpdaterStillBlocksEveryUpdater(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	os.WriteFile(policyPath, []byte(`{"latest":"2.0.0","releases":["1.9.9","2.0.0"],"stop_points":[{"version":"2.0.0","reason":"SSH required."}]}`), 0o600)
	srv := &Server{config: &config.Config{PolicyURL: policyPath, RuntimeManifestURL: buildManifestFile(t), FetchTimeoutSeconds: 5, UpdaterVersion: "v9.9.9"}}
	plan := srv.PlanUpgrade(context.Background(), jobs.JobModeDashboard, "2.0.0", "1.9.9")
	if plan.FailureCode != "MANUAL_UPGRADE_REQUIRED" {
		t.Fatalf("a stop point with no min_updater is for everyone: %s %q", plan.State, plan.FailureCode)
	}
}

// v313ShippedPolicy is the policy as shipped for v3.13: no stop point and no
// breakpoint for it, so every updater, old or new, takes a merchant to it with
// one dashboard click. min_updater is not used (an old updater cannot read it,
// and it is only read when an update crosses a stop point).
const v313ShippedPolicy = `{
  "latest": "3.13.0",
  "releases": ["3.10.0", "3.11.2", "3.12.4", "3.13.0"],
  "breakpoints": [],
  "stop_points": []
}`

func TestPlanUpgrade_TheShippedV313PolicyStopsNoUpdater(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(v313ShippedPolicy), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, updater := range []string{"v0.2.3", "v0.3.0", "v0.3.1", "v0.4.0", "dev", "", "next"} {
		t.Run("updater "+updater, func(t *testing.T) {
			srv := &Server{config: &config.Config{PolicyURL: policyPath, RuntimeManifestURL: buildManifestFile(t), FetchTimeoutSeconds: 5, UpdaterVersion: updater}}
			plan := srv.PlanUpgrade(context.Background(), jobs.JobModeDashboard, "3.13.0", "3.12.4")
			if plan.State != jobs.JobStateReady || plan.ResolvedTarget != "3.13.0" || plan.SteppingStone != "" {
				t.Fatalf("state %s code %q resolved %q stone %q (%s)", plan.State, plan.FailureCode, plan.ResolvedTarget, plan.SteppingStone, plan.Message)
			}
		})
	}
}
