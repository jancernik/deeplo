package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/state"
)

// Records releases r1 to r3 of project on host, with r3 current, and the latest run.
// A successful latest run is the one that recorded r3, unless it has another ID.
func seedReleases(t *testing.T, store *state.FileStore, project, host string, latest state.Deployment) {
	t.Helper()
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateReleases(project, host, func(target *state.TargetReleases) {
		for _, id := range []string{"r1", "r2", "r3"} {
			target.Add(state.Release{ID: host + "-" + id, CommitSha: "sha-" + id, Branch: "main", RepoSubdir: project,
				ComposeFiles: []string{"compose.yml"}, PersistFiles: []string{".env"}}, 3)
		}
	}); err != nil {
		t.Fatal(err)
	}
	latest.Project, latest.Host, latest.StartedAt = project, host, time.Now()
	if latest.ID == "" {
		latest.ID = "1-" + host
		if latest.Status == state.StatusSuccess {
			latest.ID = host + "-r3"
		}
	}
	if err := store.SaveDeployment(&latest); err != nil {
		t.Fatal(err)
	}
}

func TestRollback_SelectsTheRelease(t *testing.T) {
	cases := []struct {
		name, release, want string
		latest              state.Deployment
	}{
		{"previous after a successful deploy", "", "vm-1-r2", state.Deployment{Status: state.StatusSuccess}},
		{"last good one after a failed deploy", "", "vm-1-r3", state.Deployment{Status: state.StatusFailed}},
		{"last recorded one after a deploy that was not recorded", "", "vm-1-r3", state.Deployment{ID: "unrecorded", Status: state.StatusSuccess}},
		{"previous while the recorded deploy still runs", "", "vm-1-r2", state.Deployment{ID: "vm-1-r3", Status: state.StatusRunning}},
		{"same one after a failed rollback", "", "vm-1-r1", state.Deployment{Status: state.StatusFailed, ReleaseID: "vm-1-r1"}},
		{"the requested one", "vm-1-r1", "vm-1-r1", state.Deployment{Status: state.StatusSuccess}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := &deployFixture{mirrorHead: "head", store: state.NewFileStore(t.TempDir())}
			seedReleases(t, fixture.store, "web", "vm-1", testCase.latest)
			runs, err := newDeployService(t, fixture).Rollback(context.Background(), "web", "", testCase.release)
			if err != nil || len(runs) != 1 {
				t.Fatalf("runs = %+v, err %v", runs, err)
			}
			event := fixture.events[0]
			if event.Release == nil || event.Release.ID != testCase.want || event.CommitSha != event.Release.CommitSha ||
				!event.Redeploy || event.Source != planner.TriggerRollback {
				t.Errorf("event = %+v", event)
			}
		})
	}
}

func TestRollback_EachHostUsesItsOwnReleases(t *testing.T) {
	fixture := &deployFixture{store: state.NewFileStore(t.TempDir())}
	seedReleases(t, fixture.store, "api", "vm-1", state.Deployment{Status: state.StatusSuccess})
	seedReleases(t, fixture.store, "api", "vm-2", state.Deployment{Status: state.StatusFailed})
	service := newDeployService(t, fixture)
	if _, err := service.Rollback(context.Background(), "api", "", ""); err != nil {
		t.Fatal(err)
	}
	if len(fixture.events) != 2 || fixture.events[0].Release.ID != "vm-1-r2" || fixture.events[1].Release.ID != "vm-2-r3" {
		t.Fatalf("events = %+v", fixture.events)
	}
	fixture.events = nil
	if _, err := service.Rollback(context.Background(), "api", "", "vm-2-r1"); err != nil {
		t.Fatal(err)
	}
	if len(fixture.events) != 1 || fixture.events[0].ForcedTargets[0].Host.Name != "vm-2" {
		t.Errorf("a release rolls back only its own host, events = %+v", fixture.events)
	}
}

