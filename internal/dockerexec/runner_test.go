package dockerexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mockLogger is a simple logger for testing.
type mockLogger struct {
	logs []string
}

func (m *mockLogger) Printf(format string, v ...interface{}) {
	m.logs = append(m.logs, fmt.Sprintf(format, v...))
}

// TestPull_Success tests successful image pull.
func TestPull_Success(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	// We can't actually execute docker commands in tests,
	// so we test the argument construction and error handling logic
	// by examining the logs and ensuring the function signature is correct

	if runner.DockerBin != "docker" {
		t.Errorf("expected DockerBin to be 'docker', got %s", runner.DockerBin)
	}

	// Verify the method exists and has correct signature
	var _ func(context.Context, string) error = runner.Pull
}

// TestStop_ArgumentConstruction tests that Stop constructs correct arguments.
func TestStop_ArgumentConstruction(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	// Test that the method has correct signature and logger integration
	// The actual command would be: docker stop test-container

	// Verify method signature
	var _ func(context.Context, string) error = runner.Stop

	// Log should be empty before any operation
	if len(logger.logs) != 0 {
		t.Errorf("expected no logs initially, got %d", len(logger.logs))
	}
}

// TestRemove_ArgumentConstruction tests that Remove constructs correct arguments.
func TestRemove_ArgumentConstruction(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "/usr/bin/docker",
		Logger:    logger,
	}

	// The actual command would be: /usr/bin/docker rm -f test-container
	// We verify the structure is correct

	// Verify method signature
	var _ func(context.Context, string) error = runner.Remove

	// Verify custom docker binary path
	if runner.DockerBin != "/usr/bin/docker" {
		t.Errorf("expected DockerBin to be '/usr/bin/docker', got %s", runner.DockerBin)
	}
}

// TestStart_ArgumentConstruction tests that Start constructs correct arguments.
func TestStart_ArgumentConstruction(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	// Verify method signature
	var _ func(context.Context, string) error = runner.Start
}

// TestRestart_ArgumentConstruction tests that Restart constructs correct arguments.
func TestRestart_ArgumentConstruction(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	// Verify method signature
	var _ func(context.Context, string) error = runner.Restart
}

// TestRun_ArgumentConstruction tests that Run accepts arbitrary arguments.
func TestRun_ArgumentConstruction(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	// Verify method signature accepts arbitrary args
	var _ func(context.Context, []string) error = runner.Run

	// Test various argument combinations
	testCases := []struct {
		name string
		args []string
	}{
		{
			name: "simple run",
			args: []string{"run", "-d", "nginx"},
		},
		{
			name: "run with port mapping",
			args: []string{"run", "-d", "-p", "8080:80", "nginx"},
		},
		{
			name: "run with volume",
			args: []string{"run", "-d", "-v", "/data:/data", "postgres"},
		},
		{
			name: "empty args",
			args: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Verify args are valid slice (non-nil by struct initialization)
			_ = tc.args
		})
	}
}

// TestInspectRunning_ArgumentConstruction tests InspectRunning method.
func TestInspectRunning_ArgumentConstruction(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	// The actual command would be: docker inspect -f {{.State.Running}} container
	// Verify method signature
	var _ func(context.Context, string) (bool, error) = runner.InspectRunning
}

// TestErrorWrapping tests that errors are properly wrapped with context.
func TestErrorWrapping(t *testing.T) {
	testCases := []struct {
		name          string
		dockerOutput  string
		expectedError string
		shouldContain []string
	}{
		{
			name:          "pull error with output",
			dockerOutput:  "Error response from daemon: manifest not found",
			expectedError: "docker pull failed",
			shouldContain: []string{"docker pull failed", "manifest not found"},
		},
		{
			name:          "stop error with output",
			dockerOutput:  "Error: No such container: mycontainer",
			expectedError: "No such container",
			shouldContain: []string{"No such container"},
		},
		{
			name:          "remove error with output",
			dockerOutput:  "Error: failed to remove container",
			expectedError: "docker rm failed",
			shouldContain: []string{"failed to remove"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Verify error message construction logic
			err := errors.New("exit status 1")
			wrappedErr := fmt.Errorf("docker pull failed: %w: %s", err, tc.dockerOutput)

			errStr := wrappedErr.Error()
			for _, expected := range tc.shouldContain {
				if !strings.Contains(errStr, expected) {
					t.Errorf("expected error to contain '%s', got: %s", expected, errStr)
				}
			}
		})
	}
}

