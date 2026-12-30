package main

import (
	"errors"
	"os"
	"testing"

	"github.com/payram/payram-updater/internal/autoupdate"
)

// init says once, in plain words, why automatic updates stayed off.
func TestNotTurnedOn(t *testing.T) {
	path := autoupdate.StatePath(t.TempDir())
	if err := os.WriteFile(path, []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "Automatic updates were not turned on.\nThe updater cannot read what it noted about earlier updates. On the server, delete " + path + ", then try again."
	if got := notTurnedOn(autoupdate.ForgetWait(path), path); got != want {
		t.Errorf("damaged file: %q, want %q", got, want)
	}
	want = "Automatic updates were not turned on: no space left on device\nCheck that the server's disk is not full, then try again."
	if got := notTurnedOn(errors.New("no space left on device"), path); got != want {
		t.Errorf("full disk: %q, want %q", got, want)
	}
}
