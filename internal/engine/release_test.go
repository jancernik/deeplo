package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/mirror"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/state"
)

func (fixture *dispatchFixture) rollback(releaseID string) planner.RepoEvent {
	event := fixture.redeploy("old")
	event.Source = planner.TriggerRollback
	event.Release = &state.Release{ID: releaseID, CommitSha: "old"}
	return event
}

func (fixture *dispatchFixture) hold(t *testing.T) *state.Hold {
	t.Helper()
	releases, err := fixture.store.GetReleases("app", "h1")
	if err != nil {
		t.Fatal(err)
	}
	return releases.Hold
}

func (fixture *dispatchFixture) dispatch(t *testing.T, event planner.RepoEvent) engine.QueuedRun {
	t.Helper()
	return onlyRun(t, fixture.dispatcher.Dispatch(context.Background(), event))
}

func TestDispatch_RollbackPausesAutomaticDeploys(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	queuedPush := fixture.dispatch(t, fixture.push("new"))
	rollback := fixture.dispatch(t, fixture.rollback("1"))

	if hold := fixture.hold(t); hold == nil || hold.RunID != rollback.ID {
		t.Fatalf("hold = %+v, want run %s", hold, rollback.ID)
	}
	if run := fixture.run(t, rollback.ID); run.ReleaseID != "1" || run.TriggerSource != "rollback" {
		t.Errorf("run = %+v", run)
	}
	if runs := fixture.dispatcher.Dispatch(context.Background(), fixture.push("newer")); len(runs) != 0 {
		t.Errorf("a push during the pause queued %+v", runs)
	}

	fixture.unblock()
	if run := fixture.waitStatus(t, queuedPush.ID, state.StatusSkipped); !strings.Contains(run.Error, "paused") {
		t.Errorf("reason = %q", run.Error)
	}
	fixture.waitStatus(t, rollback.ID, state.StatusFailed)
	if fixture.hold(t) == nil {
		t.Error("a failed rollback should keep automatic deploys paused")
	}
}

func TestDispatch_ManualDeployEndsThePause(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	rollback := fixture.dispatch(t, fixture.rollback("1"))
	deploy := fixture.dispatch(t, fixture.redeploy("new"))
	if hold := fixture.hold(t); hold != nil {
		t.Fatalf("hold = %+v", hold)
	}
	fixture.unblock()
	fixture.waitStatus(t, rollback.ID, state.StatusSkipped)
	// The fixture repo does not exist, so a run that starts fails.
	fixture.waitStatus(t, deploy.ID, state.StatusFailed)
}

func TestDispatch_RollbackSupersedesQueuedManualDeploy(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	deploy := fixture.dispatch(t, fixture.redeploy("new"))
	rollback := fixture.dispatch(t, fixture.rollback("1"))
	fixture.unblock()
	if run := fixture.waitStatus(t, deploy.ID, state.StatusSkipped); run.Error != "superseded by a later rollback" {
		t.Errorf("reason = %q", run.Error)
	}
	fixture.waitStatus(t, rollback.ID, state.StatusFailed)
}

func TestDispatch_RollbackJoinsOnlyTheSameRollback(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	deploy := fixture.dispatch(t, fixture.redeploy("old"))
	first := fixture.dispatch(t, fixture.rollback("1"))
	other := fixture.dispatch(t, fixture.rollback("2"))
	again := fixture.dispatch(t, fixture.rollback("1"))
	if first.Joined || other.Joined || first.ID == deploy.ID {
		t.Errorf("deploy %+v, first %+v, other %+v", deploy, first, other)
	}
	if !again.Joined || again.ID != first.ID {
		t.Errorf("again = %+v, want %s", again, first.ID)
	}
	if hold := fixture.hold(t); hold.RunID != first.ID {
		t.Errorf("the last requested rollback should run, hold = %+v", hold)
	}
	fixture.unblock()
	fixture.waitStatus(t, other.ID, state.StatusSkipped)
	fixture.waitStatus(t, first.ID, state.StatusFailed)
}

func TestCheckReleaseSettings(t *testing.T) {
	project := config.Project{Name: "app", RepoSubdir: "app", ComposeFiles: []string{"compose.yml"}, PersistFiles: []string{".env"}}
	release := &state.Release{ID: "1", RepoSubdir: "app", ComposeFiles: []string{"compose.yml"}, PersistFiles: []string{".env"}}
	if err := engine.CheckReleaseSettings(release, project); err != nil {
		t.Errorf("unchanged settings: %v", err)
	}
	project.ComposeFiles = append(slices.Clone(project.ComposeFiles), "prod.yml")
	project.ExtraFiles = []string{"nginx.conf"}
	err := engine.CheckReleaseSettings(release, project)
	if err == nil || !strings.HasPrefix(err.Error(), `compose_files, extra_files of project "app" changed`) {
		t.Errorf("err = %v", err)
	}
}