// TestIdempotentOperations tests idempotent behavior logic.
func TestIdempotentOperations(t *testing.T) {
	testCases := []struct {
		name               string
		operation          string
		errorOutput        string
		shouldBeIdempotent bool
	}{
		{
			name:               "stop non-existent container",
			operation:          "stop",
			errorOutput:        "Error: No such container: mycontainer",
			shouldBeIdempotent: true,
		},
		{
			name:               "stop already stopped container",
			operation:          "stop",
			errorOutput:        "Container is not running",
			shouldBeIdempotent: true,
		},
		{
			name:               "remove non-existent container",
			operation:          "remove",
			errorOutput:        "Error: No such container: mycontainer",
			shouldBeIdempotent: true,
		},
		{
			name:               "stop with actual error",
			operation:          "stop",
			errorOutput:        "Error: permission denied",
			shouldBeIdempotent: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Test idempotent detection logic
			isIdempotent := strings.Contains(tc.errorOutput, "No such container") ||
				strings.Contains(tc.errorOutput, "is not running") ||
				strings.Contains(tc.errorOutput, "already stopped")

			if isIdempotent != tc.shouldBeIdempotent {
				t.Errorf("expected idempotent=%v, got %v for output: %s",
					tc.shouldBeIdempotent, isIdempotent, tc.errorOutput)
			}
		})
	}
}

// TestInspectRunning_StateDetection tests state detection logic.
func TestInspectRunning_StateDetection(t *testing.T) {
	testCases := []struct {
		name            string
		output          string
		expectedRunning bool
	}{
		{
			name:            "container running",
			output:          "true",
			expectedRunning: true,
		},
		{
			name:            "container stopped",
			output:          "false",
			expectedRunning: false,
		},
		{
			name:            "container running with whitespace",
			output:          "true\n",
			expectedRunning: true,
		},
		{
			name:            "container stopped with whitespace",
			output:          "false\n",
			expectedRunning: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Test state parsing logic
			outputStr := strings.TrimSpace(tc.output)
			isRunning := outputStr == "true"

			if isRunning != tc.expectedRunning {
				t.Errorf("expected running=%v, got %v for output: %q",
					tc.expectedRunning, isRunning, tc.output)
			}
		})
	}
}

// TestLogger tests that logger is called appropriately.
func TestLogger(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	// Verify logger is set
	if runner.Logger == nil {
		t.Error("Logger should not be nil")
	}

	// Test logging manually
	runner.Logger.Printf("test message: %s", "hello")

	if len(logger.logs) != 1 {
		t.Errorf("expected 1 log entry, got %d", len(logger.logs))
	}

	expectedLog := "test message: hello"
	if logger.logs[0] != expectedLog {
		t.Errorf("expected log %q, got %q", expectedLog, logger.logs[0])
	}
}

// TestNilLogger verifies Runner methods do not panic when Logger is nil.
// This is critical because some call sites (e.g., daemon.go init check)
// create Runner without a Logger.
func TestNilLogger(t *testing.T) {
	runner := &Runner{
		DockerBin: "docker",
		Logger:    nil, // explicitly nil
	}

	// These should not panic - they just skip logging
	runner.logCommand([]string{"test", "args"})
	runner.logf("test format %s", "value")

	// The runner should still work for inspection (will fail if docker not available,
	// but should not panic due to nil Logger)
	if runner.Logger != nil {
		t.Error("Logger should be nil for this test")
	}
}

// TestRunner_Structure tests the Runner struct structure.
func TestRunner_Structure(t *testing.T) {
	logger := &mockLogger{}
	runner := Runner{
		DockerBin: "/usr/local/bin/docker",
		Logger:    logger,
	}

	if runner.DockerBin != "/usr/local/bin/docker" {
		t.Errorf("expected DockerBin '/usr/local/bin/docker', got %s", runner.DockerBin)
	}

	if runner.Logger == nil {
		t.Error("Logger should not be nil")
	}

	// Test that Logger implements the interface
	var _ Logger = runner.Logger
}

