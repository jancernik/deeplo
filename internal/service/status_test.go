package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/state"
)

const (
	headSha = "head000000000000000000000000000000000000"
	oldSha  = "old0000000000000000000000000000000000000"
)

type statusFixture struct {
	config  *config.Config
	store   *state.FileStore
	changed []string
	diffErr error
	diffs   int
}

func newStatusFixture(t *testing.T) *statusFixture {
	t.Helper()
	store := state.NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	return &statusFixture{config: makeRedeployConfig(), store: store}
}

func (fixture *statusFixture) service() *Service {
	return New(Config{
		GetConfig:  func() *config.Config { return fixture.config },
		Store:      fixture.store,
		MirrorHead: func(_, _ string) (string, bool) { return headSha, true },
		DiffFiles: func(_ context.Context, _, _, from, to string) ([]string, error) {
			fixture.diffs++
			if from != oldSha || to != headSha {
				return nil, errors.New("unexpected range")
			}
			return fixture.changed, fixture.diffErr
		},
		Logger: quietLogger(),
	})
}

func (fixture *statusFixture) save(t *testing.T, project, host, sha string, status state.DeploymentStatus) {
	t.Helper()
	now := time.Now().UTC()
	if err := fixture.store.SaveDeployment(&state.Deployment{
		ID: state.NewID(), Project: project, Host: host, CommitSha: sha,
		Status: status, QueuedAt: now, StartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

func statesOf(t *testing.T, service *Service) map[string]TargetState {
	t.Helper()
	status, err := service.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	states := make(map[string]TargetState)
	for _, target := range status.Targets {
		states[target.Project+"/"+target.Host] = target.State
	}
	return states
}

func TestStatus_States(t *testing.T) {
	fixture := newStatusFixture(t)
	fixture.changed = []string{"api/compose.yml"}
	fixture.save(t, "api", "vm-1", headSha, state.StatusSuccess)
	fixture.save(t, "api", "vm-2", oldSha, state.StatusSuccess)

	got := statesOf(t, fixture.service())
	want := map[string]TargetState{
		"api/vm-1": StateInSync,
		"api/vm-2": StateOutOfDate,
		"web/vm-1": StateNotDeployed,
	}
	for target, state := range want {
		if got[target] != state {
			t.Errorf("%s = %q, want %q", target, got[target], state)
		}
	}
}

// A commit that does not touch a project is never deployed to it, so the
// project stays in sync at its older commit.
func TestStatus_UnrelatedCommitsKeepTargetInSync(t *testing.T) {
	fixture := newStatusFixture(t)
	fixture.changed = []string{"api/compose.yml"}
	fixture.save(t, "web", "vm-1", oldSha, state.StatusSuccess)
	service := fixture.service()

	if got := statesOf(t, service)["web/vm-1"]; got != StateInSync {
		t.Errorf("web/vm-1 = %q, want in-sync", got)
	}
	statesOf(t, service)
	if fixture.diffs != 1 {
		t.Errorf("diffed %d times, want the result cached", fixture.diffs)
	}
}

// Without a known head there is nothing newer to compare against.
func TestStatus_UnknownHeadKeepsTargetInSync(t *testing.T) {
	fixture := newStatusFixture(t)
	fixture.save(t, "web", "vm-1", oldSha, state.StatusSuccess)
	service := fixture.service()
	service.options.MirrorHead = func(_, _ string) (string, bool) { return "", false }

	if got := statesOf(t, service)["web/vm-1"]; got != StateInSync || fixture.diffs != 0 {
		t.Errorf("web/vm-1 = %q after %d diffs, want in-sync without diffing", got, fixture.diffs)
	}
}

func TestStatus_UnknownDiffCountsAsOutOfDate(t *testing.T) {
	fixture := newStatusFixture(t)
	fixture.diffErr = errors.New("commit missing from mirror")
	fixture.save(t, "web", "vm-1", oldSha, state.StatusSuccess)

	if got := statesOf(t, fixture.service())["web/vm-1"]; got != StateOutOfDate {
		t.Errorf("web/vm-1 = %q, want out-of-date", got)
	}
}

func TestStatus_ActiveAndFailedRuns(t *testing.T) {
	fixture := newStatusFixture(t)
	fixture.save(t, "api", "vm-1", oldSha, state.StatusFailed)
	fixture.save(t, "api", "vm-2", headSha, state.StatusSuccess)
	fixture.save(t, "api", "vm-2", headSha, state.StatusPending)
	fixture.save(t, "web", "vm-1", headSha, state.StatusPending)
	fixture.save(t, "web", "vm-1", headSha, state.StatusRunning)

	status, err := fixture.service().Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]TargetState{
		"api/vm-1": StateFailed,
		"api/vm-2": StateQueued,
		"web/vm-1": StateDeploying,
	}
	for _, target := range status.Targets {
		key := target.Project + "/" + target.Host
		if target.State != want[key] {
			t.Errorf("%s = %q, want %q", key, target.State, want[key])
		}
		if key == "web/vm-1" && (len(target.Active) != 2 || target.Active[0].Status != state.StatusPending) {
			t.Errorf("web/vm-1 active = %+v, want both runs oldest first", target.Active)
		}
		if key == "api/vm-2" && (target.Latest == nil || target.Latest.Status != state.StatusSuccess) {
			t.Errorf("api/vm-2 latest = %+v, want the earlier success", target.Latest)
		}
	}
}

// Targets keep config order, carry their repo and head, and the issues that
// pause deploys are reported.
func TestStatus_ConfigOrderAndIssues(t *testing.T) {
	fixture := newStatusFixture(t)
	fixture.config.Projects[1].DeploySubdir = ".."
	status, err := fixture.service().Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, target := range status.Targets {
		order = append(order, target.Project+"/"+target.Host)
		if target.Repo != "myrepo" || target.Branch != "main" || target.Head != headSha {
			t.Errorf("target = %+v", target)
		}
	}
	if len(order) != 3 || order[0] != "api/vm-1" || order[1] != "api/vm-2" || order[2] != "web/vm-1" {
		t.Errorf("order = %v", order)
	}
	if len(status.Issues) == 0 || status.Issues[0].Field != "projects[1].deploy_subdir" {
		t.Errorf("issues = %+v", status.Issues)
	}
}
