package compose_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/ssh"
)

func TestMain(m *testing.M) {
	compose.RuntimeSettle = 0
	compose.HealthPoll = time.Millisecond
	os.Exit(m.Run())
}

// mock ssh.Connection

type responder struct {
	match    string // substring matched against the command
	stdout   string
	stderr   string
	err      error
	sequence []string // stdout of successive calls, used instead of stdout. The last one repeats.
}

type mockConn struct {
	mu         sync.Mutex
	responders []responder
	calls      map[int]int // per responder index
	runLog     []string    // commands received, in order
	uploadLog  []string    // "<localPath> → <remotePath>"
}

func (mock *mockConn) Run(_ context.Context, command string) (string, string, error) {
	mock.mu.Lock()
	defer mock.mu.Unlock()
	mock.runLog = append(mock.runLog, command)
	for i, response := range mock.responders {
		if !strings.Contains(command, response.match) {
			continue
		}
		if len(response.sequence) > 0 {
			if mock.calls == nil {
				mock.calls = map[int]int{}
			}
			call := min(mock.calls[i], len(response.sequence)-1)
			mock.calls[i]++
			return response.sequence[call], response.stderr, response.err
		}
		return response.stdout, response.stderr, response.err
	}
	return "", "", nil
}

func (mock *mockConn) Upload(_ context.Context, localPath, remotePath string) error {
	mock.mu.Lock()
	mock.uploadLog = append(mock.uploadLog, localPath+" → "+remotePath)
	mock.mu.Unlock()
	return nil
}

func (mock *mockConn) Close() error { return nil }

// helpers

func newExec(t *testing.T, conn *mockConn, remoteDir string) *compose.Executor {
	t.Helper()
	return compose.NewExecutor(conn, remoteDir, "myapp", slog.Default())
}

// makeBundle creates a bundle with real local temp files.
func makeBundle(t *testing.T, files map[string]string) *compose.Bundle {
	t.Helper()
	dir := t.TempDir()
	bundle := &compose.Bundle{}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("write bundle file %q: %v", name, err)
		}
		bundle.Files = append(bundle.Files, compose.BundleFile{LocalPath: path, RemoteName: name})
	}
	return bundle
}

// shellQuote is tested indirectly via the commands

// Preflight

func TestPreflight_Success(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: "config", stdout: "{}"},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	if err := executor.Preflight(context.Background(), "/srv/apps/myapp/.staging", []string{"compose.yaml"}); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(conn.runLog) != 1 || !strings.Contains(conn.runLog[0], "config") {
		t.Errorf("expected config command, got %v", conn.runLog)
	}
	if !strings.Contains(conn.runLog[0], "--project-name 'myapp'") {
		t.Errorf("expected stable project name flag, got %v", conn.runLog)
	}
}

func TestPreflight_Failure(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: "config", stderr: "unknown key: foo", err: fmt.Errorf("exit status 1")},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	err := executor.Preflight(context.Background(), "/srv/apps/myapp/.staging", []string{"compose.yaml"})
	if err == nil {
		t.Fatal("expected error from failed preflight, got nil")
	}
	if !strings.Contains(err.Error(), "unknown key") {
		t.Errorf("error should contain stderr: %v", err)
	}
}

// Ps

func TestPs_ParsesJSON(t *testing.T) {
	psJSON := `{"Name":"app-test-1","Service":"test","State":"running","Status":"Up 3 minutes"}`
	conn := &mockConn{
		responders: []responder{
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	services, err := executor.Ps(context.Background(), []string{"compose.yaml"})
	if err != nil {
		t.Fatalf("Ps: %v", err)
	}
	if len(services) != 1 {
		t.Fatalf("count: got %d, want 1", len(services))
	}
	if services[0].Service != "test" {
		t.Errorf("Service: got %q, want test", services[0].Service)
	}
	if services[0].State != "running" {
		t.Errorf("State: got %q, want running", services[0].State)
	}
}

func TestPs_IncludesStoppedContainers(t *testing.T) {
	conn := &mockConn{}
	executor := newExec(t, conn, "/srv/apps/myapp")
	if _, err := executor.Ps(context.Background(), []string{"compose.yaml"}); err != nil {
		t.Fatalf("Ps: %v", err)
	}
	if len(conn.runLog) != 1 || !strings.Contains(conn.runLog[0], " ps --all ") {
		t.Errorf("ps must list stopped containers, got: %v", conn.runLog)
	}
}

func TestServiceStatusProblem(t *testing.T) {
	cases := []struct {
		name    string
		status  compose.ServiceStatus
		problem string
	}{
		{"running", compose.ServiceStatus{State: "running"}, ""},
		{"running healthy", compose.ServiceStatus{State: "running", Health: "healthy"}, ""},
		{"running starting", compose.ServiceStatus{State: "running", Health: "starting"}, ""},
		{"running unhealthy", compose.ServiceStatus{State: "running", Health: "unhealthy"}, "is unhealthy"},
		{"completed", compose.ServiceStatus{State: "exited", ExitCode: 0}, ""},
		{"crashed", compose.ServiceStatus{State: "exited", ExitCode: 137}, "exited with code 137"},
		{"restarting", compose.ServiceStatus{State: "restarting", ExitCode: 1}, `is in state "restarting" (expected running)`},
		{"created", compose.ServiceStatus{State: "created"}, `is in state "created" (expected running)`},
		{"dead", compose.ServiceStatus{State: "dead"}, `is in state "dead" (expected running)`},
		{"paused", compose.ServiceStatus{State: "paused"}, `is in state "paused" (expected running)`},
	}
	for _, testCase := range cases {
		if got := testCase.status.Problem(); got != testCase.problem {
			t.Errorf("%s: Problem() = %q, want %q", testCase.name, got, testCase.problem)
		}
	}
}

func TestPs_EmptyReturnsNil(t *testing.T) {
	for _, out := range []string{"", "[]", "null"} {
		conn := &mockConn{responders: []responder{{match: "ps", stdout: out}}}
		executor := newExec(t, conn, "/srv/apps/myapp")
		services, err := executor.Ps(context.Background(), []string{"compose.yaml"})
		if err != nil {
			t.Fatalf("Ps(%q): %v", out, err)
		}
		if services != nil {
			t.Errorf("Ps(%q): expected nil, got %v", out, services)
		}
	}
}

// Deploy

func TestDeploy_HappyPath(t *testing.T) {
	psJSON := `{"Name":"app-web-1","Service":"web","State":"running","Status":"Up"}`
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stdout: "{}"},
			{match: "mv"},
			{match: "rm -rf"},
			{match: "up", stdout: ""},
			{match: "ps", stdout: psJSON},
		},
	}

	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	result, err := executor.Deploy(context.Background(), bundle, opts)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(result.Services) != 1 {
		t.Errorf("services: got %d, want 1", len(result.Services))
	}

	// Verify command order: mkdir → config → mv → rm → up → ps
	expectSubstrings := []string{"mkdir", "config", "mv", "up", "ps"}
	cmdLog := strings.Join(conn.runLog, "|")
	for _, sub := range expectSubstrings {
		if !strings.Contains(cmdLog, sub) {
			t.Errorf("expected %q in command log, got: %v", sub, conn.runLog)
		}
	}
}

