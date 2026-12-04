package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jancernik/deeplo/internal/api"
)

func TestDeployQueued(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", serveJSON(api.DeployResponse{
		Targets: []string{"web-servers/vm-1", "web-servers/vm-2"},
	}))
	sock := startFakeDaemon(t, mux)

	withAdminSocket(t, sock)
	out, _, err := runCmd(t, DeployCmd(), []string{"deploy", "web-servers"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{"web-servers/vm-1", "web-servers/vm-2"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestDeployWithHostFlag(t *testing.T) {
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(api.DeployResponse{Targets: []string{"web-servers/vm-1"}}) //nolint:errcheck
	})
	sock := startFakeDaemon(t, mux)

	withAdminSocket(t, sock)
	out, _, err := runCmd(t, DeployCmd(), []string{"deploy", "web-servers", "--host", "vm-1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(gotQuery, "host=vm-1") {
		t.Errorf("expected host=vm-1 in query params, got: %s", gotQuery)
	}
	if !strings.Contains(out, "web-servers/vm-1") {
		t.Errorf("output missing target, got: %s", out)
	}
}

func TestDeployPullFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		pull string
	}{
		{[]string{"deploy", "web"}, ""},
		{[]string{"deploy", "web", "--pull"}, "true"},
	} {
		var gotPull string
		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/v1/deploy", func(w http.ResponseWriter, r *http.Request) {
			gotPull = r.URL.Query().Get("pull")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(api.DeployResponse{Targets: []string{"web/vm-1"}}) //nolint:errcheck
		})
		withAdminSocket(t, startFakeDaemon(t, mux))
		if _, _, err := runCmd(t, DeployCmd(), tc.args); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if gotPull != tc.pull {
			t.Errorf("%v: pull = %q, want %q", tc.args, gotPull, tc.pull)
		}
	}
}

func TestDeployProjectNotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(struct{ Error string }{Error: `project "nope" not found`}) //nolint:errcheck
	})
	sock := startFakeDaemon(t, mux)

	withAdminSocket(t, sock)
	_, _, err := runCmd(t, DeployCmd(), []string{"deploy", "nope"})
	if err == nil {
		t.Fatal("expected error for unknown project, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected 'not found' in error, got: %v", err)
	}
}

func TestDeployRequiresProject(t *testing.T) {
	withAdminSocket(t, "/nonexistent.sock")
	_, _, err := runCmd(t, DeployCmd(), []string{"deploy"})
	if err == nil {
		t.Fatal("expected error when project arg is missing")
	}
}

func TestDeployDaemonUnreachable(t *testing.T) {
	withAdminSocket(t, "/nonexistent.sock")
	_, _, err := runCmd(t, DeployCmd(), []string{"deploy", "web-servers"})
	if err == nil {
		t.Fatal("expected error when daemon not reachable, got nil")
	}
}

func TestDeployPrintsRunIDs(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", serveJSON(api.DeployResponse{
		Targets: []string{"web/vm-1", "web/vm-2"},
		Runs: []api.DeployRun{
			{ID: "1700000000-aaaaaaaa", Project: "web", Host: "vm-1"},
			{ID: "1700000000-bbbbbbbb", Project: "web", Host: "vm-2", Joined: true},
		},
	}))
	withAdminSocket(t, startFakeDaemon(t, mux))

	out, _, err := runCmd(t, DeployCmd(), []string{"deploy", "web"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("output:\n%s", out)
	}
	if fields := strings.Fields(lines[0]); len(fields) != 3 || fields[0] != "Queued" || fields[1] != "web/vm-1" || fields[2] != "1700000000-aaaaaaaa" {
		t.Errorf("first line = %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "Already queued") || !strings.Contains(lines[1], "web/vm-2") || !strings.Contains(lines[1], "1700000000-bbbbbbbb") {
		t.Errorf("second line = %q", lines[1])
	}
	if lines[2] != "Run 'deeplo deploys logs -f <run-id>' to follow its output." {
		t.Errorf("hint = %q", lines[2])
	}
}

func TestDeploySingleRunHintUsesID(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", serveJSON(api.DeployResponse{
		Targets: []string{"web/vm-1"},
		Runs:    []api.DeployRun{{ID: "1700000000-aaaaaaaa", Project: "web", Host: "vm-1"}},
	}))
	withAdminSocket(t, startFakeDaemon(t, mux))

	out, _, err := runCmd(t, DeployCmd(), []string{"deploy", "web"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Run 'deeplo deploys logs -f 1700000000-aaaaaaaa' to follow its output.") {
		t.Errorf("output:\n%s", out)
	}
}

// A daemon that predates run IDs only returns targets.
func TestDeployWithoutRunIDsFallsBack(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", serveJSON(api.DeployResponse{Targets: []string{"web/vm-1"}}))
	withAdminSocket(t, startFakeDaemon(t, mux))

	out, _, err := runCmd(t, DeployCmd(), []string{"deploy", "web"})
	if err != nil {
		t.Fatal(err)
	}
	if out != "Queued: web/vm-1\n" {
		t.Errorf("output = %q", out)
	}
}
