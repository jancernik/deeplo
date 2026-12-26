package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/service"
	"github.com/jancernik/deeplo/internal/state"
)

// Wraps a real Service over a temp FileStore. Remote operations can be
// replaced per test; unset ones fall through to the Service.
type fakeOps struct {
	*service.Service
	store        *state.FileStore
	deployConfig *config.Config
	containers   func(context.Context) []service.HostContainers
	probe        func(context.Context) []service.HostProbe
	reload       func(context.Context) error
	deploy       func(context.Context, string, string, bool) ([]engine.QueuedRun, error)
	rollback     func(project, host, release string) ([]engine.QueuedRun, error)
	subscribe    func(int) *events.Subscription
	logs         func(context.Context, service.LogsRequest, io.Writer) error
}

func (ops *fakeOps) Logs(ctx context.Context, request service.LogsRequest, w io.Writer) error {
	if ops.logs != nil {
		return ops.logs(ctx, request, w)
	}
	return ops.Service.Logs(ctx, request, w)
}

func (ops *fakeOps) Subscribe(buffer int) *events.Subscription {
	if ops.subscribe != nil {
		return ops.subscribe(buffer)
	}
	return ops.Service.Subscribe(buffer)
}

func (ops *fakeOps) Containers(ctx context.Context) []service.HostContainers {
	if ops.containers != nil {
		return ops.containers(ctx)
	}
	return ops.Service.Containers(ctx)
}

func (ops *fakeOps) Probe(ctx context.Context) []service.HostProbe {
	if ops.probe != nil {
		return ops.probe(ctx)
	}
	return ops.Service.Probe(ctx)
}

func (ops *fakeOps) Reload(ctx context.Context) error {
	if ops.reload != nil {
		return ops.reload(ctx)
	}
	return ops.Service.Reload(ctx)
}

func (ops *fakeOps) Deploy(ctx context.Context, project, host string, pull bool) ([]engine.QueuedRun, error) {
	if ops.deploy != nil {
		return ops.deploy(ctx, project, host, pull)
	}
	return ops.Service.Deploy(ctx, project, host, pull)
}

// newTestServer builds a Server over a real FileStore in a temp dir and returns
// it together with the runs dir so individual tests can seed log files. The
// optional mutate hook lets a test replace operations.
func newTestServer(t *testing.T, mutate func(*fakeOps)) (*Server, string) {
	t.Helper()
	dataDir := t.TempDir()
	runsDir := filepath.Join(dataDir, "runs")
	if err := os.MkdirAll(runsDir, 0755); err != nil {
		t.Fatal(err)
	}
	store := state.NewFileStore(dataDir)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	bus := events.NewBus()
	store.SetRunObserver(bus.PublishRun)
	ops := &fakeOps{store: store, deployConfig: &config.Config{}}
	ops.Service = service.New(service.Config{
		GetConfig:  func() *config.Config { return ops.deployConfig },
		Store:      store,
		RunsDir:    runsDir,
		Events:     bus,
		MirrorHead: func(_, _ string) (string, bool) { return "", false },
		Logger:     logger,
	})
	if mutate != nil {
		mutate(ops)
	}
	return New(Config{
		StartedAt:  time.Now().Add(-90 * time.Second),
		Version:    "1.2.3",
		Operations: ops,
		Logger:     logger,
	}), runsDir
}

func storeOf(server *Server) *state.FileStore {
	return server.config.Operations.(*fakeOps).store
}

// do issues a request through the server's full mux so routing is exercised too.
func do(t *testing.T, server *Server, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, target, nil)
	server.httpServer.Handler.ServeHTTP(recorder, request)
	return recorder
}

func decode[T any](t *testing.T, recorder *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	return value
}