func TestDeploy_RuntimeCheckFailure_ExitedContainer(t *testing.T) {
	psJSON := `{"Name":"app-web-1","Service":"web","State":"exited","Status":"Exited (1) 2 seconds ago","ExitCode":1}`
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stdout: "{}"},
			{match: "mv"},
			{match: "rm -rf"},
			{match: "up", stdout: ""},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	_, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil {
		t.Fatal("expected error for exited container, got nil")
	}
	if !strings.Contains(err.Error(), "runtime check") {
		t.Errorf("error should mention 'runtime check': %v", err)
	}
	if !strings.Contains(err.Error(), "exited") {
		t.Errorf("error should mention the bad state: %v", err)
	}
}

func TestDeploy_RuntimeCheck_CompletedOneShotPasses(t *testing.T) {
	psJSON := `{"Service":"migrate","State":"exited","Status":"Exited (0) 1 second ago","ExitCode":0}
{"Service":"web","State":"running","Status":"Up 2 seconds"}`
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stdout: "{}"},
			{match: "mv"},
			{match: "rm -rf"},
			{match: "up", stdout: ""},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	result, err := executor.Deploy(context.Background(), bundle, opts)
	if err != nil {
		t.Fatalf("a service that exited 0 must pass the runtime check: %v", err)
	}
	if len(result.Services) != 2 {
		t.Errorf("services: got %d, want 2", len(result.Services))
	}
}

func TestDeploy_RuntimeCheckFailure_UnhealthyContainer(t *testing.T) {
	psJSON := `{"Service":"web","State":"running","Health":"unhealthy","Status":"Up 5 seconds (unhealthy)"}`
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stdout: "{}"},
			{match: "mv"},
			{match: "rm -rf"},
			{match: "up", stdout: ""},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	_, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil || !strings.Contains(err.Error(), `runtime check: service "web" is unhealthy`) {
		t.Fatalf("expected unhealthy runtime check failure, got: %v", err)
	}
}

func TestDeploy_RuntimeCheckFailure_RestartingContainer(t *testing.T) {
	psJSON := `{"Name":"app-web-1","Service":"web","State":"restarting","Status":"Restarting (1) 1 second ago"}`
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stdout: "{}"},
			{match: "mv"},
			{match: "rm -rf"},
			{match: "up", stdout: ""},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	_, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil {
		t.Fatal("expected error for restarting container, got nil")
	}
	if !strings.Contains(err.Error(), "runtime check") {
		t.Errorf("error should mention 'runtime check': %v", err)
	}
}

func TestDeploy_RuntimeCheckFailure_PsError(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stdout: "{}"},
			{match: "mv"},
			{match: "rm -rf"},
			{match: "up", stdout: ""},
			{match: "ps", stderr: "permission denied", err: fmt.Errorf("exit 1")},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	_, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil {
		t.Fatal("expected error when ps fails, got nil")
	}
	if !strings.Contains(err.Error(), "runtime check") {
		t.Errorf("error should mention 'runtime check': %v", err)
	}
}

func TestDeploy_RuntimeCheckFailure_ReturnsPartialResult(t *testing.T) {
	// Even on runtime check failure the result with service states is returned
	// so the caller can log which services are in a bad state.
	psJSON := `{"Name":"app-web-1","Service":"web","State":"exited","Status":"Exited (1)","ExitCode":1}`
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stdout: "{}"},
			{match: "mv"},
			{match: "rm -rf"},
			{match: "up", stdout: "some output"},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	result, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil {
		t.Fatal("expected error for exited container")
	}
	if result == nil {
		t.Fatal("result should be non-nil even on runtime check failure")
	}
	if len(result.Services) != 1 || result.Services[0].State != "exited" {
		t.Errorf("result.Services should carry the bad state, got: %+v", result.Services)
	}
}

func TestDeploy_PreflightFailureCleansStagingAndReturnsError(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: "mkdir"},
			{match: "config", stderr: "invalid yaml", err: fmt.Errorf("exit 1")},
			{match: "rm -rf"},
		},
	}

	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "bad: yaml:"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	_, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil {
		t.Fatal("expected error from failed preflight, got nil")
	}
	if !strings.Contains(err.Error(), "preflight") {
		t.Errorf("error should mention preflight: %v", err)
	}

	// rm -rf .staging must have been called
	cleanupCalled := false
	for _, command := range conn.runLog {
		if strings.Contains(command, "rm -rf") && strings.Contains(command, ".staging") {
			cleanupCalled = true
		}
	}
	if !cleanupCalled {
		t.Errorf("expected staging cleanup, commands: %v", conn.runLog)
	}

	// docker compose up must NOT have been called
	for _, command := range conn.runLog {
		if strings.Contains(command, " up") {
			t.Errorf("compose up should not be called after preflight failure, got: %q", command)
		}
	}
}

func TestDeploy_NoComposeFilesError(t *testing.T) {
	executor := newExec(t, &mockConn{}, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": ""})
	_, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{})
	if err == nil {
		t.Fatal("expected error for empty ComposeFiles")
	}
}

func TestDeploy_FilesUploadedToStaging(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: "config", stdout: "{}"},
		},
	}

	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{
		"compose.yaml": "services: {}\n",
		".env":         "FOO=bar\n",
	})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	// Ignore the overall error since the mock mv commands return empty strings
	executor.Deploy(context.Background(), bundle, opts) //nolint:errcheck

	// Both files should have been uploaded to .staging/
	for _, file := range bundle.Files {
		found := false
		for _, upload := range conn.uploadLog {
			if strings.Contains(upload, ".staging/"+file.RemoteName) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected %q to be uploaded to .staging, uploads: %v", file.RemoteName, conn.uploadLog)
		}
	}
}

