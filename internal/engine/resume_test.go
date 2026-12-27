package engine_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/mirror"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/state"
)

func resumeTestConfig() *config.Config {
	return &config.Config{
		Hosts: []config.Host{
			{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv"},
			{Name: "h2", Address: "10.0.0.2", DeployDir: "/srv"},
		},
		Repos:    []config.RepoConfig{{Name: "myrepo", Branch: "main"}},
		Projects: []config.Project{{Name: "app", Repo: "myrepo", Targets: []string{"h1", "h2"}, RepoSubdir: "app", DeploySubdir: "app"}},
	}
}

type stubDiffer struct {
	files         []string
	commitMissing bool // HasCommit returns false until EnsureCommit fetches
	fetched       bool
	notAncestor   bool
	diffErr       error
	ensureErr     error
	ensureCalls   int
	head          string
}

func (stub *stubDiffer) HasCommit(context.Context, string) bool {
	return !stub.commitMissing || stub.fetched
}

func (stub *stubDiffer) EnsureCommit(context.Context, string) error {
	stub.ensureCalls++
	if stub.ensureErr != nil {
		return stub.ensureErr
	}
	stub.fetched = true
	return nil
}

func (stub *stubDiffer) LocalHead(string) (string, error) {
	return stub.head, nil
}

func (stub *stubDiffer) IsAncestor(context.Context, string, string) bool {
	return !stub.notAncestor
}

func (stub *stubDiffer) DiffFiles(context.Context, string, string) ([]string, error) {
	return stub.files, stub.diffErr
}

var errStub = errors.New("stub diff failure")

// resolver returns a resume mirror-resolver that reports head and the given mirror
// (nil for "no local mirror") for every repo.
func resolver(head string, repo engine.MirrorRepo) func(string, string) (engine.MirrorRepo, string, bool) {
	return func(string, string) (engine.MirrorRepo, string, bool) { return repo, head, true }
}

// noResolver reports no mirror and no head, forcing the repo-state fallback.
func noResolver(string, string) (engine.MirrorRepo, string, bool) { return nil, "", false }

func seedSuccess(t *testing.T, store *state.FileStore, project, host, sha string) {
	t.Helper()
	now := time.Now().UTC()
	if err := store.SaveDeployment(&state.Deployment{
		ID: project + "-" + host + "-" + sha, Project: project, Host: host,
		CommitSha: sha, Status: state.StatusSuccess, StartedAt: now, CompletedAt: &now,
	}); err != nil {
		t.Fatalf("seed deployment: %v", err)
	}
}

func seedFailed(t *testing.T, store *state.FileStore, project, host, sha string) {
	t.Helper()
	now := time.Now().UTC()
	if err := store.SaveDeployment(&state.Deployment{
		ID: project + "-" + host + "-" + sha, Project: project, Host: host,
		CommitSha: sha, Status: state.StatusFailed, StartedAt: now, CompletedAt: &now,
	}); err != nil {
		t.Fatalf("seed failed deployment: %v", err)
	}
}

func collectForced(events []planner.RepoEvent) map[string]bool {
	hosts := map[string]bool{}
	for _, ev := range events {
		for _, target := range ev.ForcedTargets {
			hosts[target.Host.Name] = true
		}
	}
	return hosts
}

// Only targets not already deployed at the desired commit are resumed: here h1
// succeeded at the mirror head and must be skipped, while h2 (no record) is
// dispatched. This is the dropped-on-shutdown recovery case.
func TestResume_DeploysOnlyIncompleteTargets(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", "headsha")

	var events []planner.RepoEvent
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("headsha", nil),
		func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

	hosts := collectForced(events)
	if hosts["h1"] {
		t.Error("h1 already deployed at head; should not be resumed")
	}
	if !hosts["h2"] {
		t.Error("h2 has no deployment at head; should be resumed")
	}
	for _, ev := range events {
		if ev.Source != planner.TriggerResume {
			t.Errorf("source = %q, want resume", ev.Source)
		}
		if ev.Redeploy {
			t.Error("resume events must not set Redeploy (stay idempotent)")
		}
		if ev.CommitSha != "headsha" {
			t.Errorf("sha = %q, want headsha", ev.CommitSha)
		}
	}
}

// A target behind head is resumed when the intervening commits touched its watched paths.
func TestResume_RedeploysTargetBehindHead_WhenTouched(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", "oldsha")
	seedSuccess(t, store, "app", "h2", "oldsha")

	differ := &stubDiffer{files: []string{"app/docker-compose.yml"}}

	var events []planner.RepoEvent
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("newsha", differ),
		func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

	hosts := collectForced(events)
	if !hosts["h1"] || !hosts["h2"] {
		t.Errorf("both targets were touched between oldsha..newsha and should be resumed, got %v", hosts)
	}
}

// A target behind head whose watched paths were untouched is left alone (the whole-fleet-redeploy guard).
func TestResume_SkipsTargetBehindHead_WhenUntouched(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", "oldsha")
	seedSuccess(t, store, "app", "h2", "oldsha")

	differ := &stubDiffer{files: []string{"other-project/config.yml"}}

	dispatched := 0
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("newsha", differ),
		func(_ context.Context, _ planner.RepoEvent) { dispatched++ }, slog.Default())

	if dispatched != 0 {
		t.Errorf("no target was touched between oldsha..newsha; expected no dispatch, got %d", dispatched)
	}
}

