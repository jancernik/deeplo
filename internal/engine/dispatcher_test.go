package engine_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/reporter"
	"github.com/jancernik/deeplo/internal/runner"
	"github.com/jancernik/deeplo/internal/state"
)

type dispatchFixture struct {
	env        *bootstrap.Config
	store      *state.FileStore
	runner     *runner.Runner
	config     atomic.Pointer[config.Config]
	dispatcher *engine.Dispatcher
	dialer     *recordingDialer
	release    chan struct{}
	unblocked  sync.Once
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// Builds a dispatcher over a real runner and store. The repo URL does not
// exist, so a run that starts fails at git fetch without touching a host.
func newDispatchFixture(t *testing.T) *dispatchFixture {
	t.Helper()
	dataPath := t.TempDir()
	fixture := &dispatchFixture{
		env:     &bootstrap.Config{DataPath: dataPath},
		store:   state.NewFileStore(dataPath),
		runner:  runner.New(runner.Config{MaxWorkers: 4, MaxHostConcurrency: 1}, quietLogger()),
		dialer:  &recordingDialer{},
		release: make(chan struct{}),
	}
	if err := fixture.store.Init(); err != nil {
		t.Fatal(err)
	}
	fixture.runner.Start()
	go engine.DrainResults(fixture.runner.Results())

	_, _, _, deployConfig := seededTarget()
	fixture.config.Store(deployConfig)
	fixture.dispatcher = engine.NewDispatcher(
		fixture.config.Load, fixture.env, fixture.runner, fixture.dialer,
		fixture.store, reporter.Noop(), nil, quietLogger(),
	)
	t.Cleanup(func() {
		fixture.unblock()
		fixture.runner.Stop()
	})
	return fixture
}

// Occupies app/h1 so dispatched runs for it stay pending until unblock.
func (fixture *dispatchFixture) block(t *testing.T) {
	t.Helper()
	started := make(chan struct{})
	if err := fixture.runner.Submit(context.Background(), runner.Job{
		ID: "blocker", Project: "app", Host: "h1",
		DeployFunc: func(context.Context) error {
			close(started)
			<-fixture.release
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocker did not start")
	}
}

func (fixture *dispatchFixture) unblock() {
	fixture.unblocked.Do(func() { close(fixture.release) })
}

func (fixture *dispatchFixture) redeploy(sha string) planner.RepoEvent {
	_, _, target, _ := seededTarget()
	return planner.RepoEvent{
		Source: planner.TriggerRedeploy, RepoName: "r1", Branch: "main", CommitSha: sha,
		ForcedTargets: []planner.DeployTarget{target}, Redeploy: true,
	}
}

func (fixture *dispatchFixture) push(sha string) planner.RepoEvent {
	return planner.RepoEvent{Source: planner.TriggerWebhook, RepoName: "r1", Branch: "main", CommitSha: sha}
}

func (fixture *dispatchFixture) run(t *testing.T, id string) *state.Deployment {
	t.Helper()
	run, err := fixture.store.GetDeployment(id)
	if err != nil || run == nil {
		t.Fatalf("run %s: %+v, err %v", id, run, err)
	}
	return run
}

func (fixture *dispatchFixture) waitStatus(t *testing.T, id string, want state.DeploymentStatus) *state.Deployment {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		run := fixture.run(t, id)
		if run.Status == want {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s status = %q, want %q", id, run.Status, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (fixture *dispatchFixture) runLog(t *testing.T, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixture.env.DataPath, "runs", id+".log"))
	if err != nil {
		t.Fatalf("read run log: %v", err)
	}
	return string(data)
}

func onlyRun(t *testing.T, runs []engine.QueuedRun) engine.QueuedRun {
	t.Helper()
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want exactly one", runs)
	}
	return runs[0]
}

// A queued run is recorded with its ID and log before it starts, keeps the
// same ID through execution, and never replaces the latest deployment while
// pending.
func TestDispatch_RecordsPendingRunAtSubmit(t *testing.T) {
	fixture := newDispatchFixture(t)
	seedReconcileDeployment(t, fixture.store, "app", "h1")
	fixture.block(t)

	queued := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))
	if queued.Joined || queued.Project != "app" || queued.Host != "h1" || !state.ValidRunID.MatchString(queued.ID) {
		t.Fatalf("queued = %+v", queued)
	}

	pending := fixture.run(t, queued.ID)
	if pending.Status != state.StatusPending || pending.QueuedAt.IsZero() || !pending.StartedAt.IsZero() ||
		pending.CommitSha != "abc" || pending.TriggerSource != string(planner.TriggerRedeploy) {
		t.Fatalf("pending record = %+v", pending)
	}
	if latest, _ := fixture.store.GetLatestDeployment("app", "h1"); latest.ID != "app-h1" {
		t.Fatalf("pending run replaced the latest deployment: %+v", latest)
	}
	if log := fixture.runLog(t, queued.ID); !strings.Contains(log, "Run:      "+queued.ID) || !strings.Contains(log, "Queued:   ") {
		t.Errorf("queued log = %q", log)
	}

	fixture.unblock()
	failed := fixture.waitStatus(t, queued.ID, state.StatusFailed)
	if failed.StartedAt.IsZero() || failed.CompletedAt == nil || !strings.HasPrefix(failed.Error, "open repo:") {
		t.Errorf("finished record = %+v", failed)
	}
	if latest, _ := fixture.store.GetLatestDeployment("app", "h1"); latest.ID != queued.ID {
		t.Errorf("executed run should be latest, got %s", latest.ID)
	}
	if log := fixture.runLog(t, queued.ID); !strings.Contains(log, "Started:  ") || strings.Index(log, "Queued:") > strings.Index(log, "Started:") {
		t.Errorf("log should hold the queue header then the start: %q", log)
	}
}

// Concurrent identical requests while a run is queued all get that run.
func TestDispatch_ConcurrentDuplicatesJoinOneRun(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)

	const requests = 20
	ids := make(chan engine.QueuedRun, requests)
	var waitGroup sync.WaitGroup
	for range requests {
		waitGroup.Go(func() {
			ids <- onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))
		})
	}
	waitGroup.Wait()
	close(ids)

	var first string
	joined := 0
	for run := range ids {
		if first == "" {
			first = run.ID
		}
		if run.ID != first {
			t.Fatalf("got runs %s and %s for the same queued deploy", first, run.ID)
		}
		if run.Joined {
			joined++
		}
	}
	if joined != requests-1 {
		t.Errorf("joined = %d, want %d", joined, requests-1)
	}
	runs, _ := fixture.store.ListDeployments("app", "h1", 0)
	if len(runs) != 1 {
		t.Errorf("history holds %d runs, want 1", len(runs))
	}
}