// PersistFiles

func TestDeploy_PersistFiles_CopiedFromLiveToStaging(t *testing.T) {
	psJSON := `{"Service":"web","State":"running"}`
	conn := &mockConn{
		responders: []responder{
			{match: "config", stdout: "{}"},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{
		ComposeFiles: []string{"compose.yaml"},
		PersistFiles: []string{".env"},
	}

	executor.Deploy(context.Background(), bundle, opts) //nolint:errcheck

	found := false
	for _, command := range conn.runLog {
		if strings.Contains(command, "if [ -f") && strings.Contains(command, ".env") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected a persist-file copy command for .env, commands: %v", conn.runLog)
	}
}

func TestDeploy_PersistFiles_CopiedBeforePreflight(t *testing.T) {
	psJSON := `{"Service":"web","State":"running"}`
	conn := &mockConn{
		responders: []responder{
			{match: "config", stdout: "{}"},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{
		ComposeFiles: []string{"compose.yaml"},
		PersistFiles: []string{".env"},
	}

	executor.Deploy(context.Background(), bundle, opts) //nolint:errcheck

	copyIdx, preflightIdx := -1, -1
	for i, command := range conn.runLog {
		if strings.Contains(command, "if [ -f") && strings.Contains(command, ".env") {
			copyIdx = i
		}
		if strings.Contains(command, "config") {
			preflightIdx = i
		}
	}
	if copyIdx == -1 {
		t.Fatal("copy command not found")
	}
	if preflightIdx == -1 {
		t.Fatal("preflight command not found")
	}
	if copyIdx >= preflightIdx {
		t.Errorf("copy (idx %d) should run before preflight (idx %d)", copyIdx, preflightIdx)
	}
}

func TestDeploy_PersistFiles_MultiplePersistFiles(t *testing.T) {
	psJSON := `{"Service":"web","State":"running"}`
	conn := &mockConn{
		responders: []responder{
			{match: "config", stdout: "{}"},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{
		ComposeFiles: []string{"compose.yaml"},
		PersistFiles: []string{".env", "secrets.env"},
	}

	executor.Deploy(context.Background(), bundle, opts) //nolint:errcheck

	var copyCount int
	for _, command := range conn.runLog {
		if strings.Contains(command, "if [ -f") {
			copyCount++
		}
	}
	if copyCount != 2 {
		t.Errorf("expected 2 copy commands, got %d; commands: %v", copyCount, conn.runLog)
	}
}

func TestDeploy_NoPersistFiles_NoCopyCommand(t *testing.T) {
	psJSON := `{"Service":"web","State":"running"}`
	conn := &mockConn{
		responders: []responder{
			{match: "config", stdout: "{}"},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	executor.Deploy(context.Background(), bundle, opts) //nolint:errcheck

	for _, command := range conn.runLog {
		if strings.Contains(command, "if [ -f") {
			t.Errorf("unexpected copy command when PersistFiles is empty: %q", command)
		}
	}
}

// The persist copy must be guarded so the repo bundle's file takes precedence:
// the host file is only restored when staging doesn't already have it.
func TestDeploy_PersistFiles_GuardedByBundlePrecedence(t *testing.T) {
	psJSON := `{"Service":"web","State":"running"}`
	conn := &mockConn{
		responders: []responder{
			{match: "config", stdout: "{}"},
			{match: "ps", stdout: psJSON},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{
		ComposeFiles: []string{"compose.yaml"},
		PersistFiles: []string{".env"},
	}

	executor.Deploy(context.Background(), bundle, opts) //nolint:errcheck

	var copyCommand string
	for _, command := range conn.runLog {
		if strings.Contains(command, "if [ -f") && strings.Contains(command, ".env") {
			copyCommand = command
			break
		}
	}
	if copyCommand == "" {
		t.Fatalf("persist copy command not found: %v", conn.runLog)
	}
	// The "! -e <staging path>" guard makes the copy a no-op when the bundle
	// already shipped the file, so the committed version is never overwritten.
	if !strings.Contains(copyCommand, "! -e") {
		t.Errorf("persist copy missing bundle-precedence guard (! -e): %q", copyCommand)
	}
	if !strings.Contains(copyCommand, ".staging/.env") {
		t.Errorf("persist copy guard should reference the staging path: %q", copyCommand)
	}
}

func TestDeploy_PersistFiles_CopyFailure_AbortsDeploy(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: "if [ -f", err: fmt.Errorf("permission denied")},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{
		ComposeFiles: []string{"compose.yaml"},
		PersistFiles: []string{".env"},
	}

	_, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil {
		t.Fatal("expected error when persist file copy fails, got nil")
	}
	if !strings.Contains(err.Error(), "copy persist file") {
		t.Errorf("error should mention 'copy persist file': %v", err)
	}

	// Preflight and compose up must not have been called.
	for _, command := range conn.runLog {
		if strings.Contains(command, "compose") && strings.Contains(command, "config") {
			t.Errorf("preflight should not run after copy failure, got: %q", command)
		}
		if strings.Contains(command, " up") {
			t.Errorf("compose up should not run after copy failure, got: %q", command)
		}
	}
}

// Down

func TestDown(t *testing.T) {
	conn := &mockConn{}
	executor := newExec(t, conn, "/srv/apps/myapp")
	if err := executor.Down(context.Background(), []string{"compose.yaml"}); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if len(conn.runLog) != 1 || !strings.Contains(conn.runLog[0], "down") {
		t.Errorf("expected down command, got %v", conn.runLog)
	}
}

// Bundle

func TestBundleValidate(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		bundle := makeBundle(t, map[string]string{"compose.yaml": ""})
		if err := bundle.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
	t.Run("missing local file", func(t *testing.T) {
		bundle := &compose.Bundle{Files: []compose.BundleFile{
			{LocalPath: "/nonexistent/file.yaml", RemoteName: "compose.yaml"},
		}}
		if err := bundle.Validate(); err == nil {
			t.Fatal("expected error for missing local file, got nil")
		}
	})
	t.Run("empty RemoteName", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "file.yaml")
		if err := os.WriteFile(path, nil, 0644); err != nil {
			t.Fatal(err)
		}
		bundle := &compose.Bundle{Files: []compose.BundleFile{
			{LocalPath: path, RemoteName: ""},
		}}
		if err := bundle.Validate(); err == nil {
			t.Fatal("expected error for empty RemoteName, got nil")
		}
	})
}

// A mockConn that can stream, recording the commands it streamed.
type streamConn struct {
	*mockConn
	streamed []string
}

func (conn *streamConn) Stream(_ context.Context, command string, stdout, stderr io.Writer) error {
	conn.streamed = append(conn.streamed, command)
	out, errOut, err := conn.Run(context.Background(), command)
	_, _ = io.WriteString(stdout, out)
	_, _ = io.WriteString(stderr, errOut)
	return err
}

func TestDeploy_ComposeUpOutput(t *testing.T) {
	psJSON := `{"Name":"app-web-1","Service":"web","State":"running","Status":"Up"}`
	for _, tc := range []struct {
		name   string
		upErr  error
		stream bool
	}{
		{name: "streamed", stream: true},
		{name: "buffered fallback", stream: false},
		{name: "failed up is still recorded", upErr: fmt.Errorf("exit status 1"), stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockConn{responders: []responder{
				{match: "up --detach", stdout: "Container started\n", stderr: "Pulling web\n", err: tc.upErr},
				{match: "ps", stdout: psJSON},
			}}
			var conn ssh.Connection = mock
			streaming := &streamConn{mockConn: mock}
			if tc.stream {
				conn = streaming
			}
			var output strings.Builder
			executor := compose.NewExecutor(conn, "/srv/apps/myapp", "myapp", slog.Default())
			bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})

			_, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}, Output: &output})
			if (err != nil) != (tc.upErr != nil) || (err != nil && !strings.Contains(err.Error(), "stderr: Pulling web")) {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(output.String(), "Container started\n") || !strings.Contains(output.String(), "Pulling web\n") {
				t.Errorf("output = %q", output.String())
			}
			if tc.stream && (len(streaming.streamed) != 1 || !strings.Contains(streaming.streamed[0], "up --detach")) {
				t.Errorf("streamed commands = %q, want only compose up", streaming.streamed)
			}
		})
	}
}

// Pull

func pullConn(pullErr error) *mockConn {
	return &mockConn{
		responders: []responder{
			{match: " config", stdout: "{}"},
			{match: " pull ", stderr: "pull access denied", err: pullErr},
			{match: " images ", stdout: `[{"ID":"sha256:aaa","ContainerName":"myapp-web-1","Repository":"nginx","Tag":"latest"}]`},
			{match: " ps ", stdout: `{"Service":"web","State":"running"}`},
		},
	}
}

func commandIndex(t *testing.T, log []string, substring string) int {
	t.Helper()
	for index, command := range log {
		if strings.Contains(command, substring) {
			return index
		}
	}
	t.Fatalf("no command contains %q: %v", substring, log)
	return -1
}

func TestDeploy_PullRunsInStagingBeforeSwap(t *testing.T) {
	conn := pullConn(nil)
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	var pullOutput strings.Builder
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}, Pull: true, PullOutput: &pullOutput}

	if _, err := executor.Deploy(context.Background(), bundle, opts); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	preflight := commandIndex(t, conn.runLog, " config")
	pull := commandIndex(t, conn.runLog, " pull ")
	swap := commandIndex(t, conn.runLog, "mv ")
	if preflight >= pull || pull >= swap {
		t.Errorf("want preflight < pull < swap, got %d, %d, %d: %v", preflight, pull, swap, conn.runLog)
	}
	pullCommand := conn.runLog[pull]
	if !strings.HasPrefix(pullCommand, "cd '/srv/apps/myapp.staging' && ") || !strings.HasSuffix(pullCommand, " pull --ignore-buildable") {
		t.Errorf("pull command: %s", pullCommand)
	}
	if !strings.Contains(pullOutput.String(), "pull access denied") {
		t.Errorf("pull output not copied to PullOutput: %q", pullOutput.String())
	}
}

