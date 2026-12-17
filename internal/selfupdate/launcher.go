package selfupdate

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// SystemLauncher starts the script as its own systemd unit (Linux) or launchd
// job (macOS): outside payram-updater.service / com.payram.updater, so the
// script's restart of the updater does not stop the script.
type SystemLauncher struct{}

// Launch implements Launcher.
func (SystemLauncher) Launch(ctx context.Context, spec LaunchSpec) error {
	switch runtime.GOOS {
	case "linux":
		return launchSystemd(ctx, spec)
	case "darwin":
		return launchLaunchd(ctx, spec)
	default:
		return fmt.Errorf("the updater cannot update itself on %s", runtime.GOOS)
	}
}

// systemdRunArgs is the systemd-run command line for spec. --collect removes
// the unit once it ends, whatever its result, so the next run can reuse the
// name; a unit of that name that is still running makes systemd-run fail.
func systemdRunArgs(spec LaunchSpec) []string {
	args := []string{"--unit=" + spec.Name, "--collect", "--quiet", "--description=PayRam Updater self-update"}
	for _, key := range sortedKeys(spec.Env) {
		args = append(args, "--setenv="+key+"="+spec.Env[key])
	}
	return append(args, wrapperArgs(spec)...)
}

func launchSystemd(ctx context.Context, spec LaunchSpec) error {
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		return fmt.Errorf("systemd-run is not installed, so the updater cannot update itself here")
	}
	if out, err := exec.CommandContext(ctx, bin, systemdRunArgs(spec)...).CombinedOutput(); err != nil {
		return fmt.Errorf("systemd-run failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// launchdLabel names the launchd job (one at a time).
const launchdLabel = "com.payram.updater.self-update"

func launchLaunchd(ctx context.Context, spec LaunchSpec) error {
	plist := launchdPlist(spec)
	path := filepath.Join(filepath.Dir(spec.Script), launchdLabel+".plist")
	if err := os.WriteFile(path, plist, 0o600); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	// A job left loaded by the last self-update has ended (it does not
	// restart); remove it so the label can be loaded again.
	_ = exec.CommandContext(ctx, "launchctl", "remove", launchdLabel).Run()
	if out, err := exec.CommandContext(ctx, "launchctl", "load", path).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl load failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// launchdPlist is a job that runs the wrapper once when loaded and is never
// restarted.
func launchdPlist(spec LaunchSpec) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	writeKeyString(&b, "Label", launchdLabel)
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, arg := range wrapperArgs(spec) {
		b.WriteString("    <string>" + xmlText(arg) + "</string>\n")
	}
	b.WriteString("  </array>\n  <key>EnvironmentVariables</key>\n  <dict>\n")
	env := map[string]string{"PATH": "/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"}
	for k, v := range spec.Env {
		env[k] = v
	}
	for _, key := range sortedKeys(env) {
		b.WriteString("    <key>" + xmlText(key) + "</key>\n    <string>" + xmlText(env[key]) + "</string>\n")
	}
	b.WriteString("  </dict>\n  <key>RunAtLoad</key>\n  <true/>\n  <key>KeepAlive</key>\n  <false/>\n  <key>AbandonProcessGroup</key>\n  <true/>\n")
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func writeKeyString(b *strings.Builder, key, value string) {
	b.WriteString("  <key>" + xmlText(key) + "</key>\n  <string>" + xmlText(value) + "</string>\n")
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
