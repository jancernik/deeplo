//go:build integration

package engine_test

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"log/slog"

	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/state"
)

const releaseTestImage = "deeplo-itest-release"

const releaseComposeYAML = `services:
  tagged:
    image: deeplo-itest-release:latest
    command: ["sleep", "300"]
    stop_grace_period: 0s
  built:
    build: .
    command: ["sleep", "300"]
    stop_grace_period: 0s
`

func docker(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func imageExists(id string) bool {
	return exec.Command("docker", "image", "inspect", id).Run() == nil
}

// Points the floating tag at a new image and returns its ID.
func moveTag(t *testing.T, version string) string {
	t.Helper()
	docker(t, "FROM busybox:latest\nRUN echo "+version+" "+t.TempDir()+" >/version\n", "build", "-q", "-t", releaseTestImage, "-")
	return docker(t, "", "image", "inspect", "--format", "{{.Id}}", releaseTestImage)
}

// Deploys two versions of a pulled tag and a built image, rolls back, deploys a third
// version and tears down, against the images that Docker has at each step.
func TestRollbackAndImageCleanupIntegration(t *testing.T) {
	env := setupIntegration(t)
	ctx := context.Background()
	project := &env.configWith.Projects[0]
	project.ExtraFiles = []string{"Dockerfile"}
	project.KeepReleases = 2
	t.Cleanup(func() {
		env.composeDown(t)
		ids, _ := exec.Command("docker", "images", "-q", "--filter", "reference=deeplo.local/app", "--filter", "reference="+releaseTestImage, "--filter", "reference=app-built").Output()
		for _, id := range strings.Fields(string(ids)) {
			_ = exec.Command("docker", "rmi", "--force", id).Run()
		}
	})

	running := func(service string) string {
		return docker(t, "", "inspect", "--format", "{{.Image}}", "app-"+service+"-1")
	}
	releases := func() *state.TargetReleases {
		target, err := env.store.GetReleases("app", "h1")
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	deploy := func(sha string, redeploy bool) {
		t.Helper()
		event := planner.RepoEvent{Source: planner.TriggerWebhook, RepoName: "app-repo", Branch: "main", CommitSha: sha}
		if redeploy {
			event.Source, event.Redeploy = planner.TriggerRedeploy, true
		}
		env.deployHandler(ctx, event)
		if run := waitDeploy(t, env.store, "app", "h1", sha, time.Minute); run.Status != state.StatusSuccess {
			t.Fatalf("deploy: %s", run.Error)
		}
	}
	push := func(version string) string {
		return commitFile(t, env.bareURL, "Dockerfile", "FROM busybox:latest\nRUN echo "+version+" "+t.TempDir()+" >/version\n")
	}

	commitFile(t, env.bareURL, "compose.yaml", releaseComposeYAML)
	first := push("built-1")
	taggedV1 := moveTag(t, "1")
	deploy(first, false)
	builtV1 := running("built")
	second := push("built-2")
	taggedV2 := moveTag(t, "2")
	deploy(second, false)
	builtV2 := running("built")
	if running("tagged") != taggedV2 || builtV2 == builtV1 {
		t.Fatal("the second deploy should run new images")
	}

	previous := releases().Previous()
	if previous == nil {
		t.Fatalf("releases = %+v", releases())
	}
	env.deployHandler(ctx, planner.RepoEvent{
		Source: planner.TriggerRollback, RepoName: "app-repo", Branch: "main", CommitSha: previous.CommitSha,
		ForcedTargets: planner.AllTargets(env.configWith), Redeploy: true, Release: previous,
	})
	if run := waitDeploy(t, env.store, "app", "h1", first, time.Minute); run.Status != state.StatusSuccess {
		t.Fatalf("rollback: %s", run.Error)
	}
	if running("tagged") != taggedV1 || running("built") != builtV1 {
		t.Errorf("rollback runs %s and %s, want %s and %s", running("tagged"), running("built"), taggedV1, builtV1)
	}
	if got := releases(); got.Current != previous.ID || got.Hold == nil {
		t.Errorf("releases after the rollback = %+v", got)
	}

	third := push("built-3")
	taggedV3 := moveTag(t, "3")
	deploy(third, true)
	if running("tagged") != taggedV3 {
		t.Error("a manual deploy after a rollback should run the newest image")
	}
	if got := releases(); len(got.Releases) != 2 || got.Previous().ID != previous.ID || len(got.Unused) != 0 {
		t.Errorf("releases after the third deploy = %+v", got)
	}
	if imageExists(taggedV2) || imageExists(builtV2) {
		t.Error("the images of the release that was rolled back from should be removed")
	}
	if !imageExists(taggedV1) || !imageExists(builtV1) {
		t.Error("the images of the previous release should stay")
	}

	env.current.Store(env.configWithout)
	engine.ReconcileRemovals(ctx, env.configWith, env.configWithout, env.bootstrapConfig, env.store, env.dialer, env.runner, env.getConfig, slog.Default())
	left := slices.DeleteFunc([]string{taggedV1, builtV1, taggedV3}, func(id string) bool { return !imageExists(id) })
	if len(left) != 0 || !imageExists("busybox:latest") {
		t.Errorf("images left after teardown: %v", left)
	}
	if got := releases(); len(got.Releases) != 0 {
		t.Errorf("releases after teardown = %+v", got)
	}
}

// An image that another container or name uses stays on the host.
func TestRemoveImageKeepsSharedImagesIntegration(t *testing.T) {
	env := setupIntegration(t)
	id := moveTag(t, "shared")
	docker(t, "", "tag", releaseTestImage, releaseTestImage+":other")
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "--force", id).Run() })
	if err := env.store.UpdateReleases("app", "h1", func(target *state.TargetReleases) {
		target.AddUnused(state.ReleaseImage{Service: "old", ID: id, Reference: releaseTestImage + ":latest"})
	}); err != nil {
		t.Fatal(err)
	}
	container := docker(t, "", "create", releaseTestImage, "true")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", container).Run() })

	deploy := func() *state.TargetReleases {
		t.Helper()
		sha := commitFile(t, env.bareURL, "marker", time.Now().String())
		env.deployHandler(context.Background(), planner.RepoEvent{Source: planner.TriggerWebhook, RepoName: "app-repo", Branch: "main", CommitSha: sha})
		if run := waitDeploy(t, env.store, "app", "h1", sha, time.Minute); run.Status != state.StatusSuccess {
			t.Fatalf("deploy: %s", run.Error)
		}
		target, _ := env.store.GetReleases("app", "h1")
		return target
	}
	docker(t, "", "rmi", releaseTestImage+":other")
	if target := deploy(); !imageExists(id) || len(target.Unused) != 1 {
		t.Errorf("an image a stopped container uses should stay and be retried, unused = %+v", target.Unused)
	}
	docker(t, "", "rm", container)
	docker(t, "", "tag", releaseTestImage, releaseTestImage+":other")
	if target := deploy(); !imageExists(id) || len(target.Unused) != 0 {
		t.Errorf("an image with another name should stay, unused = %+v", target.Unused)
	}
}