func seedDeployment(t *testing.T, store *state.FileStore, id, project, host string, startedAt time.Time) {
	t.Helper()
	if err := store.SaveDeployment(&state.Deployment{
		ID:        id,
		Project:   project,
		Host:      host,
		Status:    state.StatusSuccess,
		StartedAt: startedAt,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHandleHealth(t *testing.T) {
	server, _ := newTestServer(t, nil)
	recorder := do(t, server, http.MethodGet, "/api/v1/health")

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	body := decode[HealthResponse](t, recorder)
	if !body.OK {
		t.Error("OK = false, want true")
	}
	if body.Version != "1.2.3" {
		t.Errorf("Version = %q, want 1.2.3", body.Version)
	}
	if body.Uptime == "" {
		t.Error("Uptime is empty")
	}
}

func TestHandleDeployments(t *testing.T) {
	server, _ := newTestServer(t, nil)
	now := time.Now()
	seedDeployment(t, storeOf(server), "1-aaaaaaaa", "web", "prod", now)
	seedDeployment(t, storeOf(server), "2-bbbbbbbb", "api", "prod", now)

	recorder := do(t, server, http.MethodGet, "/api/v1/deployments")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := decode[DeploymentsResponse](t, recorder)
	if len(body.Deployments) != 2 {
		t.Fatalf("got %d deployments, want 2", len(body.Deployments))
	}
}

func TestHandleStatus(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.deployConfig = &config.Config{
			Hosts:    []config.Host{{Name: "prod", Address: "10.0.0.1", DeployDir: "/srv"}},
			Repos:    []config.RepoConfig{{Name: "infra", URL: "git@github.com:org/infra.git", Branch: "main"}},
			Projects: []config.Project{{Name: "web", Repo: "infra", RepoSubdir: "web", DeploySubdir: "..", Targets: []string{"prod"}}},
		}
	})
	seedDeployment(t, storeOf(server), "1-aaaaaaaa", "web", "prod", time.Now())

	recorder := do(t, server, http.MethodGet, "/api/v1/status")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body)
	}
	body := decode[StatusResponse](t, recorder)
	if !body.Paused || len(body.Issues) == 0 || body.Issues[0].Field != "projects[0].deploy_subdir" {
		t.Errorf("paused=%v issues=%+v", body.Paused, body.Issues)
	}
	if len(body.Targets) != 1 {
		t.Fatalf("targets = %+v", body.Targets)
	}
	target := body.Targets[0]
	if target.Project != "web" || target.Host != "prod" || target.Repo != "infra" || target.State != "in-sync" ||
		target.Latest == nil || target.Latest.ID != "1-aaaaaaaa" || target.Active != nil {
		t.Errorf("target = %+v", target)
	}
}

func TestHandleRuns_FilterAndLimit(t *testing.T) {
	server, _ := newTestServer(t, nil)
	base := time.Now()
	seedDeployment(t, storeOf(server), "1-aaaaaaaa", "web", "prod", base.Add(-3*time.Minute))
	seedDeployment(t, storeOf(server), "2-bbbbbbbb", "web", "prod", base.Add(-2*time.Minute))
	seedDeployment(t, storeOf(server), "3-cccccccc", "api", "prod", base.Add(-1*time.Minute))

	// Filter by project.
	recorder := do(t, server, http.MethodGet, "/api/v1/runs?project=web&host=prod")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := decode[RunsResponse](t, recorder)
	if len(body.Runs) != 2 {
		t.Fatalf("project filter: got %d runs, want 2", len(body.Runs))
	}
	for _, run := range body.Runs {
		if run.Project != "web" {
			t.Errorf("unexpected project %q in filtered runs", run.Project)
		}
	}

	// Limit caps the result count.
	recorder = do(t, server, http.MethodGet, "/api/v1/runs?project=web&host=prod&limit=1")
	body = decode[RunsResponse](t, recorder)
	if len(body.Runs) != 1 {
		t.Fatalf("limit=1: got %d runs, want 1", len(body.Runs))
	}
}

// TestHandleRuns_InvalidLimitFallsBack verifies a non-numeric or non-positive
// limit is ignored rather than rejected, falling back to the default.
func TestHandleRuns_InvalidLimitFallsBack(t *testing.T) {
	server, _ := newTestServer(t, nil)
	seedDeployment(t, storeOf(server), "1-aaaaaaaa", "web", "prod", time.Now())

	for _, target := range []string{
		"/api/v1/runs?limit=abc",
		"/api/v1/runs?limit=0",
		"/api/v1/runs?limit=-5",
	} {
		recorder := do(t, server, http.MethodGet, target)
		if recorder.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", target, recorder.Code)
		}
	}
}

