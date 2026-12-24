package engine_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/reporter"
	"github.com/jancernik/deeplo/internal/ssh"
	"github.com/jancernik/deeplo/internal/state"
)

// A host with one web container that runs the image a deploy finds in next.
type scriptedHost struct {
	mutex    sync.Mutex
	next     string // image ID that up starts
	running  string
	missing  bool   // the images to tag are gone
	removal  string // result of an image removal
	failOn   string // a command that contains this fails
	onVerify func()
	commands []string
}

func (host *scriptedHost) Dial(context.Context, ssh.DialConfig) (ssh.Connection, error) {
	return host, nil
}

func (host *scriptedHost) Upload(context.Context, string, string) error { return nil }
func (host *scriptedHost) Close() error                                 { return nil }

func (host *scriptedHost) Run(ctx context.Context, command string) (string, string, error) {
	host.mutex.Lock()
	defer host.mutex.Unlock()
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	host.commands = append(host.commands, command)
	up := strings.Contains(command, " up ")
	if up && !strings.Contains(command, ".deeplo-images.yml") {
		host.running = host.next
	}
	if host.failOn != "" && strings.Contains(command, host.failOn) {
		return "", "scripted", errors.New("exit status 1")
	}
	switch {
	case strings.Contains(command, "docker rmi"):
		return host.removal + "\n", "", nil
	case strings.Contains(command, "docker tag"):
		if host.missing {
			var tags string
			for _, field := range strings.Fields(command) {
				if strings.Contains(field, "deeplo.local/") {
					tags += strings.Trim(field, `'\"`) + "\n"
				}
			}
			return tags, "", nil
		}
	case strings.Contains(command, "docker inspect"):
		if host.running != "" {
			return "/app-web-1|web|" + host.running + "|web:latest\n", "", nil
		}
	case strings.Contains(command, "config --format json"):
		return `{"services":{"web":{}}}`, "", nil
	case strings.Contains(command, "config --services"):
		return "web\n", "", nil
	case strings.Contains(command, " ps "):
		if host.onVerify != nil {
			host.onVerify()
		}
		return `{"Name":"app-web-1","Service":"web","State":"running"}`, "", nil
	}
	return "", "", nil
}

func (host *scriptedHost) ran(text string) int {
	host.mutex.Lock()
	defer host.mutex.Unlock()
	return len(slices.DeleteFunc(slices.Clone(host.commands), func(command string) bool { return !strings.Contains(command, text) }))
}

func runID(number int) string { return fmt.Sprintf("1700000000-0000000%d", number) }

type releaseFixture struct {
	*dispatchFixture
	host   *scriptedHost
	target planner.DeployTarget
	sha    string
	runs   int
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	url, sha := composeRepo(t)
	_, _, target, _ := seededTarget()
	target.Repo.URL = url
	target.Project.KeepReleases = 2
	return &releaseFixture{dispatchFixture: newDispatchFixture(t), host: &scriptedHost{removal: "removed"}, target: target, sha: sha}
}

// Deploys image, or rolls back to release, and returns the run.
func (fixture *releaseFixture) deploy(t *testing.T, ctx context.Context, image string, release *state.Release) *state.Deployment {
	t.Helper()
	fixture.runs++
	fixture.host.next = image
	event := planner.RepoEvent{Source: planner.TriggerWebhook, Branch: "main", CommitSha: fixture.sha, Release: release}
	run := &state.Deployment{ID: runID(fixture.runs), Project: "app", Host: "h1", CommitSha: fixture.sha, Branch: "main"}
	if release != nil {
		run.ReleaseID = release.ID
	}
	_ = engine.DeployTarget(ctx, fixture.env, fixture.target, event, run, nil, fixture.host, fixture.store, reporter.Noop(), quietLogger())
	return fixture.run(t, run.ID)
}

func (fixture *releaseFixture) releases(t *testing.T) *state.TargetReleases {
	t.Helper()
	releases, err := fixture.store.GetReleases("app", "h1")
	if err != nil {
		t.Fatal(err)
	}
	return releases
}

func TestDeployTarget_RecordsReleasesAndRemovesOldImages(t *testing.T) {
	fixture := newReleaseFixture(t)
	ctx := context.Background()
	for _, image := range []string{"sha256:1", "sha256:2", "sha256:3"} {
		if run := fixture.deploy(t, ctx, image, nil); run.Status != state.StatusSuccess {
			t.Fatalf("run = %+v", run)
		}
	}
	releases := fixture.releases(t)
	if len(releases.Releases) != 2 || releases.Current != runID(3) || releases.CurrentRun != runID(3) || len(releases.Unused) != 0 {
		t.Fatalf("releases = %+v", releases)
	}
	if fixture.host.ran("docker rmi") != 1 {
		t.Error("only the image of the dropped release should be removed")
	}

	run := fixture.deploy(t, ctx, "", releases.Previous())
	releases = fixture.releases(t)
	if run.Status != state.StatusSuccess || releases.Current != runID(2) || releases.CurrentRun != run.ID {
		t.Errorf("run = %+v, releases = %+v", run, releases)
	}
	if fixture.host.ran("'.deeplo-images.yml' up ") != 1 {
		t.Error("a rollback should run the pinned images")
	}
}

