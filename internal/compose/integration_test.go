//go:build integration

package compose_test

// Integration test: deploys a real minimal Compose app through an in-process
// SSH server to the local Docker Engine.
//
// Requirements:
//   - Docker installed and running locally
//   - `docker compose` (v2 plugin) available
//
// Run with:
//
//	make integration-test
//	go test -v -race -tags integration -timeout 5m ./internal/compose/...

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/ssh"
	"github.com/jancernik/deeplo/internal/testutils"
)

// minimalComposeYAML is a tiny Compose project that runs busybox indefinitely.
// We use busybox:latest (always available, tiny) with sleep so `ps` reports it running.
const minimalComposeYAML = `services:
  svc:
    image: busybox:latest
    command: ["sleep", "300"]
`

// dialLocalSSH starts an in-process SSH test server (reused from the ssh package)
// and returns an open ssh.Connection running exec commands on localhost.
func dialLocalSSH(t *testing.T) ssh.Connection {
	t.Helper()

	server, keys := testutils.StartSSHServer(t)

	dialer := ssh.NewDialer()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := dialer.Dial(ctx, ssh.DialConfig{
		Address:        "127.0.0.1",
		Port:           server.Port(),
		User:           "testuser",
		PrivateKeyFile: keys.PrivateKeyFile,
		KnownHostsFile: keys.KnownHostsFile,
	})
	if err != nil {
		t.Fatalf("dial local SSH: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestDeployIntegration(t *testing.T) {
	// Verify docker compose is available before starting.
	conn := dialLocalSSH(t)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if _, _, err := conn.Run(checkCtx, "docker compose version"); err != nil {
		t.Skipf("docker compose not available on this host: %v", err)
	}

	// Use a temp dir as the "remote" project directory.
	// Since the SSH server runs commands locally, the temp dir IS both local and remote.
	projectDir := t.TempDir()

	executor := compose.NewExecutor(conn, projectDir, "itest", slog.Default())

	// Write the compose file locally (source for the bundle).
	localDir := t.TempDir()
	composeFile := filepath.Join(localDir, "compose.yaml")
	if err := os.WriteFile(composeFile, []byte(minimalComposeYAML), 0644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	bundle := &compose.Bundle{
		Files: []compose.BundleFile{
			{LocalPath: composeFile, RemoteName: "compose.yaml"},
		},
	}
	options := compose.DeployOptions{
		ComposeFiles: []string{"compose.yaml"},
	}

	// Register cleanup BEFORE calling Deploy so containers are torn down even
	// if the test assertions below fail.
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := executor.Down(cleanCtx, options.ComposeFiles); err != nil {
			t.Logf("compose down (cleanup): %v", err)
		}
	})

	// Deploy
	deployCtx, deployCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer deployCancel()

	result, err := executor.Deploy(deployCtx, bundle, options)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	// Verify containers are running
	psCtx, psCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer psCancel()

	services, err := executor.Ps(psCtx, options.ComposeFiles)
	if err != nil {
		t.Fatalf("Ps after deploy: %v", err)
	}
	if len(services) == 0 && len(result.Services) == 0 {
		t.Error("expected at least one service running after deploy, got none")
	}

	// Find our service.
	var found *compose.ServiceStatus
	all := append(services, result.Services...)
	for index, service := range all {
		if service.Service == "svc" || strings.HasSuffix(service.Name, "-svc-1") {
			found = &all[index]
			break
		}
	}
	if found == nil {
		t.Errorf("service 'svc' not found in ps output: %+v", services)
	} else {
		state := strings.ToLower(found.State)
		if state != "running" {
			t.Errorf("service state: got %q, want running", found.State)
		}
		t.Logf("service status: name=%s state=%s status=%s", found.Name, found.State, found.Status)
	}

}

// exitingComposeYAML has a one-shot service that exits 0 and one that crashes.
const exitingComposeYAML = `services:
  svc:
    image: busybox:latest
    command: ["sleep", "300"]
  once:
    image: busybox:latest
    command: ["true"]
  crash:
    image: busybox:latest
    command: ["sh", "-c", "exit 3"]
`

// withRuntimeSettle gives crashing containers the production time to exit before the check.
func withRuntimeSettle(t *testing.T) {
	t.Helper()
	compose.RuntimeSettle = 3 * time.Second
	t.Cleanup(func() { compose.RuntimeSettle = 0 })
}

func TestDeployIntegration_RuntimeCheckSeesStoppedContainers(t *testing.T) {
	withRuntimeSettle(t)
	conn := dialLocalSSH(t)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if _, _, err := conn.Run(checkCtx, "docker compose version"); err != nil {
		t.Skipf("docker compose not available on this host: %v", err)
	}

	executor := compose.NewExecutor(conn, t.TempDir(), "itest-exit", slog.Default())
	composeFile := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(composeFile, []byte(exitingComposeYAML), 0644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	bundle := &compose.Bundle{Files: []compose.BundleFile{{LocalPath: composeFile, RemoteName: "compose.yaml"}}}
	options := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := executor.Down(cleanCtx, options.ComposeFiles); err != nil {
			t.Logf("compose down (cleanup): %v", err)
		}
	})

	deployCtx, deployCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer deployCancel()
	result, err := executor.Deploy(deployCtx, bundle, options)
	if err == nil || !strings.Contains(err.Error(), `service "crash" exited with code 3`) {
		t.Fatalf("expected the crashed service to fail the runtime check, got: %v", err)
	}
	if result == nil {
		t.Fatal("expected the observed services with the runtime check failure")
	}
	for _, service := range result.Services {
		if service.Service == "once" && service.Problem() != "" {
			t.Errorf("completed one-shot service reported as a problem: %s", service.Problem())
		}
	}
}

