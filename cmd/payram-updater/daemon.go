package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/payram/payram-updater/internal/autoupdate"
	"github.com/payram/payram-updater/internal/config"
	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/dockerexec"
	internalhttp "github.com/payram/payram-updater/internal/http"
	"github.com/payram/payram-updater/internal/jobs"
	"github.com/payram/payram-updater/internal/logger"
	"github.com/payram/payram-updater/internal/network"
)

func runServe() {
	logger.Init()

	cfg, err := config.Load()
	if err != nil {
		logger.Error("Daemon", "runServe", err)
		os.Exit(1)
	}

	settingsPath, err := autoupdate.DefaultPath()
	if err != nil {
		logger.Error("Daemon", "runServe", err)
		os.Exit(1)
	}
	settings, err := autoupdate.Load(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			logger.ErrorMsg("Daemon", "runServe", "Updater is not initialized. Run 'payram-updater init' first.")
			os.Exit(1)
		}
		logger.Error("Daemon", "runServe", err)
		os.Exit(1)
	}
	if !settings.Initialized {
		logger.ErrorMsg("Daemon", "runServe", "Updater is not initialized. Run 'payram-updater init' first.")
		os.Exit(1)
	}

	logger.Infof("Daemon", "runServe", "payram-updater starting with config:")
	logger.Infof("Daemon", "runServe", "Port: %d", cfg.Port)
	logger.Infof("Daemon", "runServe", "PolicyURL: %s", cfg.PolicyURL)
	logger.Infof("Daemon", "runServe", "RuntimeManifestURL: %s", cfg.RuntimeManifestURL)
	logger.Infof("Daemon", "runServe", "FetchTimeout: %d seconds", cfg.FetchTimeoutSeconds)
	logger.Infof("Daemon", "runServe", "StateDir: %s", cfg.StateDir)
	logger.Infof("Daemon", "runServe", "CoreBaseURL: %s", cfg.CoreBaseURL)
	logger.Infof("Daemon", "runServe", "ExecutionMode: %s", cfg.ExecutionMode)
	logger.Infof("Daemon", "runServe", "DockerBin: %s", cfg.DockerBin)
	logger.Infof("Daemon", "runServe", "AutoUpdateEnabled: %v", settings.AutoUpdateEnabled)

	// Create job store
	jobStore := jobs.NewStore(cfg.StateDir)

	// Create and start the HTTP server
	server := internalhttp.New(cfg, jobStore)
	if err := server.Start(); err != nil {
		logger.Error("Daemon", "runServe", err)
		os.Exit(1)
	}
}

func runInit() {
	initCmd := flag.NewFlagSet("init", flag.ExitOnError)
	noAutoUpdate := initCmd.Bool("no-autoupdate", false, "Do not ask about automatic updates: off, or as they were set before")
	initCmd.Parse(os.Args[2:])

	reader := bufio.NewReader(os.Stdin)

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}

	if err := checkPayramContainer(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Init check failed: %v\n", err)
		os.Exit(1)
	}

	if err := checkUpdaterPortExposure(cfg.Port); err != nil {
		fmt.Fprintf(os.Stderr, "Init check failed: %v\n", err)
		os.Exit(1)
	}

	settingsPath, err := autoupdate.DefaultPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to resolve auto update config path: %v\n", err)
		os.Exit(1)
	}
	settings := &autoupdate.Settings{Initialized: true}
	existing, err := autoupdate.Load(settingsPath)
	wasEnabled := err == nil && existing.AutoUpdateEnabled
	if *noAutoUpdate {
		// No one is asked, so a choice made earlier stays.
		settings.AutoUpdateEnabled = wasEnabled
	} else {
		settings.AutoUpdateEnabled = promptYesNo(reader, "Install new PayRam releases automatically, about a day after they come out?", false)
	}
	if settings.AutoUpdateEnabled && !wasEnabled {
		// As when the dashboard turns them on: a release waits its full time.
		statePath := autoupdate.StatePath(filepath.Dir(settingsPath))
		if err := autoupdate.ForgetWait(statePath); err != nil {
			fmt.Fprintln(os.Stderr, notTurnedOn(err, statePath))
			os.Exit(1)
		}
	}

	if err := autoupdate.Save(settingsPath, settings); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to write auto update config: %v\n", err)
		os.Exit(1)
	}

	if err := ensureSupervisorEnvConfig("/etc/payram/updater.env"); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to update supervisor config in updater.env: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Initialization complete. Updated %s\n", settingsPath)
}

// notTurnedOn is what init prints when automatic updates could not be turned on.
func notTurnedOn(err error, statePath string) string {
	advice := autoupdate.NotSavedAdvice(err, statePath)
	if errors.Is(err, autoupdate.ErrStateUnreadable) {
		return "Automatic updates were not turned on.\n" + advice // the advice says why already
	}
	return fmt.Sprintf("Automatic updates were not turned on: %v\n%s", err, advice)
}

