package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/payram/payram-updater/internal/selfupdate"
)

// The daemon restarts during a self-update: the CLI keeps asking through the
// gap and reports the result the new daemon recorded.
func TestFollowSelfUpdate_WaitsThroughTheRestart(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"version":"v0.3.1","selfUpdate":{"state":"running","toVersion":"v0.4.0"}}`))
		case 2:
			http.Error(w, "restarting", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"version":"v0.4.0","selfUpdate":{"state":"succeeded","fromVersion":"v0.3.1","toVersion":"v0.4.0"}}`))
		}
	}))
	defer srv.Close()

	got, err := followSelfUpdate(srv.URL, time.Millisecond, 5*time.Second)
	if err != nil || got.State != selfupdate.StateSucceeded || got.ToVersion != "v0.4.0" {
		t.Fatalf("got %+v, %v", got, err)
	}

	if _, err := followSelfUpdate("http://127.0.0.1:1", time.Millisecond, 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), "has not answered") {
		t.Fatalf("a daemon that never answers: %v", err)
	}
}

func TestPrintSelfUpdateCheck(t *testing.T) {
	var out strings.Builder
	printSelfUpdateCheck(&out, selfUpdateStatus{Version: "v0.3.1", Latest: "v0.4.0", UpdateAvailable: true,
		SelfUpdate: selfupdate.Record{State: selfupdate.StateFailed, FromVersion: "v0.3.1", ToVersion: "v0.4.0", Error: "not signed"}})
	for _, want := range []string{"Installed: v0.3.1", "Latest:    v0.4.0", "sudo payram-updater self-update", "failed (v0.3.1 to v0.4.0): not signed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