// A redeploy cannot join a queued push run, since the push run may be skipped
// as already deployed. A push can join a queued redeploy.
func TestDispatch_JoinRules(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)

	push := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.push("abc")))
	redeploy := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))
	if redeploy.Joined || redeploy.ID == push.ID {
		t.Fatalf("redeploy joined a push run: push=%+v redeploy=%+v", push, redeploy)
	}
	again := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.push("abc")))
	if !again.Joined || again.ID != redeploy.ID {
		t.Errorf("push should join the queued redeploy %s, got %+v", redeploy.ID, again)
	}
	other := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("def")))
	if other.Joined {
		t.Errorf("a different commit must queue its own run, got %+v", other)
	}
}

// Once a run starts, a new request queues a new run.
func TestDispatch_RunningRunIsNotJoined(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	first := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))
	fixture.unblock()
	fixture.waitStatus(t, first.ID, state.StatusFailed)

	second := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))
	if second.Joined || second.ID == first.ID {
		t.Fatalf("second = %+v, want a new run", second)
	}
}

// A target removed from config while queued is skipped, not deployed.
func TestDispatch_TargetRemovedWhileQueuedIsSkipped(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	queued := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))

	_, host, target, _ := seededTarget()
	fixture.config.Store(&config.Config{Hosts: []config.Host{host}, Repos: []config.RepoConfig{target.Repo}})
	fixture.unblock()

	skipped := fixture.waitStatus(t, queued.ID, state.StatusSkipped)
	if skipped.Error != "target no longer in config" || skipped.CompletedAt == nil || !skipped.StartedAt.IsZero() {
		t.Errorf("skipped record = %+v", skipped)
	}
	if latest, _ := fixture.store.GetLatestDeployment("app", "h1"); latest != nil {
		t.Errorf("a skipped run must not become latest: %+v", latest)
	}
	if log := fixture.runLog(t, queued.ID); !strings.Contains(log, "Skipped:  ") {
		t.Errorf("log = %q", log)
	}
}