// Regression: a commit that exactly reverts the one before it leaves the baseline
// and head trees identical, so the diff is empty. An empty diff proves the target
// is untouched; it must not be confused with an unknown diff, which redeploys
// everything.
func TestResume_SkipsTarget_WhenDiffIsEmpty(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", "oldsha")
	seedSuccess(t, store, "app", "h2", "oldsha")

	differ := &stubDiffer{files: nil} // identical trees: git diff reports no files

	dispatched := 0
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("newsha", differ),
		func(_ context.Context, _ planner.RepoEvent) { dispatched++ }, slog.Default())

	if dispatched != 0 {
		t.Errorf("baseline and head trees are identical; expected no dispatch, got %d", dispatched)
	}
}

// Within one repo, only the project whose watched paths changed is resumed; a
// sibling project left untouched by the same commit range is skipped. This is the
// per-project granularity the fix exists for.
func TestResume_ResumesOnlyTheTouchedProject(t *testing.T) {
	deployConfig := &config.Config{
		Hosts: []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv"}},
		Repos: []config.RepoConfig{{Name: "myrepo", Branch: "main"}},
		Projects: []config.Project{
			{Name: "web", Repo: "myrepo", Targets: []string{"h1"}, RepoSubdir: "web", DeploySubdir: "web"},
			{Name: "api", Repo: "myrepo", Targets: []string{"h1"}, RepoSubdir: "api", DeploySubdir: "api"},
		},
	}
	store := makeTestStore(t)
	seedSuccess(t, store, "web", "h1", "oldsha")
	seedSuccess(t, store, "api", "h1", "oldsha")

	// The commit range touched only the web project's subtree.
	differ := &stubDiffer{files: []string{"web/compose.yaml"}}

	var events []planner.RepoEvent
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("newsha", differ),
		func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

	projects := map[string]bool{}
	for _, ev := range events {
		for _, target := range ev.ForcedTargets {
			projects[target.Project.Name] = true
		}
	}
	if !projects["web"] {
		t.Error("web was touched between oldsha..newsha and should be resumed")
	}
	if projects["api"] {
		t.Error("api was not touched; should not be resumed")
	}
}

// A failed target is retried even when the diff would not match it.
func TestResume_RetriesFailedTargetEvenWhenUntouched(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedFailed(t, store, "app", "h1", "oldsha")
	seedFailed(t, store, "app", "h2", "oldsha")

	differ := &stubDiffer{files: []string{"other-project/config.yml"}}

	var events []planner.RepoEvent
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("newsha", differ),
		func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

	hosts := collectForced(events)
	if !hosts["h1"] || !hosts["h2"] {
		t.Errorf("failed targets should be retried regardless of diff, got %v", hosts)
	}
}

// Regression: after a rebase or force-push, a target's last-deployed commit is no
// longer an ancestor of head. Resume must still diff the two trees (git diff needs
// no ancestry) and skip a target whose files are unchanged, rather than treating
// divergence as "redeploy everything".
func TestResume_DivergedHistory_SkipsUntouchedTarget(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", "orphansha") // deployed on a now-rewritten commit
	seedSuccess(t, store, "app", "h2", "orphansha")

	// orphansha is not an ancestor of newsha, but the tree diff touches only files
	// outside the project's watched paths.
	differ := &stubDiffer{notAncestor: true, files: []string{"config.yml"}}

	dispatched := 0
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("newsha", differ),
		func(_ context.Context, _ planner.RepoEvent) { dispatched++ }, slog.Default())

	if dispatched != 0 {
		t.Errorf("diverged history with an untouched tree must not redeploy; got %d", dispatched)
	}
}

