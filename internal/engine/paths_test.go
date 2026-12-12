package engine_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/ssh"
	"github.com/jancernik/deeplo/internal/state"
)

type recordingDialer struct {
	mutex     sync.Mutex
	commands  []string
	dials     int
	addresses []string
}

func (dialer *recordingDialer) Dial(_ context.Context, dialConfig ssh.DialConfig) (ssh.Connection, error) {
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	dialer.dials++
	dialer.addresses = append(dialer.addresses, dialConfig.Address)
	return &recordingConn{dialer: dialer}, nil
}

func (dialer *recordingDialer) snapshot() (int, []string) {
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	return dialer.dials, slices.Clone(dialer.commands)
}

type recordingConn struct{ dialer *recordingDialer }

func (conn *recordingConn) Run(_ context.Context, command string) (string, string, error) {
	conn.dialer.mutex.Lock()
	defer conn.dialer.mutex.Unlock()
	conn.dialer.commands = append(conn.dialer.commands, command)
	return "", "", nil
}
func (conn *recordingConn) Upload(context.Context, string, string) error { return nil }
func (conn *recordingConn) Close() error                                 { return nil }

// An applied config saved before path validation can hold a deploy_subdir
// that resolves to deploy_dir itself or outside it. Removing that project must
// not rm -rf the shared directory.
func TestReconcileRemovals_RefusesUnsafeOldRemoteDir(t *testing.T) {
	for _, subdir := range []string{".", "..", "../other", "a/../.."} {
		t.Run(subdir, func(t *testing.T) {
			oldConfig := &config.Config{
				Hosts:    []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv/apps"}},
				Projects: []config.Project{{Name: "app", DeploySubdir: subdir, Targets: []string{"h1"}}},
			}
			newConfig := &config.Config{Hosts: oldConfig.Hosts}

			dialer := &recordingDialer{}
			store := makeTestStore(t)
			seedReconcileDeployment(t, store, "app", "h1")

			engine.ReconcileRemovals(context.Background(), oldConfig, newConfig,
				&bootstrap.Config{DataPath: t.TempDir()}, store, dialer, startTestRunner(t), staticConfig(newConfig), slog.Default())

			if dials, commands := dialer.snapshot(); dials != 0 || len(commands) != 0 {
				t.Fatalf("unsafe teardown reached the host: dials=%d commands=%q", dials, commands)
			}
			if latest, _ := store.GetLatestDeployment("app", "h1"); latest == nil {
				t.Error("deployment state must be kept when the teardown is refused")
			}
		})
	}
}

// Renaming deploy_subdir away from an unsafe value tears down the old path,
// so the guard must still apply on a rename.
func TestReconcileRemovals_RenameFromUnsafeSubdirIsRefused(t *testing.T) {
	hosts := []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv/apps"}}
	oldConfig := &config.Config{Hosts: hosts, Projects: []config.Project{{Name: "app", DeploySubdir: ".", Targets: []string{"h1"}}}}
	newConfig := &config.Config{Hosts: hosts, Projects: []config.Project{{Name: "app", DeploySubdir: "app", Targets: []string{"h1"}}}}

	dialer := &recordingDialer{}
	store := makeTestStore(t)
	seedReconcileDeployment(t, store, "app", "h1")

	engine.ReconcileRemovals(context.Background(), oldConfig, newConfig,
		&bootstrap.Config{DataPath: t.TempDir()}, store, dialer, startTestRunner(t), staticConfig(newConfig), slog.Default())

	if dials, _ := dialer.snapshot(); dials != 0 {
		t.Fatalf("expected no teardown of /srv/apps, got %d dials", dials)
	}
}

func TestReconcileRemovals_SafeTeardownRemovesOnlyProjectDir(t *testing.T) {
	oldConfig := &config.Config{
		Hosts:    []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv/apps/"}},
		Projects: []config.Project{{Name: "app", Targets: []string{"h1"}}},
	}
	newConfig := &config.Config{Hosts: oldConfig.Hosts}

	dialer := &recordingDialer{}
	store := makeTestStore(t)
	seedReconcileDeployment(t, store, "app", "h1")

	engine.ReconcileRemovals(context.Background(), oldConfig, newConfig,
		&bootstrap.Config{DataPath: t.TempDir()}, store, dialer, startTestRunner(t), staticConfig(newConfig), slog.Default())

	_, commands := dialer.snapshot()
	if len(commands) != 4 {
		t.Fatalf("commands = %q, want compose down then rm", commands)
	}
	if !strings.Contains(commands[0], "down --remove-orphans") {
		t.Errorf("first command = %q, want compose down", commands[0])
	}
	if want := []string{"rm -rf '/srv/apps/app'", "rm -rf '/srv/apps/app.staging'", "rm -rf '/srv/apps/app.old'"}; !slices.Equal(commands[1:], want) {
		t.Errorf("rm commands = %q, want %q", commands[1:], want)
	}
}