// Log followers stop at the final record, so the settle line must already be
// in the log when that record is saved.
func TestDispatch_SettleLogsBeforeFinalRecord(t *testing.T) {
	fixture := newDispatchFixture(t)
	logAtFinal := make(chan string, 1)
	fixture.store.SetRunObserver(func(run *state.Deployment) {
		if run.Status.Terminal() {
			data, _ := os.ReadFile(filepath.Join(fixture.env.DataPath, "runs", run.ID+".log"))
			logAtFinal <- string(data)
		}
	})
	fixture.block(t)
	onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))

	_, host, target, _ := seededTarget()
	fixture.config.Store(&config.Config{Hosts: []config.Host{host}, Repos: []config.RepoConfig{target.Repo}})
	fixture.unblock()

	select {
	case log := <-logAtFinal:
		if !strings.Contains(log, "Skipped:  ") {
			t.Errorf("final record saved before its log line:\n%s", log)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run never finished")
	}
}

// A push queued twice for one commit runs once; the second is settled as
// skipped when its turn comes.
func TestDispatch_PushAlreadyDeployedWhenItStartsIsSkipped(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	queued := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.push("abc")))

	now := time.Now().UTC()
	if err := fixture.store.SaveDeployment(&state.Deployment{
		ID: "1700000000-aaaaaaaa", Project: "app", Host: "h1", CommitSha: "abc",
		Status: state.StatusSuccess, StartedAt: now, CompletedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	fixture.unblock()

	skipped := fixture.waitStatus(t, queued.ID, state.StatusSkipped)
	if !strings.HasPrefix(skipped.Error, "already deployed at") {
		t.Errorf("skipped record = %+v", skipped)
	}
}

// Runs still queued at shutdown are cancelled, not left pending.
func TestDispatch_ShutdownCancelsQueuedRuns(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	queued := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))

	stopped := make(chan struct{})
	go func() { fixture.runner.Stop(); close(stopped) }()
	time.Sleep(20 * time.Millisecond)
	fixture.unblock()
	<-stopped

	cancelled := fixture.waitStatus(t, queued.ID, state.StatusCancelled)
	if !strings.HasPrefix(cancelled.Error, "cancelled before start:") {
		t.Errorf("cancelled record = %+v", cancelled)
	}
	// A new request after shutdown is recorded and cancelled immediately.
	late := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("def")))
	if run := fixture.run(t, late.ID); run.Status != state.StatusCancelled || !strings.HasPrefix(run.Error, "not queued:") {
		t.Errorf("late run = %+v", run)
	}
}

// A cancelled event context settles the queued run.
func TestDispatch_CancelledContextCancelsQueuedRun(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	ctx, cancel := context.WithCancel(context.Background())
	queued := onlyRun(t, fixture.dispatcher.Dispatch(ctx, fixture.redeploy("abc")))
	cancel()

	fixture.waitStatus(t, queued.ID, state.StatusCancelled)
	next := onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")))
	if next.Joined {
		t.Error("a cancelled run must not be joined")
	}
}

// Deploys pause while the config has blocking issues, as the startup warning says.
func TestDispatch_BlockingConfigIssuesPauseDeploys(t *testing.T) {
	fixture := newDispatchFixture(t)
	_, _, _, deployConfig := seededTarget()
	deployConfig.Projects[0].DeploySubdir = ".."
	fixture.config.Store(deployConfig)

	if runs := fixture.dispatcher.Dispatch(context.Background(), fixture.redeploy("abc")); len(runs) != 0 {
		t.Fatalf("runs = %+v, want none", runs)
	}
	if runs, _ := fixture.store.ListDeployments("", "", 0); len(runs) != 0 {
		t.Errorf("nothing should be recorded, got %+v", runs)
	}
}

// DeployTarget refuses a directory outside deploy_dir before reaching the host,
// even when handed a target that bypassed config validation.
func TestDeployTarget_RefusesUnsafeRemoteDir(t *testing.T) {
	fixture := newDispatchFixture(t)
	_, _, target, _ := seededTarget()
	target.Project.DeploySubdir = ".."
	run := &state.Deployment{ID: state.NewID(), Project: "app", Host: "h1", CommitSha: "abc", Status: state.StatusPending, QueuedAt: time.Now().UTC()}

	err := engine.DeployTarget(context.Background(), fixture.env, target, fixture.redeploy("abc"), run,
		nil, fixture.dialer, fixture.store, reporter.Noop(), quietLogger())
	if err == nil || !strings.HasPrefix(err.Error(), "unsafe remote directory:") {
		t.Fatalf("err = %v", err)
	}
	if dials, _ := fixture.dialer.snapshot(); dials != 0 {
		t.Errorf("dialed the host %d times", dials)
	}
	if got := fixture.run(t, run.ID); got.Status != state.StatusFailed {
		t.Errorf("status = %q", got.Status)
	}
	if summary := engine.ConciseSummary(err, "h1"); summary != "Invalid deploy path for h1" {
		t.Errorf("summary = %q", summary)
	}
}