// When the mirror can't answer, resume falls back to deploying rather than dropping the target.
func TestResume_FallsBackToUnconditionalWhenMirrorUnavailable(t *testing.T) {
	cases := map[string]func(string, string) (engine.MirrorRepo, string, bool){
		"nil mirror": resolver("newsha", nil),
		"diff error": resolver("newsha", &stubDiffer{diffErr: errStub, files: []string{"other/x"}}),
	}
	for name, resolve := range cases {
		t.Run(name, func(t *testing.T) {
			deployConfig := resumeTestConfig()
			store := makeTestStore(t)
			seedSuccess(t, store, "app", "h1", "oldsha")
			seedSuccess(t, store, "app", "h2", "oldsha")

			var events []planner.RepoEvent
			engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolve,
				func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

			hosts := collectForced(events)
			if !hosts["h1"] || !hosts["h2"] {
				t.Errorf("mirror unavailable should fall back to resuming both, got %v", hosts)
			}
		})
	}
}

// Regression: a head commit that was never deployed is absent from the mirror
// (e.g. a config-only push, or a revert whose tree equals the last deploy). Resume
// must fetch it and diff, not treat "head missing" as "redeploy everything".
func TestResume_FetchesMissingHeadBeforeDiffing(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", "oldsha")
	seedSuccess(t, store, "app", "h2", "oldsha")

	// Head is not in the mirror yet; once fetched, the diff touches nothing the
	// project watches.
	differ := &stubDiffer{commitMissing: true, files: []string{"other-project/config.yml"}}

	dispatched := 0
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("newsha", differ),
		func(_ context.Context, _ planner.RepoEvent) { dispatched++ }, slog.Default())

	if differ.ensureCalls == 0 {
		t.Error("resume must fetch the missing head commit before diffing")
	}
	if dispatched != 0 {
		t.Errorf("head was fetched and the diff touched nothing; expected no dispatch, got %d", dispatched)
	}
}

// When every target is already at the desired commit, nothing is dispatched.
func TestResume_NothingWhenAllUpToDate(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", "headsha")
	seedSuccess(t, store, "app", "h2", "headsha")

	dispatched := 0
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, resolver("headsha", nil),
		func(_ context.Context, _ planner.RepoEvent) { dispatched++ }, slog.Default())

	if dispatched != 0 {
		t.Errorf("expected no dispatch when all targets up to date, got %d", dispatched)
	}
}

// With no mirror available, the desired commit falls back to the repo's last
// deployed commit recorded in the store.
func TestResume_FallsBackToRepoState(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)
	seedRepoState(t, store, "myrepo", "main", "statesha")
	seedSuccess(t, store, "app", "h1", "statesha") // h1 up to date at the fallback sha

	var events []planner.RepoEvent
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, noResolver,
		func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

	hosts := collectForced(events)
	if hosts["h1"] {
		t.Error("h1 already at fallback sha; should not be resumed")
	}
	if !hosts["h2"] {
		t.Error("h2 should be resumed at the fallback sha")
	}
	for _, ev := range events {
		if ev.CommitSha != "statesha" {
			t.Errorf("sha = %q, want statesha (repo-state fallback)", ev.CommitSha)
		}
	}
}

// A repo with neither a mirror head nor recorded state is skipped - its first
// deploy comes from a push or poll, not a resume.
func TestResume_SkipsRepoWithNoKnownCommit(t *testing.T) {
	deployConfig := resumeTestConfig()
	store := makeTestStore(t)

	dispatched := 0
	engine.ResumeIncompleteDeploys(context.Background(), deployConfig, store, noResolver,
		func(_ context.Context, _ planner.RepoEvent) { dispatched++ }, slog.Default())

	if dispatched != 0 {
		t.Errorf("expected no dispatch for a repo with no known commit, got %d", dispatched)
	}
}

