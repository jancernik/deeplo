package service

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/state"
)

func makeRedeployConfig() *config.Config {
	deployConfig := &config.Config{
		Repos: []config.RepoConfig{
			{Name: "myrepo", URL: "git@github.com:org/myrepo.git", Branch: "main"},
		},
		Hosts: []config.Host{
			{Name: "vm-1", Address: "host1", DeployDir: "/srv"},
			{Name: "vm-2", Address: "host2", DeployDir: "/srv"},
		},
		Projects: []config.Project{
			{Name: "api", Repo: "myrepo", RepoSubdir: "api", Targets: []string{"vm-1", "vm-2"}},
			{Name: "web", Repo: "myrepo", RepoSubdir: "web", Targets: []string{"vm-1"}},
		},
	}
	deployConfig.ApplyDefaults()
	return deployConfig
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type deployFixture struct {
	config     *config.Config
	store      *state.FileStore
	mirrorHead string
	events     []planner.RepoEvent
	contexts   []context.Context
}

func newDeployService(t *testing.T, fixture *deployFixture) *Service {
	t.Helper()
	if fixture.store == nil {
		fixture.store = state.NewFileStore(t.TempDir())
	}
	cfg := fixture.config
	if cfg == nil {
		cfg = makeRedeployConfig()
	}
	return New(Config{
		GetConfig: func() *config.Config { return cfg },
		Store:     fixture.store,
		MirrorHead: func(_, _ string) (string, bool) {
			return fixture.mirrorHead, fixture.mirrorHead != ""
		},
		Dispatch: func(ctx context.Context, event planner.RepoEvent) []engine.QueuedRun {
			fixture.events = append(fixture.events, event)
			fixture.contexts = append(fixture.contexts, ctx)
			var runs []engine.QueuedRun
			for _, target := range event.ForcedTargets {
				runs = append(runs, engine.QueuedRun{ID: "1-" + target.Host.Name, Project: target.Project.Name, Host: target.Host.Name})
			}
			return runs
		},
		DeployCtx: context.Background(),
		Logger:    quietLogger(),
	})
}

func TestDeploy_AllHosts(t *testing.T) {
	fixture := &deployFixture{mirrorHead: "abc123def456"}
	runs, err := newDeployService(t, fixture).Deploy(context.Background(), "api", "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runs) != 2 || runs[0].Host != "vm-1" || runs[1].Host != "vm-2" || runs[0].ID != "1-vm-1" {
		t.Fatalf("runs = %+v", runs)
	}
	if len(fixture.events) != 1 {
		t.Fatalf("dispatched %d events, want 1", len(fixture.events))
	}
	event := fixture.events[0]
	if event.Source != planner.TriggerRedeploy || !event.Redeploy {
		t.Errorf("source=%q redeploy=%v, want redeploy", event.Source, event.Redeploy)
	}
	if event.CommitSha != "abc123def456" || event.RepoName != "myrepo" || event.Branch != "main" {
		t.Errorf("event = %+v", event)
	}
	if len(event.ForcedTargets) != 2 {
		t.Errorf("forced targets = %d, want 2", len(event.ForcedTargets))
	}
}

func TestDeploy_PassesPull(t *testing.T) {
	for _, pull := range []bool{false, true} {
		fixture := &deployFixture{mirrorHead: "abc123def456"}
		if _, err := newDeployService(t, fixture).Deploy(context.Background(), "web", "", pull); err != nil {
			t.Fatal(err)
		}
		if event := fixture.events[0]; event.Pull != pull || !event.Redeploy {
			t.Errorf("pull=%v: event = %+v", pull, event)
		}
	}
}

func TestDeploy_SingleHost(t *testing.T) {
	fixture := &deployFixture{mirrorHead: "abc123def456"}
	runs, err := newDeployService(t, fixture).Deploy(context.Background(), "api", "vm-1", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runs) != 1 || runs[0].Project != "api" || runs[0].Host != "vm-1" {
		t.Errorf("runs = %+v, want one api/vm-1 run", runs)
	}
	if got := fixture.events[0].ForcedTargets; len(got) != 1 || got[0].Host.Name != "vm-1" {
		t.Errorf("forced targets = %+v", got)
	}
}

func TestDeploy_Errors(t *testing.T) {
	cases := []struct {
		name, project, host, mirrorHead, want string
	}{
		{"unknown project", "nonexistent", "", "abc", `project "nonexistent" not found`},
		{"host not a target", "web", "vm-2", "abc", `host "vm-2" is not a target of project "web"`},
		{"no known commit", "api", "", "", `no known commit for repo "myrepo"; push a commit first`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &deployFixture{mirrorHead: tc.mirrorHead}
			_, err := newDeployService(t, fixture).Deploy(context.Background(), tc.project, tc.host, false)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if len(fixture.events) != 0 {
				t.Errorf("nothing should be dispatched on error, got %d events", len(fixture.events))
			}
		})
	}
}

func TestDeploy_FallsBackToStoredSha(t *testing.T) {
	store := state.NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRepoState(&state.RepoState{Repo: "myrepo", Branch: "main", LastDeployedSha: "storedsha123"}); err != nil {
		t.Fatal(err)
	}
	fixture := &deployFixture{store: store}
	if _, err := newDeployService(t, fixture).Deploy(context.Background(), "api", "", false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := fixture.events[0].CommitSha; got != "storedsha123" {
		t.Errorf("sha = %q, want storedsha123 from the store", got)
	}
}

// A manual deploy outlives the request that queued it, so it must be
// dispatched on DeployCtx. Otherwise returning 202 would cancel the deploy
// before the runner starts it.
func TestDeploy_DispatchesOnDeployCtx(t *testing.T) {
	fixture := &deployFixture{mirrorHead: "abc123def456"}
	requestCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := newDeployService(t, fixture).Deploy(requestCtx, "api", "", false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fixture.contexts) != 1 || fixture.contexts[0].Err() != nil {
		t.Fatalf("deploy dispatched on a cancelled context")
	}
}

// Deploys pause while the active config has blocking issues, matching the
// startup warning, so an unsafe deploy_subdir can never be acted on.
func TestDeploy_RefusedWhileConfigInvalid(t *testing.T) {
	invalid := makeRedeployConfig()
	invalid.Projects[0].DeploySubdir = ".."
	fixture := &deployFixture{config: invalid, mirrorHead: "abc"}

	_, err := newDeployService(t, fixture).Deploy(context.Background(), "web", "", false)
	if err == nil || !strings.Contains(err.Error(), "deploys are paused") || !strings.Contains(err.Error(), "projects[0].deploy_subdir") {
		t.Fatalf("err = %v", err)
	}
	if len(fixture.events) != 0 {
		t.Error("nothing should be dispatched")
	}
}

func TestDeploy_NothingQueuedIsAnError(t *testing.T) {
	fixture := &deployFixture{mirrorHead: "abc"}
	service := newDeployService(t, fixture)
	service.options.Dispatch = func(context.Context, planner.RepoEvent) []engine.QueuedRun { return nil }

	if _, err := service.Deploy(context.Background(), "api", "", false); err == nil {
		t.Fatal("expected an error when the dispatcher queued nothing")
	}
}