func TestRollback_RefusesWithoutQueuingAnything(t *testing.T) {
	fixture := &deployFixture{config: makeRedeployConfig(), store: state.NewFileStore(t.TempDir())}
	seedReleases(t, fixture.store, "api", "vm-1", state.Deployment{Status: state.StatusSuccess})
	service := newDeployService(t, fixture)
	check := func(host, release, want string) {
		t.Helper()
		_, err := service.Rollback(context.Background(), "api", host, release)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	check("", "", "api on vm-2 has no earlier release to roll back to. No host was rolled back, use --host")
	check("", "nope", `release "nope" not found`)
	check("vm-3", "", "is not a target")
	fixture.config.Projects[0].ComposeFiles = []string{"other.yml"}
	check("vm-1", "", "compose_files of project")
	fixture.config.Projects[0].ComposeFiles = []string{"compose.yml"}
	fixture.config.Hosts[0].Address = ""
	check("vm-1", "", "config is invalid")
	if len(fixture.events) != 0 {
		t.Errorf("events = %+v", fixture.events)
	}
}

func TestStatus_RolledBack(t *testing.T) {
	fixture := &deployFixture{mirrorHead: "head", store: state.NewFileStore(t.TempDir())}
	seedReleases(t, fixture.store, "web", "vm-1", state.Deployment{Status: state.StatusSuccess, CommitSha: "sha-r2", ReleaseID: "vm-1-r2"})
	if err := fixture.store.UpdateReleases("web", "vm-1", func(target *state.TargetReleases) {
		target.Restore(*target.Find("vm-1-r2"), "vm-1-r3")
		target.Hold = &state.Hold{RunID: "1-vm-1"}
	}); err != nil {
		t.Fatal(err)
	}
	status, err := newDeployService(t, fixture).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range status.Targets {
		if target.Project != "web" {
			if target.Held || target.Rollback != nil {
				t.Errorf("unrelated target = %+v", target)
			}
			continue
		}
		if !target.Held || target.State != StateRolledBack || target.Rollback == nil || target.Rollback.ID != "vm-1-r1" {
			t.Errorf("target = %+v", target)
		}
	}
}

func TestStatus_OffersNoRollbackThatTheSettingsRefuse(t *testing.T) {
	fixture := &deployFixture{config: makeRedeployConfig(), store: state.NewFileStore(t.TempDir())}
	seedReleases(t, fixture.store, "web", "vm-1", state.Deployment{Status: state.StatusSuccess, ReleaseID: "vm-1-r3"})
	service := newDeployService(t, fixture)
	web := func() TargetStatus {
		t.Helper()
		status, err := service.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return status.Targets[slices.IndexFunc(status.Targets, func(target TargetStatus) bool { return target.Project == "web" })]
	}
	if target := web(); target.Rollback == nil || target.State == StateRolledBack {
		t.Errorf("without a pause, target = %+v", target)
	}
	for i := range fixture.config.Projects {
		fixture.config.Projects[i].ComposeFiles = []string{"other.yml"}
	}
	if target := web(); target.Rollback != nil {
		t.Errorf("rollback = %+v", target.Rollback)
	}
}

// The known head can still be the commit that was rolled back from.
func TestDeploy_AfterARollbackAsksTheRemote(t *testing.T) {
	fixture := &deployFixture{mirrorHead: "stale", store: state.NewFileStore(t.TempDir())}
	seedReleases(t, fixture.store, "api", "vm-2", state.Deployment{Status: state.StatusSuccess})
	if err := fixture.store.UpdateReleases("api", "vm-2", func(target *state.TargetReleases) {
		target.Hold = &state.Hold{RunID: "1-vm-2"}
	}); err != nil {
		t.Fatal(err)
	}
	service := newDeployService(t, fixture)
	var remoteErr error
	service.options.RemoteHead = func(context.Context, string, string) (string, error) { return "newest", remoteErr }

	if _, err := service.Deploy(context.Background(), "api", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Deploy(context.Background(), "api", "vm-1", false); err != nil {
		t.Fatal(err)
	}
	if fixture.events[0].CommitSha != "newest" || fixture.events[1].CommitSha != "stale" {
		t.Errorf("commits = %s and %s", fixture.events[0].CommitSha, fixture.events[1].CommitSha)
	}
	remoteErr = errors.New("unreachable")
	if _, err := service.Deploy(context.Background(), "api", "", false); err == nil || len(fixture.events) != 2 {
		t.Errorf("err = %v, events = %d", err, len(fixture.events))
	}
}