func TestHandleRunLog_Serves(t *testing.T) {
	server, runsDir := newTestServer(t, nil)
	if err := os.WriteFile(filepath.Join(runsDir, "1-aaaaaaaa.log"), []byte("line one\n"), 0644); err != nil {
		t.Fatal(err)
	}

	recorder := do(t, server, http.MethodGet, "/api/v1/runs/1-aaaaaaaa/log")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if nosniff := recorder.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if recorder.Body.String() != "line one\n" {
		t.Errorf("body = %q", recorder.Body.String())
	}
}

func TestHandleRunLog_InvalidID(t *testing.T) {
	server, _ := newTestServer(t, nil)
	recorder := do(t, server, http.MethodGet, "/api/v1/runs/not-a-valid-id/log")
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func TestHandleRunLog_NotFound(t *testing.T) {
	server, _ := newTestServer(t, nil)
	recorder := do(t, server, http.MethodGet, "/api/v1/runs/9-99999999/log")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
}

// The refresh JSON is the CLI's contract: errors as strings, services null
// when a project has none, projects omitted when the host was unreachable.
func TestHandleRefresh_WireFormat(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.containers = func(context.Context) []service.HostContainers {
			return []service.HostContainers{
				{Host: "prod", Projects: []service.ProjectContainers{
					{Project: "web", Services: []compose.ServiceStatus{{Service: "app", State: "running", Status: "Up", Health: "healthy", Image: "nginx:1.27"}}},
					{Project: "empty"},
					{Project: "broken", Err: errors.New("compose ps: exit status 1")},
				}},
				{Host: "stage", Err: errors.New("SSH dial: timeout")},
			}
		}
	})
	recorder := do(t, server, http.MethodPost, "/api/v1/refresh")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	want := `{"hosts":[{"host":"prod","projects":[` +
		`{"project":"web","services":[{"service":"app","state":"running","status":"Up","image":"nginx:1.27"}]},` +
		`{"project":"empty","services":null},` +
		`{"project":"broken","error":"compose ps: exit status 1","services":null}]},` +
		`{"host":"stage","error":"SSH dial: timeout"}]}` + "\n"
	if got := recorder.Body.String(); got != want {
		t.Errorf("body:\n got  %s\n want %s", got, want)
	}
}

func TestHandleProbe_WireFormat(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.probe = func(context.Context) []service.HostProbe {
			return []service.HostProbe{
				{Host: "prod", Address: "10.0.0.1"},
				{Host: "stage", Address: "10.0.0.2", Err: errors.New("dial timeout")},
			}
		}
	})
	recorder := do(t, server, http.MethodPost, "/api/v1/probe")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	want := `{"hosts":[{"host":"prod","address":"10.0.0.1","ok":true},` +
		`{"host":"stage","address":"10.0.0.2","ok":false,"error":"dial timeout"}]}` + "\n"
	if got := recorder.Body.String(); got != want {
		t.Errorf("body:\n got  %s\n want %s", got, want)
	}
}

func TestHandleReload_NoReloader(t *testing.T) {
	server, _ := newTestServer(t, nil)
	recorder := do(t, server, http.MethodPost, "/api/v1/reload")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if body := decode[ReloadResponse](t, recorder); !body.OK {
		t.Error("OK = false, want true")
	}
}

func TestHandleReload_Success(t *testing.T) {
	called := false
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.reload = func(context.Context) error {
			called = true
			return nil
		}
	})
	recorder := do(t, server, http.MethodPost, "/api/v1/reload")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if !called {
		t.Error("Reload was not invoked")
	}
}

func TestHandleReload_Error(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.reload = func(context.Context) error {
			return errors.New("bad config")
		}
	})
	recorder := do(t, server, http.MethodPost, "/api/v1/reload")
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", recorder.Code)
	}
	body := decode[errorBody](t, recorder)
	if body.Error != "bad config" {
		t.Errorf("error = %q, want %q", body.Error, "bad config")
	}
}

