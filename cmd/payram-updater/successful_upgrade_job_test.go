package main

import (
	"testing"

	"github.com/payram/payram-updater/internal/jobs"
)

// A successful update's message may carry a line after the fixed words (the
// keys folder line); the restore guard must still see it as successful, and
// an old job with only the fixed words too.
func TestIsSuccessfulUpgradeJob_ToleratesTheLinesAfterTheFixedWords(t *testing.T) {
	cases := []struct {
		message string
		state   jobs.JobState
		want    bool
	}{
		{"Upgrade completed successfully", jobs.JobStateReady, true},
		{"Upgrade completed successfully. The keys folder is in the backup.", jobs.JobStateReady, true},
		{"Upgrade completed successfully. From now on the backup includes the keys folder.", jobs.JobStateReady, true},
		{"Upgrade completed successfully", jobs.JobStateFailed, false},
		{"The update to 3.14.0 did not complete", jobs.JobStateReady, false},
	}
	for _, tc := range cases {
		if got := isSuccessfulUpgradeJob(&jobs.Job{State: tc.state, Message: tc.message}); got != tc.want {
			t.Errorf("%q (%s): got %v, want %v", tc.message, tc.state, got, tc.want)
		}
	}
	if isSuccessfulUpgradeJob(nil) {
		t.Error("no job is not a successful job")
	}
}