func runRestart() {
	fmt.Println("Restarting payram-updater service...")

	// Check if systemctl is available
	systemctlPath := "/usr/bin/systemctl"
	if _, err := os.Stat(systemctlPath); os.IsNotExist(err) {
		systemctlPath = "/bin/systemctl"
		if _, err := os.Stat(systemctlPath); os.IsNotExist(err) {
			fmt.Fprintln(os.Stderr, "Error: systemctl not found. This command requires systemd.")
			os.Exit(1)
		}
	}

	// Execute systemctl restart
	cmd := asRoot(systemctlPath, "restart", "payram-updater")
	output, err := cmd.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to restart service: %v\n", err)
		if len(output) > 0 {
			fmt.Fprintf(os.Stderr, "Output: %s\n", string(output))
		}
		os.Exit(1)
	}

	fmt.Println("Service restarted successfully.")

	// Wait a moment for the service to start
	time.Sleep(2 * time.Second)

	// Show status
	fmt.Println("\nService status:")
	statusCmd := asRoot(systemctlPath, "status", "payram-updater", "--no-pager", "-l")
	statusOutput, _ := statusCmd.CombinedOutput()
	if len(statusOutput) > 0 {
		fmt.Println(string(statusOutput))
	}
}

// asRoot runs a command as root: directly when this already is root (many
// servers run as root and have no sudo installed), through sudo otherwise.
func asRoot(name string, args ...string) *exec.Cmd {
	if os.Geteuid() == 0 {
		return exec.Command(name, args...)
	}
	return exec.Command("sudo", append([]string{name}, args...)...)
}

func checkPayramContainer(cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runner := &dockerexec.Runner{DockerBin: cfg.DockerBin}

	// Resolution order matches the upgrade flow:
	// 1. TARGET_CONTAINER_NAME env var (explicitly configured)
	// 2. Default container name "payram" (matches manifest container_name)
	// 3. Semver-based discovery (fallback for edge cases)
	candidateNames := []string{}
	if cfg.TargetContainerName != "" {
		candidateNames = append(candidateNames, cfg.TargetContainerName)
	}
	candidateNames = append(candidateNames, "payram") // manifest default

	for _, name := range candidateNames {
		running, err := runner.InspectRunning(ctx, name)
		if err == nil && running {
			return nil // Found a running container
		}
	}

	// Fallback: semver-based discovery for non-standard setups
	imagePattern := "payramapp/payram:"
	if cfg.ImageRepoOverride != "" {
		imagePattern = cfg.ImageRepoOverride + ":"
	}

	discoverer := container.NewDiscoverer(cfg.DockerBin, imagePattern, logger.StdLogger())
	if _, err := discoverer.DiscoverPayramContainer(ctx); err != nil {
		return fmt.Errorf("Payram container not found: %w", err)
	}

	return nil
}

func checkUpdaterPortExposure(port int) error {
	allowedIPs := map[string]struct{}{
		"127.0.0.1": {},
		"::1":       {},
	}

	if dockerIP, err := network.GetDockerBridgeIP(); err == nil && dockerIP != "" {
		allowedIPs[dockerIP] = struct{}{}
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return fmt.Errorf("failed to enumerate network interfaces: %w", err)
	}

	for _, addr := range addrs {
		ip := extractIP(addr)
		if ip == nil {
			continue
		}
		if !ip.IsGlobalUnicast() || ip.IsLoopback() {
			continue
		}

		ipStr := ip.String()
		if _, allowed := allowedIPs[ipStr]; allowed {
			continue
		}

		if portReachable(ipStr, port) {
			return fmt.Errorf("updater port %d is reachable on %s (should be localhost or docker bridge only)", port, ipStr)
		}
	}

	return nil
}

func ensureSupervisorEnvConfig(path string) error {
	contentBytes, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "Warning: %s not found; supervisor config not persisted\n", path)
			return nil
		}
		return err
	}

	content := string(contentBytes)
	appendLines := []string{}
	if !strings.Contains(content, "SUPERVISOR_EXCLUDE=") {
		appendLines = append(appendLines, "SUPERVISOR_EXCLUDE=postgres,postgresql")
	}
	if !strings.Contains(content, "SUPERVISOR_INCLUDE=") {
		appendLines = append(appendLines, "SUPERVISOR_INCLUDE=")
	}
	if len(appendLines) == 0 {
		return nil
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()

	if !strings.HasSuffix(content, "\n") {
		if _, err := f.WriteString("\n"); err != nil {
			return err
		}
	}
	for _, line := range appendLines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			return err
		}
	}
	return nil
}

func extractIP(addr net.Addr) net.IP {
	switch v := addr.(type) {
	case *net.IPNet:
		return v.IP
	case *net.IPAddr:
		return v.IP
	default:
		return nil
	}
}

func portReachable(host string, port int) bool {
	address := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", address, 250*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
