package http

import (
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/jobs"
)

// The success message is what the dashboard shows and what the command line
// matches on its start (jobs.UpgradeCompletedMessage). The keys folder line
// is added only when it is true.
func TestUpgradeCompletedMessage_SaysWhatTheBackupHoldsOnlyWhenItIsTrue(t *testing.T) {
	cases := []struct {
		name         string
		startedFrom  string
		target       string
		keysArchived bool
		want         string // "" means the plain message
	}{
		{"3.12 to 3.13: no keys folder existed to archive, later backups will have it", "3.12.4", "3.13.0", false, "From now on the backup includes the keys folder."},
		{"arm64 tags read as their release", "3.12.4-arm64", "3.13.0-arm64", false, "From now on the backup includes the keys folder."},
		{"the archive was taken", "3.13.0", "3.13.1", true, "The keys folder is in the backup."},
		{"an archive taken on the way to 3.13 is named as taken", "3.12.4", "3.13.0", true, "The keys folder is in the backup."},
		{"3.11 to 3.12: nothing to say", "3.11.2", "3.12.4", false, ""},
		{"3.13 to 3.13.1 without an archive: nothing to say", "3.13.0", "3.13.1", false, ""},
		{"unknown starting version: nothing to say", "", "3.13.0", false, ""},
		{"a tag that is no release: nothing to say", "3.12.4", "develop", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := upgradeCompletedMessage(tc.startedFrom, tc.target, tc.keysArchived)
			want := jobs.UpgradeCompletedMessage
			if tc.want != "" {
				want += ". " + tc.want
			}
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			if !strings.HasPrefix(got, jobs.UpgradeCompletedMessage) {
				t.Fatalf("the message must start with %q: %q", jobs.UpgradeCompletedMessage, got)
			}
		})
	}
}