func TestHandleDeploy_MissingProject(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.deploy = func(context.Context, string, string, bool) ([]engine.QueuedRun, error) {
			t.Fatal("Deploy must not be called when project is missing")
			return nil, nil
		}
	})
	recorder := do(t, server, http.MethodPost, "/api/v1/deploy")
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func TestHandleDeploy_Success(t *testing.T) {
	var gotProject, gotHost string
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.deploy = func(_ context.Context, project, host string, _ bool) ([]engine.QueuedRun, error) {
			gotProject, gotHost = project, host
			return []engine.QueuedRun{
				{ID: "1700000000-aaaaaaaa", Project: "web", Host: "prod"},
				{ID: "1700000000-bbbbbbbb", Project: "web", Host: "edge", Joined: true},
			}, nil
		}
	})
	recorder := do(t, server, http.MethodPost, "/api/v1/deploy?project=web&host=prod")
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", recorder.Code)
	}
	if gotProject != "web" || gotHost != "prod" {
		t.Errorf("Deploy got (%q, %q), want (web, prod)", gotProject, gotHost)
	}
	want := `{"targets":["web/prod","web/edge"],"runs":[` +
		`{"id":"1700000000-aaaaaaaa","project":"web","host":"prod"},` +
		`{"id":"1700000000-bbbbbbbb","project":"web","host":"edge","joined":true}]}` + "\n"
	if got := recorder.Body.String(); got != want {
		t.Errorf("body:\n got  %s\n want %s", got, want)
	}
}

func TestHandleDeploy_Pull(t *testing.T) {
	for _, tc := range []struct {
		query string
		code  int
		pull  bool
	}{
		{"", http.StatusAccepted, false},
		{"&pull=true", http.StatusAccepted, true},
		{"&pull=1", http.StatusAccepted, true},
		{"&pull=false", http.StatusAccepted, false},
		{"&pull=yes", http.StatusBadRequest, false},
	} {
		called, gotPull := false, false
		server, _ := newTestServer(t, func(ops *fakeOps) {
			ops.deploy = func(_ context.Context, _, _ string, pull bool) ([]engine.QueuedRun, error) {
				called, gotPull = true, pull
				return []engine.QueuedRun{{ID: "1700000000-aaaaaaaa", Project: "web", Host: "prod"}}, nil
			}
		})
		recorder := do(t, server, http.MethodPost, "/api/v1/deploy?project=web"+tc.query)
		if recorder.Code != tc.code {
			t.Errorf("%q: status = %d, want %d", tc.query, recorder.Code, tc.code)
		}
		if tc.code == http.StatusBadRequest && called {
			t.Errorf("%q: invalid pull value still deployed", tc.query)
		}
		if gotPull != tc.pull {
			t.Errorf("%q: pull = %v, want %v", tc.query, gotPull, tc.pull)
		}
	}
}

func TestHandleDeploy_Error(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.deploy = func(context.Context, string, string, bool) ([]engine.QueuedRun, error) {
			return nil, errors.New("unknown project")
		}
	})
	recorder := do(t, server, http.MethodPost, "/api/v1/deploy?project=nope")
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	body := decode[errorBody](t, recorder)
	if body.Error != "unknown project" {
		t.Errorf("error = %q", body.Error)
	}
}

// TestMethodRouting verifies the mux rejects wrong methods (e.g. GET on a
// POST-only route) with 405, confirming the method-scoped patterns are wired.
func TestMethodRouting(t *testing.T) {
	server, _ := newTestServer(t, nil)
	recorder := do(t, server, http.MethodGet, "/api/v1/deploy?project=web")
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", recorder.Code)
	}
}

func TestHandleHealth_NamesAnAvailableUpdate(t *testing.T) {
	server, _ := newTestServer(t, nil)
	server.config.UpdateAvailable = func() string { return "1.3.0" }
	if response := decode[HealthResponse](t, do(t, server, http.MethodGet, "/api/v1/health")); response.UpdateAvailable != "1.3.0" {
		t.Errorf("response = %+v", response)
	}
}