// movingTagComposeYAML uses a local tag that compose pull skips, so retagging it stands in
// for a new release.
const movingTagComposeYAML = `services:
  svc:
    image: deeplo-itest-moving:latest
    pull_policy: never
    command: ["sleep", "300"]
`

func TestDeployIntegration_PullReportsImageChanges(t *testing.T) {
	conn := dialLocalSSH(t)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if _, _, err := conn.Run(checkCtx, "docker compose version"); err != nil {
		t.Skipf("docker compose not available on this host: %v", err)
	}
	run := func(command string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if stdout, stderr, err := conn.Run(ctx, command); err != nil {
			t.Fatalf("%s: %v\n%s%s", command, err, stdout, stderr)
		}
	}
	run("docker pull -q busybox:latest && docker tag busybox:latest deeplo-itest-moving:latest")

	executor := compose.NewExecutor(conn, t.TempDir(), "itest-pull", slog.Default())
	composeFile := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(composeFile, []byte(movingTagComposeYAML), 0644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	bundle := &compose.Bundle{Files: []compose.BundleFile{{LocalPath: composeFile, RemoteName: "compose.yaml"}}}
	options := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}, Pull: true}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := executor.Down(cleanCtx, options.ComposeFiles); err != nil {
			t.Logf("compose down (cleanup): %v", err)
		}
		_, _, _ = conn.Run(cleanCtx, "docker rmi deeplo-itest-moving:latest deeplo-itest-moving:next") //nolint:errcheck
	})

	deploy := func() *compose.ImageReport {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		result, err := executor.Deploy(ctx, bundle, options)
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		if result.Images == nil {
			t.Fatal("pull deploy returned no image report")
		}
		return result.Images
	}

	if first := deploy(); len(first.Changed) != 1 || first.Changed[0].From != "" {
		t.Errorf("first deploy should report one new container, got %+v", first.Changed)
	}
	if same := deploy(); len(same.Changed) != 0 {
		t.Errorf("redeploy with the same image should report no change, got %+v", same.Changed)
	}
	run(`printf 'FROM busybox:latest\nLABEL deeplo.itest=next\n' | docker build -q -t deeplo-itest-moving:next - >/dev/null && docker tag deeplo-itest-moving:next deeplo-itest-moving:latest`)
	moved := deploy()
	if len(moved.Changed) != 1 || moved.Changed[0].From == "" || moved.Changed[0].From == moved.Changed[0].To ||
		moved.Changed[0].Image != "deeplo-itest-moving:latest" {
		t.Errorf("moved tag should report the container's image change, got %+v", moved.Changed)
	}
}