// The bad push is still queued when the deploy of the fix ends the pause.
func TestDispatch_RunsFromBeforeThePauseStaySkipped(t *testing.T) {
	fixture := newDispatchFixture(t)
	fixture.block(t)
	fix := fixture.dispatch(t, fixture.redeploy("fix"))
	bad := fixture.dispatch(t, fixture.push("bad"))
	fixture.dispatch(t, fixture.rollback("1"))
	if again := fixture.dispatch(t, fixture.redeploy("fix")); !again.Joined || again.ID != fix.ID {
		t.Fatalf("again = %+v, want %s", again, fix.ID)
	}
	fixture.unblock()
	fixture.waitStatus(t, bad.ID, state.StatusSkipped)
	fixture.waitStatus(t, fix.ID, state.StatusFailed)
	later := fixture.dispatch(t, fixture.push("later"))
	fixture.waitStatus(t, later.ID, state.StatusFailed)
}

func TestDispatch_UnreadableReleasesPauseAutomaticDeploys(t *testing.T) {
	fixture := newDispatchFixture(t)
	path := filepath.Join(fixture.env.DataPath, "state", "releases")
	if err := fixture.store.UpdateReleases("app", "h1", func(*state.TargetReleases) {}); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(path)
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %v, err %v", files, err)
	}
	if err := os.WriteFile(filepath.Join(path, files[0].Name()), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, event := range []planner.RepoEvent{fixture.push("new"), fixture.rollback("1")} {
		if runs := fixture.dispatcher.Dispatch(context.Background(), event); len(runs) != 0 {
			t.Errorf("%s queued %+v", event.Source, runs)
		}
	}
}

// The status shows the newest commit although it is not deployed.
func TestDispatch_FetchesCommitsPushedDuringAPause(t *testing.T) {
	fixture := newDispatchFixture(t)
	url, sha := composeRepo(t)
	fixture.config.Load().Repos[0].URL = url
	if err := fixture.store.UpdateReleases("app", "h1", func(target *state.TargetReleases) {
		target.Hold = &state.Hold{RunID: runID(1)}
	}); err != nil {
		t.Fatal(err)
	}
	if runs := fixture.dispatcher.Dispatch(context.Background(), fixture.push(sha)); len(runs) != 0 {
		t.Errorf("runs = %+v", runs)
	}
	repo, err := mirror.Find(url, fixture.env.DataPath, nil, quietLogger())
	if err != nil || repo == nil || !repo.HasCommit(context.Background(), sha) {
		t.Errorf("mirror = %v, err %v", repo, err)
	}
}

func TestResumeRollbacks(t *testing.T) {
	cases := []struct {
		name, reason string
		status       state.DeploymentStatus
		want         int
	}{
		{"cancelled before it started", "", state.StatusCancelled, 1},
		{"interrupted while it ran", "interrupted: daemon stopped", state.StatusFailed, 1},
		{"failed", "the image is gone", state.StatusFailed, 0},
		{"succeeded", "", state.StatusSuccess, 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			store := makeTestStore(t)
			_, _, _, deployConfig := seededTarget()
			project := deployConfig.Projects[0]
			if err := store.UpdateReleases("app", "h1", func(target *state.TargetReleases) {
				target.Add(state.Release{ID: "1", CommitSha: "old", RepoSubdir: project.RepoSubdir, ComposeFiles: project.ComposeFiles}, 3)
				target.Hold = &state.Hold{RunID: runID(2)}
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveDeployment(&state.Deployment{ID: runID(2), Project: "app", Host: "h1", ReleaseID: "1",
				Status: testCase.status, Error: testCase.reason, StartedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			var events []planner.RepoEvent
			engine.ResumeRollbacks(context.Background(), deployConfig, store,
				func(_ context.Context, event planner.RepoEvent) { events = append(events, event) }, quietLogger())
			if len(events) != testCase.want || testCase.want == 1 && (events[0].Release.ID != "1" || events[0].CommitSha != "old") {
				t.Errorf("events = %+v", events)
			}
		})
	}
}

// The mirror knows the commit of a manual deploy that no push event reported.
func TestReconcileProjectChanges_DeploysTheMirrorHead(t *testing.T) {
	store := makeTestStore(t)
	if err := store.SaveRepoState(&state.RepoState{Repo: "r1", Branch: "main", LastDeployedSha: "bad"}); err != nil {
		t.Fatal(err)
	}
	_, _, _, oldConfig := seededTarget()
	_, _, _, newConfig := seededTarget()
	newConfig.Projects[0].PersistFiles = []string{".env"}
	var got string
	engine.ReconcileProjectChanges(context.Background(), oldConfig, newConfig, store,
		func(string, string) (string, bool) { return "fix", true },
		func(_ context.Context, event planner.RepoEvent) { got = event.CommitSha }, quietLogger())
	if got != "fix" {
		t.Errorf("deployed %q", got)
	}
}