// A webhook records a pushed commit before its deploy fetches it. When the daemon stops
// in between, resume deploys the pushed commit, or the branch's new head after a force push.
// The recorded commit stays the same, so a second resume must leave the targets alone.
func TestResume_RealGit_PushedCommitMissingFromMirror(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	cases := []struct {
		name       string
		forcePush  bool
		remoteGone bool
	}{
		{name: "fetched"},
		{name: "dropped by a force push", forcePush: true},
		{name: "remote unreachable", remoteGone: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := context.Background()
			base := t.TempDir()
			remote, work, dataPath := filepath.Join(base, "remote.git"), filepath.Join(base, "work"), filepath.Join(base, "data")
			git := func(args ...string) string {
				t.Helper()
				args = append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "-C", work}, args...)
				out, err := exec.Command("git", args...).CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			push := func(content string) string {
				t.Helper()
				if err := os.WriteFile(filepath.Join(work, "app", "compose.yml"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				git("add", "-A")
				git("commit", "-qm", content)
				git("push", "-q", "--force", remote, "HEAD:main")
				return git("rev-parse", "HEAD")
			}
			if err := os.MkdirAll(filepath.Join(work, "app"), 0o755); err != nil {
				t.Fatal(err)
			}
			git("init", "-q")
			git("init", "-q", "--bare", remote)

			deployed := push("v1")
			if _, err := mirror.Open(ctx, remote, dataPath, nil, slog.Default()); err != nil {
				t.Fatal(err)
			}
			pushed := push("v2")
			want := pushed
			if testCase.forcePush {
				git("reset", "-q", "--hard", deployed)
				want = push("v3")
				git("--git-dir", remote, "reflog", "expire", "--expire=now", "--all")
				git("--git-dir", remote, "gc", "-q", "--prune=now")
			}
			if testCase.remoteGone {
				if err := os.RemoveAll(remote); err != nil {
					t.Fatal(err)
				}
			}

			deployConfig := resumeTestConfig()
			deployConfig.Repos[0].URL = remote
			store := makeTestStore(t)
			seedRepoState(t, store, "myrepo", "main", pushed)
			seedSuccess(t, store, "app", "h1", deployed)
			seedSuccess(t, store, "app", "h2", deployed)
			resolve := func(repoURL, branch string) (engine.MirrorRepo, string, bool) {
				repo, err := mirror.Find(repoURL, dataPath, nil, slog.Default())
				if err != nil || repo == nil {
					t.Fatalf("find mirror: %v, %v", repo, err)
				}
				head, err := repo.LocalHead(branch)
				return repo, head, err == nil
			}

			resume := func() []planner.RepoEvent {
				var events []planner.RepoEvent
				engine.ResumeIncompleteDeploys(ctx, deployConfig, store, resolve,
					func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())
				return events
			}

			if events := resume(); len(events) != 1 || events[0].CommitSha != want || len(events[0].ForcedTargets) != 2 {
				t.Errorf("events = %+v, want both targets resumed at %s", events, want)
			}
			seedSuccess(t, store, "app", "h1", want)
			seedSuccess(t, store, "app", "h2", want)
			if events := resume(); len(events) != 0 {
				t.Errorf("second resume: events = %+v, want none", events)
			}
		})
	}
}