func TestDeploy_WithoutPullDoesNotPull(t *testing.T) {
	conn := pullConn(nil)
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	result, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	for _, command := range conn.runLog {
		if strings.Contains(command, " pull ") || strings.Contains(command, " images ") {
			t.Errorf("deploy without pull ran %q", command)
		}
	}
	if result.Images != nil {
		t.Errorf("deploy without pull reported images: %+v", result.Images)
	}
}

func TestDeploy_PullFailureLeavesHostUnchanged(t *testing.T) {
	conn := pullConn(fmt.Errorf("exit 1"))
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	opts := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}, Pull: true}

	result, err := executor.Deploy(context.Background(), bundle, opts)
	if err == nil || !strings.HasPrefix(err.Error(), "pull: ") || !strings.Contains(err.Error(), "pull access denied") {
		t.Fatalf("want a pull error with stderr, got: %v", err)
	}
	if result != nil {
		t.Errorf("want no result, got %+v", result)
	}
	for _, command := range conn.runLog {
		if strings.Contains(command, "mv ") || strings.Contains(command, " up ") {
			t.Errorf("failed pull must not swap or bring services up, ran %q", command)
		}
	}
	if last := conn.runLog[len(conn.runLog)-1]; last != "rm -rf '/srv/apps/myapp.staging'" {
		t.Errorf("staging not cleaned up last, got %q", last)
	}
}

func TestDeploy_PullReportsImageChanges(t *testing.T) {
	images := []string{
		`[{"ID":"sha256:old","ContainerName":"myapp-web-1","Repository":"nginx","Tag":"latest"},
		  {"ID":"sha256:same","ContainerName":"myapp-db-1","Repository":"postgres","Tag":"16"}]`,
		`[{"ID":"sha256:new","ContainerName":"myapp-web-1","Repository":"nginx","Tag":"latest"},
		  {"ID":"sha256:same","ContainerName":"myapp-db-1","Repository":"postgres","Tag":"16"},
		  {"ID":"sha256:fresh","ContainerName":"myapp-cache-1","Repository":"redis","Tag":"7"}]`,
	}
	conn := &sequenceConn{mockConn: pullConn(nil), match: " images ", outputs: images}
	executor := compose.NewExecutor(conn, "/srv/apps/myapp", "myapp", slog.Default())
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})

	result, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}, Pull: true})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	want := []compose.ImageChange{
		{Container: "myapp-cache-1", Image: "redis:7", From: "", To: "sha256:fresh"},
		{Container: "myapp-web-1", Image: "nginx:latest", From: "sha256:old", To: "sha256:new"},
	}
	if result.Images == nil || fmt.Sprint(result.Images.Changed) != fmt.Sprint(want) {
		t.Errorf("image changes:\ngot  %+v\nwant %+v", result.Images, want)
	}
	before := commandIndex(t, conn.runLog, " images ")
	if !strings.HasPrefix(conn.runLog[before], "cd '/srv/apps/myapp.staging' ") {
		t.Errorf("images before the pull must run in staging: %s", conn.runLog[before])
	}
}

