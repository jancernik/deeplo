package main_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	cryptossh "golang.org/x/crypto/ssh"
)

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func writeDeployKey(t *testing.T, path string) {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := cryptossh.MarshalPrivateKey(privateKey, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
}

func makeComposeRepo(t *testing.T, dir string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	bare := filepath.Join(dir, "repo.git")
	work := filepath.Join(dir, "work")
	git := func(cwd string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(dir, "init", "-q", "--bare", "--initial-branch=main", bare)
	git(dir, "init", "-q", "--initial-branch=main", work)
	if err := os.MkdirAll(filepath.Join(work, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "app", "compose.yml"), []byte("services:\n  web:\n    image: nginx\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(work, "add", ".")
	git(work, "commit", "-q", "-m", "init")
	git(work, "push", "-q", bare, "main")
	return bare
}

type daemonEnv struct {
	dir    string
	env    []string
	socket string
}

// Builds an isolated daemon environment. Every setting the native env file
// could provide is set, so a natively installed deeplo can't leak in.
func newDaemonEnv(t *testing.T) *daemonEnv {
	t.Helper()
	dir := t.TempDir()
	bare := makeComposeRepo(t, dir)
	writeDeployKey(t, filepath.Join(dir, "key"))

	// Nothing listens on hostPort, so every deploy fails fast at SSH.
	hostPort := freePort(t)
	configYAML := fmt.Sprintf(`hosts:
  - name: vm-1
    address: 127.0.0.1
    port: %d
    deploy_dir: /srv/apps
repos:
  - name: infra
    url: %s
    poll_interval: 1h
projects:
  - name: web
    repo: infra
    repo_subdir: app
    targets: [vm-1]
`, hostPort, bare)
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte(configYAML), 0600); err != nil {
		t.Fatal(err)
	}

	socket := filepath.Join(dir, "deeplo.sock")
	return &daemonEnv{
		dir:    dir,
		socket: socket,
		env: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + dir,
			"DEEPLO_DATA_DIR=" + filepath.Join(dir, "data"),
			"DEEPLO_CONFIG_FILE=" + filepath.Join(dir, "config.yml"),
			"DEEPLO_SSH_PRIVATE_KEY_FILE=" + filepath.Join(dir, "key"),
			"DEEPLO_UNIX_SOCKET=" + socket,
			fmt.Sprintf("DEEPLO_HTTP_PORT=%d", freePort(t)),
			"DEEPLO_CONFIG_REPO_URL=",
			"DEEPLO_CONFIG_WATCH=false",
			"DEEPLO_LOG_SERVER=false",
			"DEEPLO_DASHBOARD=false",
			"DEEPLO_DASHBOARD_TOKEN_FILE=",
			"DEEPLO_PUBLIC_URL=",
			"DEEPLO_ADMIN_GROUP=",
			"DEEPLO_GITHUB_TOKEN_FILE=",
			"DEEPLO_GITHUB_WEBHOOK_SECRET_FILE=",
			"DEEPLO_SSH_KNOWN_HOSTS=",
			"DEEPLO_SSH_HOST_KEY_POLICY=accept-new",
			"DEEPLO_SHUTDOWN_GRACE=2s",
			"DEEPLO_LOG_FORMAT=text",
			"DEEPLO_LOG_COLOR=false",
		},
	}
}

func (daemon *daemonEnv) cli(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	return runDeeplo2(daemon.env, args...)
}

// Starts the daemon, waits until the admin API answers, and stops it with SIGTERM
// when the test ends. Returns the daemon's log.
// The daemon writes its log from another goroutine while tests read it.
type logBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (logs *logBuffer) Write(p []byte) (int, error) {
	logs.mutex.Lock()
	defer logs.mutex.Unlock()
	return logs.buffer.Write(p)
}

func (logs *logBuffer) String() string {
	logs.mutex.Lock()
	defer logs.mutex.Unlock()
	return logs.buffer.String()
}

func (daemon *daemonEnv) start(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	cmd := exec.Command(deeploPath, "daemon")
	cmd.Env = daemon.env
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, _, code := daemon.cli(t, "deploys", "state"); code == 0 {
			break
		}
		select {
		case err := <-exited:
			t.Fatalf("daemon exited early: %v\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("daemon not healthy in time\n%s", logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-exited:
			if err != nil {
				t.Errorf("daemon exited with %v\n%s", err, logs.String())
			}
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			t.Errorf("daemon did not stop on SIGTERM\n%s", logs.String())
		}
		if _, err := os.Stat(daemon.socket); !os.IsNotExist(err) {
			t.Errorf("admin socket left behind after shutdown: %v", err)
		}
	})
	return logs
}

type eventStream struct {
	reader *bufio.Reader
}

// Opens the daemon's event stream over the admin socket.
func (daemon *daemonEnv) subscribe(t *testing.T) *eventStream {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", daemon.socket)
		},
	}}
	resp, err := client.Get("http://deeplo/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events: %s", resp.Status)
	}
	return &eventStream{reader: bufio.NewReader(resp.Body)}
}

