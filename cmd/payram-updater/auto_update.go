package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	internalhttp "github.com/payram/payram-updater/internal/http"
)

const autoUpdateUsage = "Usage: payram-updater auto-update on|off|status"

// runAutoUpdate shows or changes whether PayRam releases install by
// themselves. The daemon owns the setting, so it takes effect at once.
func runAutoUpdate() {
	action := "status"
	if len(os.Args) > 2 {
		action = os.Args[2]
	}
	var body []byte
	code := http.StatusOK
	switch action {
	case "on", "off":
		code, body = postToDaemon("/auto-update/settings", map[string]bool{"enabled": action == "on"})
	case "status":
		resp, err := http.Get(daemonURL() + "/auto-update")
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to connect to daemon: %v\nIs the payram-updater daemon running?\n", err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		code = resp.StatusCode
		body, _ = io.ReadAll(resp.Body)
	default:
		fmt.Fprintln(os.Stderr, autoUpdateUsage)
		os.Exit(2)
	}

	var status internalhttp.AutoUpdateResponse
	if code != http.StatusOK || json.Unmarshal(body, &status) != nil {
		if code == http.StatusUnauthorized {
			fmt.Fprintln(os.Stderr, "Error: only root can change this. Run the command with sudo.")
			os.Exit(1)
		}
		var refused struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &refused)
		if refused.Error == "" {
			refused.Error = fmt.Sprintf("the updater answered %d", code)
		}
		fmt.Fprintf(os.Stderr, "Error: %s\n", refused.Error)
		os.Exit(1)
	}
	printAutoUpdateStatus(os.Stdout, status)
}

func printAutoUpdateStatus(out io.Writer, status internalhttp.AutoUpdateResponse) {
	if !status.Enabled {
		fmt.Fprintln(out, "Automatic updates: off")
		return
	}
	fmt.Fprintln(out, "Automatic updates: on")
	fmt.Fprintf(out, "Status:            %s\n", status.Status)
	if status.Target != "" {
		fmt.Fprintf(out, "Next version:      %s\n", status.Target)
	}
	if !status.InstallAt.IsZero() {
		fmt.Fprintf(out, "Installs at:       %s, or at the first check after it (every hour)\n", status.InstallAt.Local().Format(time.RFC1123))
	}
	if status.Reason != "" {
		fmt.Fprintf(out, "%s\n", status.Reason)
	}
}