func teardownRuns(t *testing.T, store *state.FileStore) []*state.Deployment {
	t.Helper()
	runs, err := store.ListDeployments("app", "h1", 0)
	if err != nil {
		t.Fatal(err)
	}
	var teardowns []*state.Deployment
	for _, run := range runs {
		if run.Kind == state.KindTeardown {
			teardowns = append(teardowns, run)
		}
	}
	return teardowns
}

func TestReconcileRemovals_RecordsTeardownRun(t *testing.T) {
	oldConfig := &config.Config{
		Hosts:    []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv/apps"}},
		Projects: []config.Project{{Name: "app", Targets: []string{"h1"}}},
	}
	newConfig := &config.Config{Hosts: oldConfig.Hosts}
	env := &bootstrap.Config{DataPath: t.TempDir()}
	store := makeTestStore(t)
	seedReconcileDeployment(t, store, "app", "h1")

	engine.ReconcileRemovals(context.Background(), oldConfig, newConfig,
		env, store, &recordingDialer{}, startTestRunner(t), staticConfig(newConfig), slog.Default())

	teardowns := teardownRuns(t, store)
	if len(teardowns) != 1 {
		t.Fatalf("teardown runs = %+v", teardowns)
	}
	run := teardowns[0]
	if run.Status != state.StatusSuccess || run.TriggerSource != "removal" || run.StartedAt.IsZero() || run.CompletedAt == nil {
		t.Errorf("teardown run = %+v", run)
	}
	if latest, _ := store.GetLatestDeployment("app", "h1"); latest != nil {
		t.Errorf("genuine removal should clear the latest deployment, got %+v", latest)
	}
	log, err := os.ReadFile(filepath.Join(env.DataPath, "runs", run.ID+".log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Kind:     teardown", "Removing /srv/apps/app", "Removed in"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("log missing %q:\n%s", want, log)
		}
	}
}

func TestReconcileRemovals_RefusedTeardownIsRecordedAsFailed(t *testing.T) {
	oldConfig := &config.Config{
		Hosts:    []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv/apps"}},
		Projects: []config.Project{{Name: "app", DeploySubdir: ".", Targets: []string{"h1"}}},
	}
	newConfig := &config.Config{Hosts: oldConfig.Hosts}
	store := makeTestStore(t)
	seedReconcileDeployment(t, store, "app", "h1")

	engine.ReconcileRemovals(context.Background(), oldConfig, newConfig,
		&bootstrap.Config{DataPath: t.TempDir()}, store, &recordingDialer{}, startTestRunner(t), staticConfig(newConfig), slog.Default())

	teardowns := teardownRuns(t, store)
	if len(teardowns) != 1 || teardowns[0].Status != state.StatusFailed || !strings.HasPrefix(teardowns[0].Error, "refusing teardown:") {
		t.Fatalf("teardown runs = %+v", teardowns)
	}
}

// A deploy_subdir rename tears down the old directory but keeps the target,
// so its latest deployment must stay the deploy, not the teardown.
func TestReconcileRemovals_RenameTeardownKeepsLatestDeploy(t *testing.T) {
	hosts := []config.Host{{Name: "h1", Address: "10.0.0.1", DeployDir: "/srv/apps"}}
	oldConfig := &config.Config{Hosts: hosts, Projects: []config.Project{{Name: "app", DeploySubdir: "old", Targets: []string{"h1"}}}}
	newConfig := &config.Config{Hosts: hosts, Projects: []config.Project{{Name: "app", DeploySubdir: "new", Targets: []string{"h1"}}}}
	store := makeTestStore(t)
	seedReconcileDeployment(t, store, "app", "h1")

	engine.ReconcileRemovals(context.Background(), oldConfig, newConfig,
		&bootstrap.Config{DataPath: t.TempDir()}, store, &recordingDialer{}, startTestRunner(t), staticConfig(newConfig), slog.Default())

	if len(teardownRuns(t, store)) != 1 {
		t.Fatal("expected one teardown run")
	}
	latest, _ := store.GetLatestDeployment("app", "h1")
	if latest == nil || latest.ID != "app-h1" {
		t.Errorf("latest = %+v, want the seeded deploy", latest)
	}
}
