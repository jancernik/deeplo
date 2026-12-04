package cli

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/api"
	"github.com/jancernik/deeplo/internal/state"
)

// runDeploys runs `deploys <args>` against the daemon at sock.
func runDeploys(t *testing.T, sock string, args ...string) (string, error) {
	t.Helper()
	withAdminSocket(t, sock)
	out, _, err := runCmd(t, DeploysCmd(), append([]string{"deploys"}, args...))
	return out, err
}

// TestDeploysStateRequiresDaemon verifies `deploys state` contacts the daemon
// and returns an error when it is unreachable.
func TestDeploysStateRequiresDaemon(t *testing.T) {
	if _, err := runDeploys(t, filepath.Join(t.TempDir(), "no.sock"), "state"); err == nil {
		t.Fatal("deploys state: expected error when daemon unreachable")
	}
}

func TestDeploysStateNoProjects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", serveJSON(map[string]any{"paused": false, "targets": []any{}}))
	out, err := runDeploys(t, startFakeDaemon(t, mux), "state")
	if err != nil || out != "No projects configured.\n" {
		t.Errorf("out=%q err=%v", out, err)
	}
}

func TestDeploysStateTable(t *testing.T) {
	when := time.Now().Add(-2 * time.Hour).UTC()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", serveJSON(api.StatusResponse{
		Paused: true,
		Issues: []api.StatusIssue{{Field: "projects[1].deploy_subdir", Message: "must stay inside deploy_dir"}},
		Targets: []api.TargetStatus{
			{Project: "web", Host: "vm-1", State: "out-of-date", Head: "def5678000",
				Latest: &state.Deployment{CommitSha: "abc1234000", TriggerSource: "poll", StartedAt: when}},
			{Project: "api", Host: "vm-1", State: "not-deployed"},
		},
	}))
	withAdminSocket(t, startFakeDaemon(t, mux))
	out, errOut, err := runCmd(t, DeploysCmd(), []string{"deploys", "state"})
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := [][]string{
		{"PROJECT", "HOST", "STATE", "COMMIT", "HEAD", "TRIGGER", "WHEN"},
		{"web", "vm-1", "out-of-date", "abc1234", "def5678", "poll", "2h", "ago"},
		{"api", "vm-1", "not-deployed", "-", "-", "-", "-"},
	}
	if len(lines) != len(want) {
		t.Fatalf("output:\n%s", out)
	}
	for i, fields := range want {
		if got := strings.Fields(lines[i]); strings.Join(got, " ") != strings.Join(fields, " ") {
			t.Errorf("line %d = %q, want %q", i, got, fields)
		}
	}
	if errOut != "Deploys are paused until the config is fixed:\n  projects[1].deploy_subdir: must stay inside deploy_dir\n" {
		t.Errorf("stderr = %q", errOut)
	}
}

// TestDeploysContainersEmptyState verifies that `deploys containers` queries the
// daemon's refresh endpoint and prints a clear message when no hosts exist.
func TestDeploysContainersEmptyState(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/refresh", serveJSON(map[string]any{"hosts": []any{}}))
	sock := startFakeDaemon(t, mux)

	out, err := runDeploys(t, sock, "containers")
	if err != nil {
		t.Fatalf("deploys containers (empty): unexpected error: %v", err)
	}
	if !strings.Contains(out, "No hosts configured") {
		t.Errorf("deploys containers (empty): expected empty-state message, got:\n%s", out)
	}
}

func TestDeploysContainersTable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/refresh", serveJSON(api.RefreshResponse{Hosts: []api.RefreshHost{
		{Host: "vm-1", Projects: []api.RefreshProject{
			{Project: "web", Services: []api.RefreshService{
				{Service: "app", State: "running", Status: "Up", Image: "nginx:1.27"},
				{Service: "migrate", State: "exited", Status: "Exited"},
			}},
			{Project: "api"},
		}},
	}}))
	sock := startFakeDaemon(t, mux)

	out, err := runDeploys(t, sock, "containers")
	if err != nil {
		t.Fatalf("deploys containers: %v", err)
	}
	want := [][]string{
		{"PROJECT", "HOST", "SERVICE", "STATE", "STATUS", "IMAGE"},
		{"web", "vm-1", "app", "running", "Up", "nginx:1.27"},
		{"web", "vm-1", "migrate", "exited", "Exited", "-"},
		{"api", "vm-1", "(none)", "-", "not", "deployed", "-"},
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(want) {
		t.Fatalf("output:\n%s", out)
	}
	for i, fields := range want {
		if got := strings.Fields(lines[i]); strings.Join(got, " ") != strings.Join(fields, " ") {
			t.Errorf("line %d = %q, want %q", i, got, fields)
		}
	}
}

// The REPORT column appears once any deploy was reported, and a failed report shows as error.
func TestDeploysStateReportColumn(t *testing.T) {
	when := time.Now().Add(-time.Minute).UTC()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", serveJSON(api.StatusResponse{Targets: []api.TargetStatus{
		{Project: "web", Host: "vm-1", State: "in-sync", Head: "abc1234000",
			Latest: &state.Deployment{CommitSha: "abc1234000", TriggerSource: "webhook", StartedAt: when, ReportStatus: "success"}},
		{Project: "api", Host: "vm-1", State: "failed", Head: "abc1234000",
			Latest: &state.Deployment{CommitSha: "abc1234000", TriggerSource: "webhook", StartedAt: when, ReportError: "401"}},
	}}))
	out, err := runDeploys(t, startFakeDaemon(t, mux), "state")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := []string{
		"PROJECT HOST STATE COMMIT HEAD TRIGGER REPORT WHEN",
		"web vm-1 in-sync abc1234 abc1234 webhook success 1m ago",
		"api vm-1 failed abc1234 abc1234 webhook error 1m ago",
	}
	if len(lines) != len(want) {
		t.Fatalf("output:\n%s", out)
	}
	for i, line := range lines {
		if strings.Join(strings.Fields(line), " ") != want[i] {
			t.Errorf("line %d = %q, want %q", i, line, want[i])
		}
	}
}