// Without the images before the pull, every container would look new.
func TestDeploy_PullWithUnknownImagesHasNoReport(t *testing.T) {
	for name, errs := range map[string][]error{
		"both fail":   {fmt.Errorf("unknown command"), fmt.Errorf("unknown command")},
		"before fail": {fmt.Errorf("connection reset"), nil},
		"after fail":  {nil, fmt.Errorf("connection reset")},
	} {
		images := `[{"ID":"sha256:a","ContainerName":"myapp-web-1","Repository":"nginx","Tag":"latest"}]`
		conn := &sequenceConn{mockConn: pullConn(nil), match: " images ", outputs: []string{images}, errs: errs}
		executor := compose.NewExecutor(conn, "/srv/apps/myapp", "myapp", slog.Default())
		bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})

		result, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}, Pull: true})
		if err != nil {
			t.Fatalf("%s: a failed image listing must not fail the deploy: %v", name, err)
		}
		if result.Images != nil {
			t.Errorf("%s: want no image report, got %+v", name, result.Images)
		}
	}
}

func TestImages_ParsesArrayAndLines(t *testing.T) {
	for name, output := range map[string]string{
		"array": `[{"ID":"sha256:a","ContainerName":"p-web-1","Repository":"nginx","Tag":"1"}]`,
		"lines": `{"ID":"sha256:a","ContainerName":"p-web-1","Repository":"nginx","Tag":"1"}` + "\n",
	} {
		conn := &mockConn{responders: []responder{{match: "images", stdout: output}}}
		images, err := newExec(t, conn, "/srv/apps/myapp").Images(context.Background(), "/srv/apps/myapp", []string{"compose.yaml"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if image := images["p-web-1"]; image.ID != "sha256:a" || image.Repository != "nginx" || image.Tag != "1" {
			t.Errorf("%s: got %+v", name, images)
		}
	}
	conn := &mockConn{responders: []responder{{match: "images", stdout: "[]"}}}
	images, err := newExec(t, conn, "/srv/apps/myapp").Images(context.Background(), "/srv/apps/myapp", []string{"compose.yaml"})
	if err != nil || images == nil || len(images) != 0 {
		t.Errorf("empty output: got %v, %v; want an empty map", images, err)
	}
}

// A mockConn that returns outputs in turn for commands containing match.
type sequenceConn struct {
	*mockConn
	match   string
	outputs []string
	errs    []error
	calls   int
}

func (conn *sequenceConn) Run(ctx context.Context, command string) (string, string, error) {
	if !strings.Contains(command, conn.match) {
		return conn.mockConn.Run(ctx, command)
	}
	conn.mockConn.Run(ctx, command) //nolint:errcheck
	output := conn.outputs[min(conn.calls, len(conn.outputs)-1)]
	var err error
	if conn.calls < len(conn.errs) {
		err = conn.errs[conn.calls]
	}
	conn.calls++
	return output, "", err
}

// Logs

func TestLogs_BuildsCommand(t *testing.T) {
	for _, tc := range []struct {
		options compose.LogsOptions
		suffix  string
	}{
		{compose.LogsOptions{}, " logs --no-color"},
		{compose.LogsOptions{Tail: "100"}, " logs --no-color --tail '100'"},
		{compose.LogsOptions{Tail: "all", Follow: true, Services: []string{"web", "db"}}, " logs --no-color --tail 'all' --follow -- 'web' 'db'"},
	} {
		conn := &mockConn{}
		var output strings.Builder
		if err := newExec(t, conn, "/srv/apps/myapp").Logs(context.Background(), []string{"compose.yaml"}, tc.options, &output); err != nil {
			t.Fatalf("%+v: %v", tc.options, err)
		}
		want := "cd '/srv/apps/myapp' && docker compose --project-name 'myapp' -f 'compose.yaml'" + tc.suffix
		if len(conn.runLog) != 1 || conn.runLog[0] != want {
			t.Errorf("%+v:\n got  %q\n want %q", tc.options, conn.runLog, want)
		}
	}
}

func TestLogs_StreamsStdoutAndStderr(t *testing.T) {
	conn := &streamConn{mockConn: &mockConn{responders: []responder{
		{match: " logs ", stdout: "web-1  | line\n", stderr: "no such service: wbe\n", err: fmt.Errorf("exit status 1")},
	}}}
	executor := compose.NewExecutor(conn, "/srv/apps/myapp", "myapp", slog.Default())
	var output strings.Builder
	err := executor.Logs(context.Background(), []string{"compose.yaml"}, compose.LogsOptions{}, &output)
	if output.String() != "web-1  | line\nno such service: wbe\n" {
		t.Errorf("output = %q, want stdout then stderr", output.String())
	}
	// The output already shows stderr, so the error does not repeat it.
	if err == nil || err.Error() != "compose logs: exit status 1" {
		t.Errorf("err = %v", err)
	}
	if len(conn.streamed) != 1 {
		t.Errorf("logs must stream, streamed %q", conn.streamed)
	}
}

// Runtime check

func TestDeploy_RuntimeCheckCoversOnlyActiveServices(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: " config --services", stdout: "web\nworker\n"},
			{match: " config", stdout: "{}"},
			{match: " ps ", stdout: `{"Service":"web","State":"running"}`},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	if _, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	services := commandIndex(t, conn.runLog, " config --services")
	ps := commandIndex(t, conn.runLog, " ps ")
	if services > ps || !strings.HasPrefix(conn.runLog[services], "cd '/srv/apps/myapp' && ") {
		t.Errorf("active services must be listed in the live dir before ps: %v", conn.runLog)
	}
	if !strings.HasSuffix(conn.runLog[ps], " ps --all --format json -- 'web' 'worker'") {
		t.Errorf("ps must be limited to the active services: %s", conn.runLog[ps])
	}
}

func TestDeploy_RuntimeCheckWithoutActiveServicesSkipsPs(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: " config --services", stdout: "\n"},
			{match: " config", stdout: "{}"},
			{match: " ps ", stdout: `{"Service":"tool","State":"exited","ExitCode":4}`},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	if _, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	for _, command := range conn.runLog {
		if strings.Contains(command, " ps ") {
			t.Errorf("ps without services lists every container, ran %q", command)
		}
	}
}

