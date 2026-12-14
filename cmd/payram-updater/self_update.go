package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/payram/payram-updater/internal/selfupdate"
)

// selfUpdateStatus is the part of GET /updater/status the CLI reads.
type selfUpdateStatus struct {
	Version         string            `json:"version"`
	Latest          string            `json:"latest"`
	UpdateAvailable bool              `json:"updateAvailable"`
	SelfUpdate      selfupdate.Record `json:"selfUpdate"`
}

// runSelfUpdate asks the daemon to install the newest updater release and
// follows it to the end (the daemon restarts on the way).
func runSelfUpdate() {
	cmd := flag.NewFlagSet("self-update", flag.ExitOnError)
	check := cmd.Bool("check", false, "Only show the installed and the latest updater release")
	noWait := cmd.Bool("no-wait", false, "Return once the self-update has started")
	_ = cmd.Parse(os.Args[2:])

	base := daemonURL()
	if *check {
		status, err := getSelfUpdateStatus(base)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to connect to daemon: %v\nIs the payram-updater daemon running?\n", err)
			os.Exit(1)
		}
		printSelfUpdateCheck(os.Stdout, status)
		return
	}

	code, body := postToDaemon("/updater/update", map[string]string{})
	var started struct {
		State     string `json:"state"`
		ToVersion string `json:"toVersion"`
		Error     string `json:"error"`
		Code      string `json:"code"`
	}
	_ = json.Unmarshal(body, &started)
	switch {
	case code == http.StatusAccepted:
	case started.Code == "UP_TO_DATE":
		fmt.Println(started.Error)
		return
	default:
		msg := started.Error
		if msg == "" {
			msg = string(bytes.TrimSpace(body))
		}
		fmt.Fprintf(os.Stderr, "Error: %s\n", msg)
		os.Exit(1)
	}

	fmt.Printf("Updating the updater to %s. The updater restarts on the way; this waits for it.\n", started.ToVersion)
	if *noWait {
		fmt.Println("Check it with: payram-updater self-update --check")
		return
	}
	record, err := followSelfUpdate(base, 3*time.Second, 25*time.Minute)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\nCheck it with: payram-updater self-update --check\n", err)
		os.Exit(1)
	}
	if record.State != selfupdate.StateSucceeded {
		fmt.Fprintf(os.Stderr, "The self-update failed: %s\n", record.Error)
		os.Exit(1)
	}
	fmt.Printf("The updater is now %s.\n", record.ToVersion)
}

// followSelfUpdate polls GET /updater/status until the self-update is no
// longer running. Connection errors are expected while the daemon restarts.
func followSelfUpdate(base string, every, within time.Duration) (selfupdate.Record, error) {
	deadline := time.Now().Add(within)
	for {
		status, err := getSelfUpdateStatus(base)
		if err == nil && status.SelfUpdate.State != selfupdate.StateRunning {
			return status.SelfUpdate, nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return selfupdate.Record{}, fmt.Errorf("the updater has not answered for %s: %w", within, err)
			}
			return selfupdate.Record{}, errors.New("the self-update is still running after " + within.String())
		}
		time.Sleep(every)
	}
}

func getSelfUpdateStatus(base string) (selfUpdateStatus, error) {
	var status selfUpdateStatus
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(base + "/updater/status")
	if err != nil {
		return status, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return status, err
	}
	if resp.StatusCode != http.StatusOK {
		return status, fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return status, fmt.Errorf("unreadable answer: %w", err)
	}
	return status, nil
}

func printSelfUpdateCheck(out io.Writer, status selfUpdateStatus) {
	fmt.Fprintf(out, "Installed: %s\n", status.Version)
	latest := status.Latest
	if latest == "" {
		latest = "unknown (the release policy does not name one)"
	}
	fmt.Fprintf(out, "Latest:    %s\n", latest)
	if status.UpdateAvailable {
		fmt.Fprintln(out, "A newer updater is available: sudo payram-updater self-update")
	}
	r := status.SelfUpdate
	if r.State != selfupdate.StateIdle {
		fmt.Fprintf(out, "Last self-update: %s (%s to %s)", r.State, r.FromVersion, r.ToVersion)
		if r.Error != "" {
			fmt.Fprintf(out, ": %s", r.Error)
		}
		fmt.Fprintln(out)
	}
}