// Returns the statuses of run id seen on the stream, up to and including last.
func (stream *eventStream) runStatuses(t *testing.T, id, last string) []string {
	t.Helper()
	var statuses []string
	for {
		line, err := stream.reader.ReadString('\n')
		if err != nil {
			t.Fatalf("event stream ended: %v, saw %v", err, statuses)
		}
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok {
			continue
		}
		var event struct{ Run runRecord }
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("event %q: %v", data, err)
		}
		if event.Run.ID != id {
			continue
		}
		statuses = append(statuses, event.Run.Status)
		if event.Run.Status == last {
			return statuses
		}
	}
}

// Waits for the first poll to clone the repo. Until then no commit is known
// and a manual deploy is refused.
func (daemon *daemonEnv) waitForHead(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		state, _, _ := daemon.cli(t, "deploys", "state")
		for _, line := range strings.Split(state, "\n") {
			if fields := strings.Fields(line); len(fields) > 4 && fields[0] == "web" && fields[4] != "-" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no head commit in time:\n%s", state)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type runRecord struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

func (daemon *daemonEnv) seedRun(t *testing.T, record runRecord) {
	t.Helper()
	dir := filepath.Join(daemon.dir, "data", "history", "runs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{
		"id": record.ID, "project": "web", "host": "vm-1", "commit_sha": "abc",
		"branch": "main", "status": record.Status, "queued_at": time.Now().UTC().Add(-time.Hour),
	})
	if err := os.WriteFile(filepath.Join(dir, record.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func (daemon *daemonEnv) readRun(t *testing.T, id string) runRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(daemon.dir, "data", "history", "runs", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var record runRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

// Drives the real binary through the admin socket: restart recovery, a manual
// deploy with its run ID and log, and a clean shutdown.
func TestDaemon_EndToEnd(t *testing.T) {
	daemon := newDaemonEnv(t)
	daemon.seedRun(t, runRecord{ID: "1700000000-aaaaaaaa", Status: "pending"})
	logs := daemon.start(t)

	if got := daemon.readRun(t, "1700000000-aaaaaaaa"); got.Status != "cancelled" {
		t.Errorf("leftover pending run = %+v, want cancelled at startup", got)
	}

	daemon.waitForHead(t)
	eventStream := daemon.subscribe(t)

	stdout, stderr, code := daemon.cli(t, "deploy", "web")
	if code != 0 {
		t.Fatalf("deploy: exit %d\n%s%s\ndaemon log:\n%s", code, stdout, stderr, logs.String())
	}
	fields := strings.Fields(strings.SplitN(stdout, "\n", 2)[0])
	if len(fields) != 3 || fields[0] != "Queued" || fields[1] != "web/vm-1" {
		t.Fatalf("deploy output = %q", stdout)
	}
	runID := fields[2]

	// Following returns once the run finishes, with its whole log.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	follow := exec.CommandContext(ctx, deeploPath, "deploys", "logs", "-f", runID)
	follow.Env = daemon.env
	output, err := follow.CombinedOutput()
	runLog := string(output)
	if err != nil {
		t.Fatalf("deploys logs -f: %v\n%s\ndaemon log:\n%s", err, runLog, logs.String())
	}
	for _, want := range []string{"Run:      " + runID, "Queued:   ", "Started:  ", "Extracting bundle from app", "SSH connection failed for vm-1", "Deploy FAILED"} {
		if !strings.Contains(runLog, want) {
			t.Errorf("run log missing %q:\n%s", want, runLog)
		}
	}
	if got := daemon.readRun(t, runID); got.Status != "failed" {
		t.Errorf("run record = %+v, want failed", got)
	}
	if got := eventStream.runStatuses(t, runID, "failed"); strings.Join(got, ",") != "pending,running,failed" {
		t.Errorf("run events = %v", got)
	}
	if _, _, code := daemon.cli(t, "deploys", "logs", "-f", "--exit-status", runID); code != 1 {
		t.Errorf("--exit-status on a failed run: exit %d, want 1", code)
	}
	if status, _, _ := daemon.cli(t, "deploys", "state"); !strings.Contains(strings.Join(strings.Fields(status), " "), "web vm-1 failed ") {
		t.Errorf("deploys state:\n%s", status)
	}

	history, _, code := daemon.cli(t, "deploys", "history")
	if code != 0 || !strings.Contains(history, runID) || !strings.Contains(history, "cancelled") {
		t.Errorf("history:\n%s", history)
	}
	if _, stderr, code := daemon.cli(t, "deploy", "nope"); code == 0 || !strings.Contains(stderr, `project "nope" not found`) {
		t.Errorf("unknown project: exit %d, stderr %q", code, stderr)
	}
}

// An invalid config at startup pauses deploys; the daemon still serves the CLI.
func TestDaemon_InvalidConfigPausesDeploys(t *testing.T) {
	daemon := newDaemonEnv(t)
	configPath := filepath.Join(daemon.dir, "config.yml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	unsafe := strings.Replace(string(data), "    repo_subdir: app\n", "    repo_subdir: app\n    deploy_subdir: ..\n", 1)
	if err := os.WriteFile(configPath, []byte(unsafe), 0600); err != nil {
		t.Fatal(err)
	}
	daemon.start(t)

	_, stderr, code := daemon.cli(t, "deploy", "web")
	if code == 0 || !strings.Contains(stderr, "deploys are paused") {
		t.Fatalf("deploy with invalid config: exit %d, stderr %q", code, stderr)
	}
	if _, stderr, _ := daemon.cli(t, "deploys", "state"); !strings.Contains(stderr, "Deploys are paused until the config is fixed:\n  projects[0].deploy_subdir:") {
		t.Errorf("deploys state stderr = %q", stderr)
	}
	if history, _, _ := daemon.cli(t, "deploys", "history"); !strings.Contains(history, "No runs recorded yet") {
		t.Errorf("nothing should have run:\n%s", history)
	}
}

// Replaces env settings by key.
func (daemon *daemonEnv) set(values ...string) {
	for _, value := range values {
		key, _, _ := strings.Cut(value, "=")
		for i, existing := range daemon.env {
			if strings.HasPrefix(existing, key+"=") {
				daemon.env = append(daemon.env[:i], daemon.env[i+1:]...)
				break
			}
		}
		daemon.env = append(daemon.env, value)
	}
}

func TestDaemon_Dashboard(t *testing.T) {
	daemon := newDaemonEnv(t)
	token := strings.Repeat("a1", 16)
	tokenFile := filepath.Join(daemon.dir, "dashboard_token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	daemon.set("DEEPLO_DASHBOARD=true", fmt.Sprintf("DEEPLO_DASHBOARD_PORT=%d", port), "DEEPLO_DASHBOARD_TOKEN_FILE="+tokenFile)
	logs := daemon.start(t)
	daemon.waitForHead(t)

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	login, err := client.PostForm(base+"/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatalf("login: %v\n%s", err, logs.String())
	}
	_ = login.Body.Close()
	if login.StatusCode != http.StatusSeeOther || len(login.Cookies()) != 1 {
		t.Fatalf("login: %d %v", login.StatusCode, login.Header)
	}
	session := login.Cookies()[0]
	send := func(method, path string, form url.Values) *http.Response {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		request, _ := http.NewRequest(method, base+path, body)
		request.AddCookie(session)
		if form != nil {
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	home := send(http.MethodGet, "/", nil)
	if body, _ := io.ReadAll(home.Body); home.StatusCode != http.StatusOK || !strings.Contains(string(body), `<td data-label="Project">web</td>`) {
		t.Errorf("overview: %d\n%s", home.StatusCode, body)
	}
	events := bufio.NewReader(send(http.MethodGet, "/events", nil).Body)

	// Deploying redirects to the run, whose log streams until it fails at SSH.
	deploy := send(http.MethodPost, "/deploy", url.Values{"project": {"web"}, "host": {"vm-1"}})
	runPath := deploy.Header.Get("Location")
	if deploy.StatusCode != http.StatusSeeOther || !strings.HasPrefix(runPath, "/runs/") {
		t.Fatalf("deploy: %d to %q\n%s", deploy.StatusCode, runPath, logs.String())
	}
	logStream := bufio.NewReader(send(http.MethodGet, runPath+"/log/stream", nil).Body)
	var streamed strings.Builder
	for !strings.Contains(streamed.String(), "event: done\ndata: failed\n") {
		line, err := logStream.ReadString('\n')
		if err != nil {
			t.Fatalf("log stream ended: %v\n%s", err, streamed.String())
		}
		streamed.WriteString(line)
	}
	if !strings.Contains(streamed.String(), "SSH connection failed for vm-1") {
		t.Errorf("log stream:\n%s", streamed.String())
	}

	// A config reload reaches open pages, and so does the new commit the
	// restarted watcher finds on its first poll.
	work := filepath.Join(daemon.dir, "work")
	for _, args := range [][]string{
		{"commit", "-q", "--allow-empty", "-m", "next"},
		{"push", "-q", filepath.Join(daemon.dir, "repo.git"), "main"},
	} {
		git := exec.Command("git", args...)
		git.Dir = work
		git.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	configPath := filepath.Join(daemon.dir, "config.yml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(strings.Replace(string(data), "poll_interval: 1h", "poll_interval: 2h", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := daemon.cli(t, "config", "reload"); code != 0 {
		t.Fatalf("config reload: %s", stderr)
	}
	seen := map[string]bool{}
	for !seen["event: config\n"] || !seen["event: repo\n"] {
		line, err := events.ReadString('\n')
		if err != nil {
			t.Fatalf("event stream ended: %v, saw %v\n%s", err, seen, logs.String())
		}
		seen[line] = true
	}
	if !strings.Contains(logs.String(), "dashboard is served over plain HTTP") {
		t.Errorf("missing the plain HTTP warning:\n%s", logs.String())
	}
}

func TestDaemon_DashboardBehindHTTPS(t *testing.T) {
	daemon := newDaemonEnv(t)
	tokenFile := filepath.Join(daemon.dir, "dashboard_token")
	if err := os.WriteFile(tokenFile, []byte(strings.Repeat("a1", 16)), 0600); err != nil {
		t.Fatal(err)
	}
	daemon.set("DEEPLO_DASHBOARD=true", fmt.Sprintf("DEEPLO_DASHBOARD_PORT=%d", freePort(t)), "DEEPLO_DASHBOARD_TOKEN_FILE="+tokenFile, "DEEPLO_PUBLIC_URL=https://deeplo.example.com")
	logs := daemon.start(t)
	// The webhook listener starts after the dashboard.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "msg=listening") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if output := logs.String(); !strings.Contains(output, "msg=listening") || strings.Contains(output, "plain HTTP") {
		t.Errorf("expected no plain HTTP warning:\n%s", output)
	}
}

// A weak token stops the daemon before it polls or serves anything.
func TestDaemon_DashboardRejectsShortToken(t *testing.T) {
	daemon := newDaemonEnv(t)
	tokenFile := filepath.Join(daemon.dir, "dashboard_token")
	if err := os.WriteFile(tokenFile, []byte("short\n"), 0600); err != nil {
		t.Fatal(err)
	}
	daemon.set("DEEPLO_DASHBOARD=true", fmt.Sprintf("DEEPLO_DASHBOARD_PORT=%d", freePort(t)), "DEEPLO_DASHBOARD_TOKEN_FILE="+tokenFile)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, deeploPath, "daemon")
	cmd.Env = daemon.env
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "is shorter than 32 characters. Generate one with:\n  openssl rand -hex 32 > "+tokenFile) {
		t.Errorf("err=%v output:\n%s", err, output)
	}
	if strings.Contains(string(output), "started polling") {
		t.Errorf("polled before checking the token:\n%s", output)
	}
}
