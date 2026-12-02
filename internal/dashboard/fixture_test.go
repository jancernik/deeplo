package dashboard

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/service"
	"github.com/jancernik/deeplo/internal/state"
)

const (
	headSha = "abc1234def5678abc1234def5678abc1234def56"
	runID   = "1700000000-aaaaaaaa"
)

// A server over a real service and store, with deploys recorded instead of run.
type fixture struct {
	server     *Server
	store      *state.FileStore
	bus        *events.Bus
	runsDir    string
	config     *config.Config
	dispatched []planner.RepoEvent
	cookie     *http.Cookie
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dataDir := t.TempDir()
	fixture := &fixture{store: state.NewFileStore(dataDir), bus: events.NewBus(), runsDir: filepath.Join(dataDir, "runs")}
	if err := fixture.store.Init(); err != nil {
		t.Fatal(err)
	}
	fixture.store.SetRunObserver(fixture.bus.PublishRun)
	fixture.config = &config.Config{
		Hosts:    []config.Host{{Name: "vm-1", Address: "10.0.0.1", DeployDir: "/srv"}, {Name: "vm-2", Address: "10.0.0.2", DeployDir: "/srv"}},
		Repos:    []config.RepoConfig{{Name: "infra", URL: "git@github.com:org/infra.git", Branch: "main"}},
		Projects: []config.Project{{Name: "web", Repo: "infra", RepoSubdir: "web", Targets: []string{"vm-1"}}},
	}
	fixture.config.ApplyDefaults()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	operations := service.New(service.Config{
		GetConfig:  func() *config.Config { return fixture.config },
		Store:      fixture.store,
		RunsDir:    fixture.runsDir,
		Events:     fixture.bus,
		MirrorHead: func(_, _ string) (string, bool) { return headSha, true },
		DiffFiles: func(context.Context, string, string, string, string) ([]string, error) {
			return []string{"web/compose.yml"}, nil
		},
		Dispatch: func(_ context.Context, event planner.RepoEvent) []engine.QueuedRun {
			fixture.dispatched = append(fixture.dispatched, event)
			var runs []engine.QueuedRun
			for i, target := range event.ForcedTargets {
				runs = append(runs, engine.QueuedRun{ID: runID[:len(runID)-1] + string(rune('a'+i)), Project: target.Project.Name, Host: target.Host.Name})
			}
			return runs
		},
		DeployCtx: context.Background(),
		Logger:    logger,
	})
	server, err := New(Config{Token: testToken, SessionTTL: testTTL, Version: "1.2.3", Operations: operations, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	fixture.server = server
	fixture.cookie = server.sessions.issue()
	return fixture
}

func (fixture *fixture) saveRun(t *testing.T, id, project string, status state.DeploymentStatus) {
	t.Helper()
	now := time.Now().UTC()
	run := &state.Deployment{ID: id, Project: project, Host: "vm-1", CommitSha: headSha, Branch: "main", TriggerSource: "poll", Status: status, QueuedAt: now, StartedAt: now}
	if status.Terminal() {
		run.CompletedAt = &now
	}
	if err := fixture.store.SaveDeployment(run); err != nil {
		t.Fatal(err)
	}
}

func (fixture *fixture) writeLog(t *testing.T, id, text string) {
	t.Helper()
	runLog, err := runlog.Open(fixture.runsDir, id)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = runLog.Write([]byte(text))
	if err := runLog.Close(); err != nil {
		t.Fatal(err)
	}
}

// Sends a signed-in request through the full handler.
func (fixture *fixture) get(t *testing.T, target string) (*http.Response, string) {
	t.Helper()
	resp := serve(t, fixture.server, http.MethodGet, target, nil, withCookie(fixture.cookie))
	return resp, readBody(t, resp)
}
