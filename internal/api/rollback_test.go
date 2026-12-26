package api

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/state"
)

func (ops *fakeOps) Rollback(ctx context.Context, project, host, release string) ([]engine.QueuedRun, error) {
	if ops.rollback != nil {
		return ops.rollback(project, host, release)
	}
	return ops.Service.Rollback(ctx, project, host, release)
}

func TestHandleRollback_PassesTheSelection(t *testing.T) {
	var got []string
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.rollback = func(project, host, release string) ([]engine.QueuedRun, error) {
			got = []string{project, host, release}
			return []engine.QueuedRun{{ID: "1-b", Project: project, Host: host}}, nil
		}
	})
	response := decode[DeployResponse](t, do(t, server, http.MethodPost, "/api/v1/rollback?project=web&host=vm-1&release=1-a"))
	if !slices.Equal(got, []string{"web", "vm-1", "1-a"}) || len(response.Runs) != 1 || response.Runs[0].ID != "1-b" {
		t.Errorf("selection = %v, response %+v", got, response)
	}
	got = nil
	if recorder := do(t, server, http.MethodPost, "/api/v1/rollback?project=web&release="); recorder.Code != http.StatusBadRequest || got != nil {
		t.Errorf("an empty release: status %d, rolled back %v", recorder.Code, got)
	}
}

func TestHandleReleasesAndRollback(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		*ops.deployConfig = config.Config{
			Hosts:    []config.Host{{Name: "vm-1", Address: "h", DeployDir: "/srv"}},
			Repos:    []config.RepoConfig{{Name: "r", URL: "git@github.com:o/r.git"}},
			Projects: []config.Project{{Name: "web", Repo: "r", RepoSubdir: "web", Targets: []string{"vm-1"}}},
		}
		ops.deployConfig.ApplyDefaults()
	})
	if err := storeOf(server).UpdateReleases("web", "vm-1", func(target *state.TargetReleases) {
		target.Add(state.Release{ID: "1-a", CommitSha: "abc"}, 3)
		target.Hold = &state.Hold{RunID: "1-a"}
	}); err != nil {
		t.Fatal(err)
	}
	response := decode[ReleasesResponse](t, do(t, server, http.MethodGet, "/api/v1/releases?project=web"))
	if len(response.Releases) != 1 || !response.Releases[0].Current || response.Releases[0].ID != "1-a" || response.Releases[0].Host != "vm-1" {
		t.Errorf("releases = %+v", response)
	}
	if status := decode[StatusResponse](t, do(t, server, http.MethodGet, "/api/v1/status")); len(status.Targets) != 1 || !status.Targets[0].Held {
		t.Errorf("status = %+v", status)
	}
	for _, request := range []struct{ method, target, want string }{
		{http.MethodGet, "/api/v1/releases", "project is required"},
		{http.MethodGet, "/api/v1/releases?project=nope", `project "nope" not found`},
		{http.MethodPost, "/api/v1/rollback", "project is required"},
		{http.MethodPost, "/api/v1/rollback?project=web", "web on vm-1 has no earlier release to roll back to"},
	} {
		recorder := do(t, server, request.method, request.target)
		if body := decode[errorBody](t, recorder); recorder.Code != http.StatusBadRequest || body.Error != request.want {
			t.Errorf("%s %s = %d %q", request.method, request.target, recorder.Code, body.Error)
		}
	}
}
