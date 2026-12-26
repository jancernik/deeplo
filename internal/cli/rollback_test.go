package cli

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/api"
)

func TestRollback(t *testing.T) {
	var query string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/rollback", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Encode()
		serveJSON(api.DeployResponse{Runs: []api.DeployRun{{ID: "1-a", Project: "web", Host: "vm-1"}}})(w, r)
	})
	withAdminSocket(t, startFakeDaemon(t, mux))
	out, _, err := runCmd(t, RollbackCmd(), []string{"rollback", "web", "--host", "vm-1", "--to", "1-b"})
	if err != nil {
		t.Fatal(err)
	}
	if query != "host=vm-1&project=web&release=1-b" {
		t.Errorf("query = %q", query)
	}
	if !strings.Contains(out, "web/vm-1") || !strings.Contains(out, "Run 'deeplo deploy web --host vm-1' to resume them.") {
		t.Errorf("output:\n%s", out)
	}
}

func TestRollback_RefusesEmptyFlagValues(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(_ http.ResponseWriter, r *http.Request) { t.Errorf("sent %s", r.URL) })
	withAdminSocket(t, startFakeDaemon(t, mux))
	for _, flag := range []string{"--to", "--host"} {
		if _, _, err := runCmd(t, RollbackCmd(), []string{"rollback", "web", flag, ""}); err == nil || err.Error() != flag+" needs a value" {
			t.Errorf("%s: err = %v", flag, err)
		}
	}
	if _, _, err := runCmd(t, RollbackCmd(), []string{"rollback", "web", "--list", "--to", "1-a"}); err == nil {
		t.Error("--list and --to should exclude each other")
	}
}

func TestRollback_ExplainsADaemonWithoutSupport(t *testing.T) {
	withAdminSocket(t, startFakeDaemon(t, http.NewServeMux()))
	if _, _, err := runCmd(t, RollbackCmd(), []string{"rollback", "web"}); err == nil || !strings.Contains(err.Error(), "restart it after an update") {
		t.Errorf("err = %v", err)
	}
}

func TestRollbackList(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/releases", serveJSON(api.ReleasesResponse{Releases: []api.Release{
		{Host: "vm-1", ID: "1-b", CommitSha: "bbbbbbbbbb", CreatedAt: time.Now().Add(-time.Minute), Current: true},
		{Host: "vm-1", ID: "1-a", CommitSha: "aaaaaaaaaa", CreatedAt: time.Now().Add(-2 * time.Hour)},
	}}))
	withAdminSocket(t, startFakeDaemon(t, mux))
	out, _, err := runCmd(t, RollbackCmd(), []string{"rollback", "web", "--list"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"HOST RELEASE COMMIT CURRENT WHEN", "vm-1 1-b bbbbbbb yes 1m ago", "vm-1 1-a aaaaaaa - 2h ago"}
	for i, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if got := strings.Join(strings.Fields(line), " "); i >= len(want) || got != want[i] {
			t.Errorf("line %d = %q", i, got)
		}
	}
}

func TestDeploysStateShowsPausedDeploys(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", serveJSON(api.StatusResponse{Targets: []api.TargetStatus{
		{Project: "web", Host: "vm-1", State: "rolled-back", Held: true}, {Project: "api", Host: "vm-1", State: "in-sync"},
	}}))
	withAdminSocket(t, startFakeDaemon(t, mux))
	_, errOut, err := runCmd(t, DeploysCmd(), []string{"deploys", "state"})
	if err != nil {
		t.Fatal(err)
	}
	if errOut != "Automatic deploys of web to vm-1 are paused since a rollback. Run 'deeplo deploy web --host vm-1' to resume them.\n" {
		t.Errorf("stderr = %q", errOut)
	}
}