func TestDeploy_RuntimeCheckServicesFailure(t *testing.T) {
	conn := &mockConn{
		responders: []responder{
			{match: " config --services", stderr: "boom", err: fmt.Errorf("exit 1")},
			{match: " config", stdout: "{}"},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	_, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}})
	if err == nil || !strings.HasPrefix(err.Error(), "runtime check: compose config --services: ") {
		t.Errorf("err = %v", err)
	}
}

func TestDeploy_RuntimeCheckWaitsForContainersToSettle(t *testing.T) {
	compose.RuntimeSettle = 100 * time.Millisecond
	t.Cleanup(func() { compose.RuntimeSettle = 0 })
	executor := newExec(t, &mockConn{responders: []responder{{match: " config --services", stdout: "web\n"}, {match: " config", stdout: "{}"}}}, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	options := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}

	start := time.Now()
	if _, err := executor.Deploy(context.Background(), bundle, options); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if elapsed := time.Since(start); elapsed < compose.RuntimeSettle {
		t.Errorf("runtime check ran after %v, want at least %v", elapsed, compose.RuntimeSettle)
	}

	compose.RuntimeSettle = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := executor.Deploy(ctx, bundle, options); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a cancelled deploy must stop waiting, got %v", err)
	}
}

// Health checks

func healthDeploy(t *testing.T, timeout time.Duration, psSequence ...string) (*mockConn, string, error) {
	t.Helper()
	conn := &mockConn{
		responders: []responder{
			{match: " config --services", stdout: "web\napi\n"},
			{match: " config", stdout: "{}"},
			{match: " ps ", sequence: psSequence},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	var output strings.Builder
	_, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{
		ComposeFiles:  []string{"compose.yaml"},
		HealthTimeout: timeout,
		HealthOutput:  &output,
	})
	return conn, output.String(), err
}

func psCount(conn *mockConn) int {
	count := 0
	for _, command := range conn.runLog {
		if strings.Contains(command, " ps ") {
			count++
		}
	}
	return count
}

const (
	webStarting = `{"Name":"myapp-web-1","Service":"web","State":"running","Health":"starting"}`
	webHealthy  = `{"Name":"myapp-web-1","Service":"web","State":"running","Health":"healthy"}`
	apiStarting = `{"Name":"myapp-api-1","Service":"api","State":"running","Health":"starting"}`
	apiHealthy  = `{"Name":"myapp-api-1","Service":"api","State":"running","Health":"healthy"}`
)

func TestDeploy_HealthCheckWaitsUntilHealthy(t *testing.T) {
	conn, output, err := healthDeploy(t, time.Minute,
		webStarting+"\n"+apiStarting,
		webHealthy+"\n"+apiStarting,
		webHealthy+"\n"+apiHealthy,
	)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if got := psCount(conn); got != 3 {
		t.Errorf("ps ran %d times, want 3", got)
	}
	want := "Waiting for health checks: web, api\nweb is healthy after 0s\napi is healthy after 0s\n"
	if output != want {
		t.Errorf("output = %q, want %q", output, want)
	}
}

func TestDeploy_HealthCheckWithoutStartingContainersDoesNotWait(t *testing.T) {
	conn, output, err := healthDeploy(t, time.Minute, webHealthy+"\n"+`{"Service":"api","State":"running"}`)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if got := psCount(conn); got != 1 {
		t.Errorf("ps ran %d times, want 1", got)
	}
	if output != "" {
		t.Errorf("expected no health output, got: %q", output)
	}
}

func TestDeploy_HealthCheckBecomesUnhealthy(t *testing.T) {
	_, _, err := healthDeploy(t, time.Minute,
		webStarting,
		`{"Name":"myapp-web-1","Service":"web","State":"running","Health":"unhealthy"}`,
	)
	if err == nil || err.Error() != `runtime check: service "web" is unhealthy` {
		t.Errorf("err = %v", err)
	}
}

func TestDeploy_HealthCheckWaitCatchesCrash(t *testing.T) {
	_, _, err := healthDeploy(t, time.Minute,
		webStarting+"\n"+`{"Name":"myapp-api-1","Service":"api","State":"running"}`,
		webStarting+"\n"+`{"Name":"myapp-api-1","Service":"api","State":"restarting"}`,
	)
	if err == nil || !strings.Contains(err.Error(), `service "api" is in state "restarting"`) {
		t.Errorf("err = %v", err)
	}
}

func TestDeploy_HealthCheckTimeout(t *testing.T) {
	conn, _, err := healthDeploy(t, 20*time.Millisecond, webStarting)
	if err == nil || err.Error() != `runtime check: service "web" did not pass its health check within 20ms` {
		t.Errorf("err = %v", err)
	}
	if got := psCount(conn); got < 2 {
		t.Errorf("ps ran %d times, want a check after the first", got)
	}
}

func TestDeploy_HealthTimeoutIncludesSettle(t *testing.T) {
	compose.RuntimeSettle = 50 * time.Millisecond
	t.Cleanup(func() { compose.RuntimeSettle = 0 })
	conn, _, err := healthDeploy(t, 30*time.Millisecond, webStarting)
	if err == nil || !strings.Contains(err.Error(), "did not pass its health check") {
		t.Errorf("err = %v", err)
	}
	if got := psCount(conn); got != 1 {
		t.Errorf("ps ran %d times, want 1: the timeout counts from the end of up", got)
	}
}

func TestDeploy_ZeroHealthTimeoutSkipsWait(t *testing.T) {
	conn, _, err := healthDeploy(t, 0, webStarting)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if got := psCount(conn); got != 1 {
		t.Errorf("ps ran %d times, want 1", got)
	}
}

func TestDeploy_HealthCheckWaitStopsOnCancel(t *testing.T) {
	compose.HealthPoll = time.Hour
	t.Cleanup(func() { compose.HealthPoll = time.Millisecond })
	conn := &mockConn{
		responders: []responder{
			{match: " config --services", stdout: "web\n"},
			{match: " config", stdout: "{}"},
			{match: " ps ", stdout: webStarting},
		},
	}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	result, err := executor.Deploy(ctx, bundle, compose.DeployOptions{
		ComposeFiles:  []string{"compose.yaml"},
		HealthTimeout: time.Minute,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a cancelled deploy must stop waiting, got %v", err)
	}
	if result == nil || len(result.Services) != 1 {
		t.Errorf("expected the last observed services, got %+v", result)
	}
}

// Bind mounts from the deploy directory

const bindConfig = `{"services":{
	"db":{"volumes":[
		{"type":"bind","source":"/srv/apps/myapp.staging/data","target":"/data"},
		{"type":"bind","source":"/srv/apps/myapp.staging/data","target":"/data2"},
		{"type":"bind","source":"/srv/apps/myapp/logs","target":"/logs"},
		{"type":"bind","source":"/srv/apps/myapp.staging/nginx.conf","target":"/etc/nginx.conf"},
		{"type":"bind","source":"/srv/apps/myapp.staging","target":"/app"},
		{"type":"bind","source":"/srv/shared","target":"/shared"},
		{"type":"volume","source":"pgdata","target":"/var/lib/postgresql"}]},
	"web":{"volumes":[{"type":"bind","source":"/srv/apps/myapp.staging/data","target":"/data"}]}}}`

func TestPreflight_ChecksBindMountsFromTheDeployDirectory(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "for p in", stdout: "data\nlogs\n"},
		{match: "config", stdout: bindConfig},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	err := executor.Preflight(context.Background(), "/srv/apps/myapp.staging", []string{"compose.yaml"})

	check := conn.runLog[len(conn.runLog)-1]
	if want := `cd '/srv/apps/myapp.staging' && for p in 'data' 'logs' 'nginx.conf'; do`; !strings.HasPrefix(check, want) {
		t.Errorf("check = %q, want the sources inside the deploy dir only, from %q", check, want)
	}
	if err == nil {
		t.Fatal("expected an error for the missing sources")
	}
	for _, want := range []string{"./data (db, web), ./logs (db).", "./logs (db)", "/srv/apps/myapp", "named volume", "extra_files", ".gitkeep"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "nginx.conf") {
		t.Errorf("a shipped source is not missing: %v", err)
	}
}

func TestPreflight_PassesWhenBindMountSourcesExist(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "for p in", stdout: ""},
		{match: "config", stdout: bindConfig},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	if err := executor.Preflight(context.Background(), "/srv/apps/myapp.staging", []string{"compose.yaml"}); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
}