func TestDeployTarget_RollbackWithoutItsImagesLeavesTheHost(t *testing.T) {
	fixture := newReleaseFixture(t)
	for _, image := range []string{"sha256:1", "sha256:2"} {
		fixture.deploy(t, context.Background(), image, nil)
	}
	fixture.host.missing = true
	run := fixture.deploy(t, context.Background(), "", fixture.releases(t).Previous())
	if run.Status != state.StatusFailed || !strings.Contains(run.Error, "the host no longer has the images of web") {
		t.Errorf("run = %+v", run)
	}
	if fixture.host.ran(" up ") != 2 || fixture.releases(t).Current != runID(2) {
		t.Error("the host should not change")
	}
	if log := fixture.runLog(t, run.ID); !strings.Contains(log, "deeplo rollback app --list") {
		t.Errorf("log:\n%s", log)
	}
}

// The tags can be gone after a prune or on a replaced machine.
func TestDeployTarget_TagsTheImagesOfAnUnchangedRelease(t *testing.T) {
	fixture := newReleaseFixture(t)
	fixture.deploy(t, context.Background(), "sha256:1", nil)
	fixture.deploy(t, context.Background(), "sha256:1", nil)
	releases := fixture.releases(t)
	if len(releases.Releases) != 1 || releases.CurrentRun != runID(2) || len(releases.Unused) != 0 {
		t.Errorf("releases = %+v", releases)
	}
	if fixture.host.ran("deeplo.local/app:"+runID(1)+"-web") != 2 {
		t.Errorf("commands = %q", fixture.host.commands)
	}
}

func TestDeployTarget_FailedDeployRemembersOnlyTheImagesItStarted(t *testing.T) {
	cases := []struct {
		name, running, next, failOn string
		want                        []string
	}{
		{"new image", "sha256:manual", "sha256:bad", " up ", []string{"sha256:bad"}},
		{"unchanged image", "sha256:manual", "sha256:manual", " up ", nil},
		{"before up", "sha256:manual", "sha256:bad", "config --format json", nil},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newReleaseFixture(t)
			fixture.host.running, fixture.host.failOn = testCase.running, testCase.failOn
			if run := fixture.deploy(t, context.Background(), testCase.next, nil); run.Status != state.StatusFailed {
				t.Fatalf("run = %+v", run)
			}
			var got []string
			for _, image := range fixture.releases(t).Unused {
				got = append(got, image.ID)
			}
			if !slices.Equal(got, testCase.want) {
				t.Errorf("unused = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestDeployTarget_RecordsTheReleaseAfterTheDeployRunsOutOfTime(t *testing.T) {
	fixture := newReleaseFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture.host.onVerify = cancel
	fixture.deploy(t, ctx, "sha256:1", nil)
	if releases := fixture.releases(t); releases.Current != runID(1) {
		t.Errorf("releases = %+v", releases)
	}
}

func TestDeployTarget_RetriesImagesThatAnotherReleaseOrContainerNeeds(t *testing.T) {
	for removal, want := range map[string]string{"shared": "", "in-use": "deeplo.local/app:" + runID(1) + "-web"} {
		t.Run(removal, func(t *testing.T) {
			fixture := newReleaseFixture(t)
			fixture.target.Project.KeepReleases = 1
			fixture.host.removal = removal
			fixture.deploy(t, context.Background(), "sha256:1", nil)
			fixture.deploy(t, context.Background(), "sha256:2", nil)
			if unused := fixture.releases(t).Unused; len(unused) != 1 || unused[0].ID != "sha256:1" || unused[0].Tag != want {
				t.Errorf("unused = %+v", unused)
			}
		})
	}
}

// Changes the config of a target that has a release and reconciles the removals.
func reconcileReleases(t *testing.T, change func(*config.Config)) (*dispatchFixture, *scriptedHost) {
	t.Helper()
	fixture := newDispatchFixture(t)
	oldConfig := fixture.config.Load()
	newConfig := *oldConfig
	newConfig.Hosts, newConfig.Projects = slices.Clone(oldConfig.Hosts), slices.Clone(oldConfig.Projects)
	change(&newConfig)
	fixture.config.Store(&newConfig)
	if err := fixture.store.SaveDeployment(&state.Deployment{ID: "1", Project: "app", Host: "h1", Status: state.StatusSuccess, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.UpdateReleases("app", "h1", func(target *state.TargetReleases) {
		target.Add(state.Release{ID: "1", Images: []state.ReleaseImage{{Service: "web", ID: "sha256:1", Reference: "web:latest", Tag: "deeplo.local/app:1-web"}}}, 3)
	}); err != nil {
		t.Fatal(err)
	}
	host := &scriptedHost{removal: "removed"}
	engine.ReconcileRemovals(context.Background(), oldConfig, &newConfig, fixture.env, fixture.store, host, fixture.runner, fixture.config.Load, quietLogger())
	return fixture, host
}

func TestReconcileRemovals_Releases(t *testing.T) {
	cases := []struct {
		name            string
		change          func(*config.Config)
		h1, h2, removed int
	}{
		{"removed project", func(deployConfig *config.Config) { deployConfig.Projects = nil }, 0, 0, 1},
		{"moved directory", func(deployConfig *config.Config) { deployConfig.Projects[0].DeploySubdir = "moved" }, 1, 0, 0},
		{"renamed host", func(deployConfig *config.Config) {
			deployConfig.Hosts[0].Name = "h2"
			deployConfig.Projects[0].Targets = []string{"h2"}
		}, 0, 1, 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture, host := reconcileReleases(t, testCase.change)
			for name, want := range map[string]int{"h1": testCase.h1, "h2": testCase.h2} {
				if releases, err := fixture.store.GetReleases("app", name); err != nil || len(releases.Releases) != want {
					t.Errorf("%s has %+v, want %d releases, err %v", name, releases, want, err)
				}
			}
			if got := host.ran("docker rmi"); got != testCase.removed {
				t.Errorf("removed %d images, want %d", got, testCase.removed)
			}
		})
	}
}