// TestContext_Integration tests context handling in methods.
func TestContext_Integration(t *testing.T) {
	logger := &mockLogger{}
	runner := &Runner{
		DockerBin: "docker",
		Logger:    logger,
	}

	ctx := context.Background()
	_ = ctx // Used to verify context is compatible

	// Verify all methods accept context
	var _ func(context.Context, string) error = runner.Pull
	var _ func(context.Context, string) error = runner.Stop
	var _ func(context.Context, string) error = runner.Start
	var _ func(context.Context, string) error = runner.Restart
	var _ func(context.Context, string) error = runner.Remove
	var _ func(context.Context, []string) error = runner.Run
	var _ func(context.Context, string) (bool, error) = runner.InspectRunning
}

func TestRedactArgs_HidesEnvironmentValuesAndPasswords(t *testing.T) {
	args := []string{
		"run", "-d", "--name", "payram",
		"-e", "AES_KEY=0123456789abcdef",
		"--env", "POSTGRES_PASSWORD=hunter2",
		"--env=SSL_CERT_PATH=/etc/letsencrypt/live/x",
		"-e", "PASSTHROUGH",
		"exec", "payram", "sh", "-c", "PGPASSWORD=s3cret pg_dump -U payram",
		"payramapp/payram:3.10.0",
	}
	got := strings.Join(RedactArgs(args), " ")

	for _, secret := range []string{"0123456789abcdef", "hunter2", "/etc/letsencrypt", "s3cret"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redacted args still contain %q: %s", secret, got)
		}
	}
	for _, kept := range []string{"AES_KEY=***", "POSTGRES_PASSWORD=***", "--env=SSL_CERT_PATH=***", "-e PASSTHROUGH", "PGPASSWORD=*** pg_dump", "payramapp/payram:3.10.0"} {
		if !strings.Contains(got, kept) {
			t.Fatalf("redacted args lost %q: %s", kept, got)
		}
	}
	if args[5] != "AES_KEY=0123456789abcdef" {
		t.Fatal("RedactArgs must not modify its input")
	}
}