func TestPreflight_SkipsTheCheckWithoutBindMountsFromTheDeployDirectory(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "config", stdout: `{"services":{"web":{"volumes":[{"type":"bind","source":"/srv/apps/myapp.staging","target":"/app"},{"type":"bind","source":"/srv/apps/myapp-other/x","target":"/x"}]}}}`},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	if err := executor.Preflight(context.Background(), "/srv/apps/myapp.staging", []string{"compose.yaml"}); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(conn.runLog) != 1 {
		t.Errorf("only compose config should run, got %v", conn.runLog)
	}
}

func TestDeploy_MissingBindMountSourceLeavesTheHostUnchanged(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "for p in", stdout: "data\n"},
		{match: "config", stdout: bindConfig},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	_, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}})
	if err == nil || !strings.HasPrefix(err.Error(), "preflight: bind mounts from the deploy directory") {
		t.Fatalf("err = %v", err)
	}
	for _, command := range conn.runLog {
		if strings.Contains(command, "mv ") || strings.Contains(command, " up ") {
			t.Errorf("the live dir must stay untouched, ran %q", command)
		}
	}
	if last := conn.runLog[len(conn.runLog)-1]; last != "rm -rf '/srv/apps/myapp.staging'" {
		t.Errorf("staging must be removed last, got %q", last)
	}
}

// Removing deploy dirs

func TestDeploy_RemovesThePreviousDirAfterUp(t *testing.T) {
	conn := &mockConn{responders: []responder{{match: "config", stdout: "{}"}}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	if _, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	var removals []int
	for i, command := range conn.runLog {
		if command == "rm -rf '/srv/apps/myapp.old'" {
			removals = append(removals, i)
		}
	}
	swap := commandIndex(t, conn.runLog, "mv '/srv/apps/myapp.staging' '/srv/apps/myapp'")
	up := commandIndex(t, conn.runLog, " up ")
	if len(removals) != 2 || removals[0] > swap || removals[1] < up {
		t.Errorf("the previous dir must be removed before the swap and after up, got %v", conn.runLog)
	}
}

func TestDeploy_RemovesFilesOfOtherUsersWithAHelperContainer(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "docker run"},
		{match: "rm -rf '/srv/apps/myapp.old'", stderr: "rm: cannot remove '/srv/apps/myapp.old/data/x': Permission denied", err: fmt.Errorf("exit 1")},
		{match: "config", stdout: "{}"},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	if _, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	helper := conn.runLog[commandIndex(t, conn.runLog, "docker run")]
	want := `docker run --rm --network none --security-opt label=disable --user 0:0 --mount 'type=bind,"source=/srv/apps/myapp.old",target=/target' ` +
		compose.CleanupImage + " find /target -mindepth 1 -delete && rm -rf '/srv/apps/myapp.old'"
	if helper != want {
		t.Errorf("helper = %q, want %q", helper, want)
	}
	if swap := commandIndex(t, conn.runLog, "mv '/srv/apps/myapp.staging'"); commandIndex(t, conn.runLog, "docker run") > swap {
		t.Errorf("a leftover previous dir must be removed before the swap: %v", conn.runLog)
	}
}

func TestDeploy_UnremovablePreviousDirStopsBeforeTheSwap(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "docker run", stderr: "Unable to find image", err: fmt.Errorf("exit 125")},
		{match: "rm -rf '/srv/apps/myapp.old'", stderr: "rm: cannot remove '/srv/apps/myapp.old/data/x': Permission denied\n", err: fmt.Errorf("exit 1")},
		{match: "config", stdout: "{}"},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	_, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}})
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"remove leftover previous dir", "Permission denied. Remove it as root", "Unable to find image"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	for _, command := range conn.runLog {
		if strings.HasPrefix(command, "( [ ! -d") || strings.Contains(command, " up ") {
			t.Errorf("the deploy must stop before the swap, ran %q", command)
		}
	}
	if last := conn.runLog[len(conn.runLog)-1]; last != "rm -rf '/srv/apps/myapp.staging'" {
		t.Errorf("staging must be removed, last command %q", last)
	}
}