// A force push can leave the recorded commit on another branch, where the fetch finds it.
func TestResume_RecordedCommitIsOnlyOnAnotherBranch(t *testing.T) {
	store := makeTestStore(t)
	seedRepoState(t, store, "myrepo", "main", "oldsha")
	differ := &stubDiffer{commitMissing: true, head: "headsha"}

	var events []planner.RepoEvent
	engine.ResumeIncompleteDeploys(context.Background(), resumeTestConfig(), store, resolver("headsha", differ),
		func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

	if len(events) != 1 || events[0].CommitSha != "headsha" || differ.ensureCalls != 1 {
		t.Errorf("events = %+v with %d fetches, want one at headsha after a fetch", events, differ.ensureCalls)
	}
}

// The mirror can already have the recorded commit and be ahead of it.
func TestResume_MirrorAheadOfRecordedCommit(t *testing.T) {
	store := makeTestStore(t)
	seedRepoState(t, store, "myrepo", "main", "oldsha")
	differ := &stubDiffer{}

	var events []planner.RepoEvent
	engine.ResumeIncompleteDeploys(context.Background(), resumeTestConfig(), store, resolver("headsha", differ),
		func(_ context.Context, ev planner.RepoEvent) { events = append(events, ev) }, slog.Default())

	if len(events) != 1 || events[0].CommitSha != "headsha" || differ.ensureCalls != 0 {
		t.Errorf("events = %+v with %d fetches, want one at headsha without a fetch", events, differ.ensureCalls)
	}
}

func TestResume_NilStore_Noop(t *testing.T) {
	dispatched := 0
	engine.ResumeIncompleteDeploys(context.Background(), resumeTestConfig(), nil, resolver("x", nil),
		func(_ context.Context, _ planner.RepoEvent) { dispatched++ }, slog.Default())
	if dispatched != 0 {
		t.Errorf("nil store should be a no-op, got %d dispatches", dispatched)
	}
}

// End-to-end reproduction of the mass-redeploy incident through a real git
// mirror. Baseline deploy at commit A; commit B breaks a root config file the
// project does not watch; commit C reverts B exactly, so tree(A) == tree(C) and
// the per-target diff is empty. Neither head may produce a pending target — an
// empty diff must never read as "unknown, deploy everything". A commit that does
// touch the project must still deploy it.
func TestPendingTargetsForHead_RealGit_CommitRevertPair(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	ctx := context.Background()
	base := t.TempDir()
	bare := filepath.Join(base, "remote.git")
	work := filepath.Join(base, "work")

	mustGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	pushFile := func(name, content, message string) string {
		t.Helper()
		path := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		mustGit(work, "add", ".")
		mustGit(work, "commit", "-m", message)
		mustGit(work, "push", "origin", "main")
		out, err := exec.Command("git", "-C", work, "rev-parse", "HEAD").Output()
		if err != nil {
			t.Fatalf("rev-parse: %v", err)
		}
		return strings.TrimSpace(string(out))
	}

	mustGit("", "init", "--bare", "--initial-branch=main", bare)
	mustGit("", "init", "--initial-branch=main", work)
	mustGit(work, "config", "user.email", "test@example.com")
	mustGit(work, "config", "user.name", "Test")
	if err := os.MkdirAll(filepath.Join(work, "apps", "myapp"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "apps", "myapp", "compose.yaml"), []byte("services: {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mustGit(work, "remote", "add", "origin", bare)

	baseSha := pushFile("config.yml", "jenkins: http://jenkins:8080\n", "baseline")
	badSha := pushFile("config.yml", "jenkins: ${A_JENKINS_ADDRESS}\n", "break config")
	fixSha := pushFile("config.yml", "jenkins: http://jenkins:8080\n", "fix config")

	deployConfig := &config.Config{
		Hosts:    []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv"}},
		Repos:    []config.RepoConfig{{Name: "myrepo", Branch: "main", URL: bare}},
		Projects: []config.Project{{Name: "app", Repo: "myrepo", Targets: []string{"h1"}, RepoSubdir: "apps/myapp", DeploySubdir: "app"}},
	}
	targets := planner.AllTargets(deployConfig)
	store := makeTestStore(t)
	seedSuccess(t, store, "app", "h1", baseSha)

	repoMirror, err := mirror.Open(ctx, bare, t.TempDir(), nil, slog.Default())
	if err != nil {
		t.Fatalf("Open mirror: %v", err)
	}

	if pending := engine.PendingTargetsForHead(ctx, store, targets, fixSha, repoMirror, slog.Default()); len(pending) != 0 {
		t.Errorf("head=fix (tree identical to baseline): got %d pending targets, want 0", len(pending))
	}
	if pending := engine.PendingTargetsForHead(ctx, store, targets, badSha, repoMirror, slog.Default()); len(pending) != 0 {
		t.Errorf("head=bad (touched only unwatched config.yml): got %d pending targets, want 0", len(pending))
	}

	touchSha := pushFile("apps/myapp/compose.yaml", "services: {web: {}}\n", "change project")
	if err := repoMirror.EnsureCommit(ctx, touchSha); err != nil {
		t.Fatalf("EnsureCommit: %v", err)
	}
	pending := engine.PendingTargetsForHead(ctx, store, targets, touchSha, repoMirror, slog.Default())
	if len(pending) != 1 || pending[0].Project.Name != "app" {
		t.Errorf("head touching the project: got %v, want [app]", pending)
	}
}