// Container logs stream per service, and a follow ends when its context does.
func TestLogsIntegration(t *testing.T) {
	conn := dialLocalSSH(t)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if _, _, err := conn.Run(checkCtx, "docker compose version"); err != nil {
		t.Skipf("docker compose not available on this host: %v", err)
	}

	executor := compose.NewExecutor(conn, t.TempDir(), "itest-logs", slog.Default())
	composeFile := filepath.Join(t.TempDir(), "compose.yaml")
	const composeYAML = `services:
  talk:
    image: busybox:latest
    command: ["sh", "-c", "echo hello from talk; sleep 300"]
  other:
    image: busybox:latest
    command: ["sh", "-c", "echo hello from other; sleep 300"]
`
	if err := os.WriteFile(composeFile, []byte(composeYAML), 0644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	bundle := &compose.Bundle{Files: []compose.BundleFile{{LocalPath: composeFile, RemoteName: "compose.yaml"}}}
	files := []string{"compose.yaml"}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := executor.Down(cleanCtx, files); err != nil {
			t.Logf("compose down (cleanup): %v", err)
		}
	})
	deployCtx, deployCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer deployCancel()
	if _, err := executor.Deploy(deployCtx, bundle, compose.DeployOptions{ComposeFiles: files}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	var output strings.Builder
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(output.String(), "hello from talk") && time.Now().Before(deadline) {
		output.Reset()
		if err := executor.Logs(context.Background(), files, compose.LogsOptions{Services: []string{"talk"}, Tail: "all"}, &output); err != nil {
			t.Fatalf("Logs: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(output.String(), "talk-1  | hello from talk") || strings.Contains(output.String(), "other") {
		t.Fatalf("logs of talk = %q", output.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- executor.Logs(ctx, files, compose.LogsOptions{Follow: true}, writer)
		_ = writer.Close()
	}()
	firstLine := make([]byte, 256)
	if _, err := reader.Read(firstLine); err != nil {
		t.Fatalf("read followed logs: %v", err)
	}
	go func() { _, _ = io.Copy(io.Discard, reader) }()
	select {
	case err := <-done:
		t.Fatalf("follow ended before cancel: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("follow ended with %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("follow did not end after cancel")
	}
}

// A stopped container of an inactive profile, left by a manual run, does not fail deploys.
func TestDeployIntegration_RuntimeCheckIgnoresInactiveProfiles(t *testing.T) {
	withRuntimeSettle(t)
	conn := dialLocalSSH(t)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if _, _, err := conn.Run(checkCtx, "docker compose version"); err != nil {
		t.Skipf("docker compose not available on this host: %v", err)
	}

	projectDir := t.TempDir()
	executor := compose.NewExecutor(conn, projectDir, "itest-profile", slog.Default())
	composeFile := filepath.Join(t.TempDir(), "compose.yaml")
	const composeYAML = `services:
  svc:
    image: busybox:latest
    command: ["sleep", "300"]
  tool:
    image: busybox:latest
    command: ["sh", "-c", "exit 4"]
    profiles: ["tools"]
`
	if err := os.WriteFile(composeFile, []byte(composeYAML), 0644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	bundle := &compose.Bundle{Files: []compose.BundleFile{{LocalPath: composeFile, RemoteName: "compose.yaml"}}}
	options := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, _, _ = conn.Run(cleanCtx, "cd '"+projectDir+"' && docker compose --project-name itest-profile --profile tools down --remove-orphans") //nolint:errcheck
	})

	deploy := func() error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, err := executor.Deploy(ctx, bundle, options)
		return err
	}
	if err := deploy(); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	runCtx, runCancel := context.WithTimeout(context.Background(), time.Minute)
	defer runCancel()
	if _, stderr, err := conn.Run(runCtx, "cd '"+projectDir+"' && docker compose --project-name itest-profile --profile tools up -d tool && sleep 1"); err != nil {
		t.Fatalf("run tool: %v %s", err, stderr)
	}
	if err := deploy(); err != nil {
		t.Errorf("a stopped container of an inactive profile failed the deploy: %v", err)
	}
}

// healthComposeYAML has a service whose health check passes after a few seconds.
const healthComposeYAML = `services:
  slow:
    image: busybox:latest
    command: ["sh", "-c", "sleep 4 && touch /tmp/ready && sleep 300"]
    healthcheck:
      test: ["CMD", "test", "-f", "/tmp/ready"]
      interval: 1s
      retries: 30
`

// unhealthyComposeYAML has a service whose health check never passes.
const unhealthyComposeYAML = `services:
  broken:
    image: busybox:latest
    command: ["sleep", "300"]
    healthcheck:
      test: ["CMD", "false"]
      interval: 1s
      retries: 2
`

// deployYAML deploys a single compose file as project and removes it after the test.
func deployYAML(t *testing.T, project, content string, options compose.DeployOptions) (*compose.DeployResult, error) {
	t.Helper()
	compose.HealthPoll = 200 * time.Millisecond
	t.Cleanup(func() { compose.HealthPoll = time.Millisecond })
	conn := dialLocalSSH(t)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if _, _, err := conn.Run(checkCtx, "docker compose version"); err != nil {
		t.Skipf("docker compose not available on this host: %v", err)
	}

	executor := compose.NewExecutor(conn, t.TempDir(), project, slog.Default())
	composeFile := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(composeFile, []byte(content), 0644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	bundle := &compose.Bundle{Files: []compose.BundleFile{{LocalPath: composeFile, RemoteName: "compose.yaml"}}}
	options.ComposeFiles = []string{"compose.yaml"}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := executor.Down(cleanCtx, options.ComposeFiles); err != nil {
			t.Logf("compose down (cleanup): %v", err)
		}
	})

	deployCtx, deployCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer deployCancel()
	return executor.Deploy(deployCtx, bundle, options)
}

func TestDeployIntegration_WaitsForHealthCheck(t *testing.T) {
	var output strings.Builder
	result, err := deployYAML(t, "itest-health", healthComposeYAML, compose.DeployOptions{
		HealthTimeout: time.Minute,
		HealthOutput:  &output,
	})
	if err != nil {
		t.Fatalf("Deploy: %v\n%s", err, output.String())
	}
	if len(result.Services) != 1 || result.Services[0].Health != "healthy" {
		t.Errorf("expected the service to be healthy, got %+v", result.Services)
	}
	if !strings.Contains(output.String(), "Waiting for health checks: slow\n") ||
		!strings.Contains(output.String(), "slow is healthy after ") {
		t.Errorf("unexpected health output:\n%s", output.String())
	}
}

func TestDeployIntegration_FailsUnhealthyService(t *testing.T) {
	_, err := deployYAML(t, "itest-unhealthy", unhealthyComposeYAML, compose.DeployOptions{HealthTimeout: time.Minute})
	if err == nil || err.Error() != `runtime check: service "broken" is unhealthy` {
		t.Fatalf("expected the unhealthy service to fail the deploy, got: %v", err)
	}
}

func TestDeployIntegration_HealthCheckTimeout(t *testing.T) {
	_, err := deployYAML(t, "itest-health-timeout", healthComposeYAML, compose.DeployOptions{HealthTimeout: time.Second})
	if err == nil || err.Error() != `runtime check: service "slow" did not pass its health check within 1s` {
		t.Fatalf("expected the health check to time out, got: %v", err)
	}
}

// ownersComposeYAML writes files as root into a bind mount of the deploy directory.
const ownersComposeYAML = `services:
  svc:
    image: busybox:latest
    command: ["sh", "-c", "mkdir -p /data/sub && touch /data/sub/file && sleep 300"]
    volumes: ["./data:/data"]
`

// integrationExecutor returns an executor for a fresh deploy dir, whose containers and
// dirs are removed after the test, and a bundle of files.
func integrationExecutor(t *testing.T, project string, files map[string]string) (*compose.Executor, string, *compose.Bundle) {
	t.Helper()
	conn := dialLocalSSH(t)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if _, _, err := conn.Run(checkCtx, "docker compose version"); err != nil {
		t.Skipf("docker compose not available on this host: %v", err)
	}
	remoteDir := filepath.Join(t.TempDir(), project)
	executor := compose.NewExecutor(conn, remoteDir, project, slog.Default())
	local := t.TempDir()
	bundle := &compose.Bundle{}
	for name, content := range files {
		localPath := filepath.Join(local, strings.ReplaceAll(name, "/", "_"))
		if err := os.WriteFile(localPath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		bundle.Files = append(bundle.Files, compose.BundleFile{LocalPath: localPath, RemoteName: name})
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := executor.Down(ctx, []string{"compose.yaml"}); err != nil {
			t.Logf("compose down (cleanup): %v", err)
		}
		if err := executor.RemoveDirs(ctx); err != nil {
			t.Errorf("RemoveDirs: %v", err)
		}
	})
	return executor, remoteDir, bundle
}

func TestDeployIntegration_RemovesFilesOfOtherUsers(t *testing.T) {
	executor, remoteDir, bundle := integrationExecutor(t, "itest-owners", map[string]string{
		"compose.yaml": ownersComposeYAML,
		"data/.keep":   "",
	})
	options := compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	if _, err := executor.Deploy(ctx, bundle, options); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	written := filepath.Join(remoteDir, "data", "sub", "file")
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(written); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the container did not write %s", written)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := os.Remove(written); err == nil {
		t.Skip("the deploy user can remove the container's files, so Docker does not run containers as another user here")
	}

	if _, err := executor.Deploy(ctx, bundle, options); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if _, err := os.Stat(remoteDir + ".old"); !os.IsNotExist(err) {
		t.Errorf("the previous dir must be removed, stat: %v", err)
	}
}

func TestDeployIntegration_RejectsMissingBindMountSource(t *testing.T) {
	executor, remoteDir, bundle := integrationExecutor(t, "itest-missing", map[string]string{
		"compose.yaml": ownersComposeYAML,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err := executor.Deploy(ctx, bundle, compose.DeployOptions{ComposeFiles: []string{"compose.yaml"}})
	if err == nil || !strings.Contains(err.Error(), "./data (svc)") {
		t.Fatalf("err = %v, want the missing ./data source", err)
	}
	for _, dir := range []string{remoteDir, remoteDir + ".staging"} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s must not exist, stat: %v", dir, err)
		}
	}
}