func TestRemoveDirs(t *testing.T) {
	conn := &mockConn{}
	if err := newExec(t, conn, "/srv/apps/myapp").RemoveDirs(context.Background()); err != nil {
		t.Fatalf("RemoveDirs: %v", err)
	}
	want := []string{"rm -rf '/srv/apps/myapp'", "rm -rf '/srv/apps/myapp.staging'", "rm -rf '/srv/apps/myapp.old'"}
	if !slices.Equal(conn.runLog, want) {
		t.Errorf("commands = %v, want %v", conn.runLog, want)
	}
}

// --mount takes CSV, so a source with commas or quotes is a quoted field.
func TestRemoveDirs_QuotesTheHelperMount(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "docker run"},
		{match: "rm -rf '/srv/apps/my,\"app'", err: fmt.Errorf("exit 1")},
	}}
	if err := newExec(t, conn, `/srv/apps/my,"app`).RemoveDirs(context.Background()); err != nil {
		t.Fatalf("RemoveDirs: %v", err)
	}
	helper := conn.runLog[commandIndex(t, conn.runLog, "docker run")]
	if !strings.Contains(helper, `--mount 'type=bind,"source=/srv/apps/my,""app",target=/target'`) {
		t.Errorf("helper = %q", helper)
	}
}

// The helper runs as root, so it only runs where the deploy user manages the dirs.
func TestRemoveDirs_NoHelperOutsideAWritableParent(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "test -w", err: fmt.Errorf("exit 1")},
		{match: "rm -rf '/opt/containerd'", stderr: "rm: cannot remove 'x': Permission denied\nrm: cannot remove 'y': Permission denied", err: fmt.Errorf("exit 1")},
	}}
	err := newExec(t, conn, "/opt/containerd").RemoveDirs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "remove /opt/containerd: rm: cannot remove 'x': Permission denied. Remove it as root") {
		t.Errorf("err = %v, want the first rm error and the manual fix", err)
	}
	for _, command := range conn.runLog {
		if strings.Contains(command, "docker run") {
			t.Errorf("the helper must not run, ran %q", command)
		}
	}
}

// A relative deploy_dir is in the SSH user's home. Compose reports absolute sources,
// and the helper needs an absolute mount source.
func TestRelativeDeployDirResolvesInTheHome(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "for p in", stdout: "data\n"},
		{match: "config", stdout: `{"services":{"db":{"volumes":[{"type":"bind","source":"/home/deploy/apps/myapp.staging/data","target":"/data"}]}}}`},
		{match: "pwd", stdout: "/home/deploy\n"},
	}}
	executor := newExec(t, conn, "apps/myapp")
	if err := executor.Preflight(context.Background(), "apps/myapp.staging", []string{"compose.yaml"}); err == nil || !strings.Contains(err.Error(), "./data (db)") {
		t.Errorf("Preflight: %v, want the missing ./data", err)
	}

	conn = &mockConn{responders: []responder{
		{match: "docker run"},
		{match: "rm -rf 'apps/myapp.old'", err: fmt.Errorf("exit 1")},
		{match: "pwd", stdout: "/home/deploy\n"},
	}}
	if err := newExec(t, conn, "apps/myapp").RemoveDirs(context.Background()); err != nil {
		t.Fatalf("RemoveDirs: %v", err)
	}
	if helper := conn.runLog[commandIndex(t, conn.runLog, "docker run")]; !strings.Contains(helper, `"source=/home/deploy/apps/myapp.old"`) {
		t.Errorf("helper = %q, want an absolute source", helper)
	}
}

// When up fails, containers it did not replace still mount the previous dir.
func TestDeploy_KeepsThePreviousDirWhenUpFails(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: " up ", stderr: "build failed", err: fmt.Errorf("exit 1")},
		{match: "config", stdout: "{}"},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	if _, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}); err == nil {
		t.Fatal("expected the up error")
	}
	up := commandIndex(t, conn.runLog, " up ")
	for _, command := range conn.runLog[up+1:] {
		if strings.Contains(command, "myapp.old") {
			t.Errorf("the previous dir must stay after a failed up, ran %q", command)
		}
	}
}

func TestDeploy_ReportsHelperRemovalsInTheOutput(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "docker run"},
		{match: "rm -rf '/srv/apps/myapp.old'", err: fmt.Errorf("exit 1")},
		{match: "config", stdout: "{}"},
	}}
	var output strings.Builder
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	if _, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}, Output: &output}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if !strings.Contains(output.String(), "Removed /srv/apps/myapp.old, with files of other users, from a helper container") {
		t.Errorf("output = %q", output.String())
	}
}

func TestDeploy_UnremovableStagingDirStopsTheDeploy(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "docker run", err: fmt.Errorf("exit 125")},
		{match: "rm -rf '/srv/apps/myapp.staging'", err: fmt.Errorf("exit 1")},
	}}
	executor := newExec(t, conn, "/srv/apps/myapp")
	bundle := makeBundle(t, map[string]string{"compose.yaml": "services: {}\n"})
	_, err := executor.Deploy(context.Background(), bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}})
	if err == nil || !strings.HasPrefix(err.Error(), "remove leftover staging dir: ") {
		t.Errorf("err = %v", err)
	}
	for _, command := range conn.runLog {
		if strings.HasPrefix(command, "mkdir") {
			t.Errorf("the deploy must stop before staging, ran %q", command)
		}
	}
}

func TestDown_WithoutTheProjectDirUsesTheProjectName(t *testing.T) {
	conn := &mockConn{}
	if err := newExec(t, conn, "/srv/apps/myapp").Down(context.Background(), []string{"compose.yaml"}); err != nil {
		t.Fatalf("Down: %v", err)
	}
	want := "if [ -d '/srv/apps/myapp' ]; then cd '/srv/apps/myapp' && docker compose --project-name 'myapp' -f 'compose.yaml' down --remove-orphans; " +
		"else docker compose --project-name 'myapp' down --remove-orphans; fi"
	if len(conn.runLog) != 1 || conn.runLog[0] != want {
		t.Errorf("commands = %q, want %q", conn.runLog, want)
	}
}