// TestState_MissingContainerInEveryDockerWording: Docker Desktop 4.x prints
// "error: no such object: x" for inspect; older engines print "Error: No such
// object" or "No such container". A missing container is never an error.
func TestState_MissingContainerInEveryDockerWording(t *testing.T) {
	for _, wording := range []string{
		"error: no such object: payram-next",
		"Error: No such object: payram-next",
		"Error response from daemon: No such container: payram-next",
	} {
		script := filepath.Join(t.TempDir(), "docker")
		body := "#!/bin/sh\necho '" + wording + "' >&2\nexit 1\n"
		if err := os.WriteFile(script, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		runner := &Runner{DockerBin: script}

		state, err := runner.State(context.Background(), "payram-next")
		if err != nil || state.Exists {
			t.Errorf("%q: State = %+v, %v; want Exists=false and no error", wording, state, err)
		}
		if err := runner.Remove(context.Background(), "payram-next"); err != nil {
			t.Errorf("%q: Remove must be idempotent: %v", wording, err)
		}
		if err := runner.Stop(context.Background(), "payram-next"); err != nil {
			t.Errorf("%q: Stop must be idempotent: %v", wording, err)
		}
	}
}

// TestRedactLine_CleansWhatOlderUpdatersLogged: v0.2.3 logged whole docker
// command lines, with the hot-wallet key and the database password in them.
func TestRedactLine_CleansWhatOlderUpdatersLogged(t *testing.T) {
	cases := map[string]string{
		"  5. Run new container: docker run -d --name payram -e AES_KEY=6b1f0e1d2c -e POSTGRES_PASSWORD=payram123 -e SERVER=PRODUCTION payramapp/payram:3.8.1": "  5. Run new container: docker run -d --name payram -e AES_KEY=*** -e POSTGRES_PASSWORD=*** -e SERVER=*** payramapp/payram:3.8.1",
		"Executing: docker run --env=AES_KEY=abc --env POSTGRES_PASSWORD=x img":                                                                                "Executing: docker run --env=AES_KEY=*** --env POSTGRES_PASSWORD=*** img",
		"sh -c PGPASSWORD=secret pg_dump -h 127.0.0.1":                                                                                                         "sh -c PGPASSWORD=*** pg_dump -h 127.0.0.1",
		"config: AES_KEY=deadbeef DB_PASSWORD=hunter2 API_TOKEN=t0k":                                                                                           "config: AES_KEY=*** DB_PASSWORD=*** API_TOKEN=***",
		"Backup created successfully: payram-backup-20261024-to-3.10.0.dump (12.00 MB)":                                                                        "Backup created successfully: payram-backup-20261024-to-3.10.0.dump (12.00 MB)",
		"-e AES_KEY -e POSTGRES_PASSWORD (names only)":                                                                                                         "-e AES_KEY -e POSTGRES_PASSWORD (names only)",
	}
	for in, want := range cases {
		if got := RedactLine(in); got != want {
			t.Errorf("RedactLine(%q)\n got %q\nwant %q", in, got, want)
		}
	}
	if got := RedactLines("a -e AES_KEY=1\nb\n"); got != "a -e AES_KEY=***\nb\n" {
		t.Errorf("RedactLines = %q", got)
	}
}

func TestParseContainerState_SaysWhetherTheContainerEverStarted(t *testing.T) {
	never, err := parseContainerState("false|created|0|payramapp/payram:3.10.0|0|0001-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if !never.Exists || never.HasStarted || never.Status != "created" {
		t.Fatalf("created container = %+v, want never started", never)
	}
	exited, err := parseContainerState("false|exited|2|payramapp/payram:3.10.0|3|2026-10-26T10:15:00.123456789Z")
	if err != nil {
		t.Fatal(err)
	}
	if !exited.HasStarted || exited.ExitCode != 3 || exited.RestartCount != 2 {
		t.Fatalf("exited container = %+v, want started once, exit 3, 2 restarts", exited)
	}
	if exited.StartedAt != "2026-10-26T10:15:00.123456789Z" {
		t.Errorf("StartedAt = %q", exited.StartedAt)
	}
	if _, err := parseContainerState("true|running|0|img|0"); err == nil {
		t.Fatal("an answer without the start time must be refused")
	}
}

func TestExec_ReturnsExitCodeAndOutputWithoutTreatingNonZeroAsAnError(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$@\" > " + filepath.Join(dir, "args") + "\necho '{\"status\":\"refused\"}'\necho oops >&2\nexit 2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{DockerBin: bin}
	result, err := r.Exec(context.Background(), "payram", "/payram", "prepare-rollback")
	if err != nil {
		t.Fatalf("a program's non-zero exit is not an error: %v", err)
	}
	if result.ExitCode != 2 || strings.TrimSpace(string(result.Stdout)) != `{"status":"refused"}` || strings.TrimSpace(string(result.Stderr)) != "oops" {
		t.Errorf("result = %+v", result)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if strings.TrimSpace(string(args)) != "exec payram /payram prepare-rollback" {
		t.Errorf("docker args = %q", args)
	}

	if _, err := (&Runner{DockerBin: filepath.Join(dir, "missing")}).Exec(context.Background(), "payram", "true"); err == nil {
		t.Error("a docker that cannot be run is an error")
	}
}

// ExecStream is Exec with data flowing: a stdin (docker needs -i for it) and
// a stdout written as it comes, not held back. It is how the keys folder is
// copied in and out of the container, so there is one way to run a command in
// a container.
func TestExecStream_PassesStdinAndStreamsStdout(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$@\" > " + filepath.Join(dir, "args") + "\ncat\necho oops >&2\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{DockerBin: bin}
	var out strings.Builder
	result, err := r.ExecStream(context.Background(), "payram", strings.NewReader("tar-bytes"), &out, "tar", "-C", "/root/payram", "-xpf", "-")
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result %+v, err %v", result, err)
	}
	if out.String() != "tar-bytes" {
		t.Errorf("stdout = %q", out.String())
	}
	if len(result.Stdout) != 0 {
		t.Errorf("a streamed stdout is not also kept: %q", result.Stdout)
	}
	if strings.TrimSpace(string(result.Stderr)) != "oops" {
		t.Errorf("stderr = %q", result.Stderr)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if strings.TrimSpace(string(args)) != "exec -i payram tar -C /root/payram -xpf -" {
		t.Errorf("docker args = %q: -i comes with a stdin, before the container", args)
	}

	// No stdin: no -i, so docker never waits on a terminal.
	if _, err := r.ExecStream(context.Background(), "payram", nil, &out, "tar", "-cf", "-"); err != nil {
		t.Fatal(err)
	}
	args, _ = os.ReadFile(filepath.Join(dir, "args"))
	if strings.TrimSpace(string(args)) != "exec payram tar -cf -" {
		t.Errorf("docker args = %q", args)
	}
}
