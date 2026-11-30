package engine_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/ssh"
)

type recordingDialer struct {
	mutex    sync.Mutex
	commands []string
	dials    int
}

func (dialer *recordingDialer) Dial(context.Context, ssh.DialConfig) (ssh.Connection, error) {
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	dialer.dials++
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
				&bootstrap.Config{}, store, dialer, startTestRunner(t), staticConfig(newConfig), slog.Default())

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
		&bootstrap.Config{}, store, dialer, startTestRunner(t), staticConfig(newConfig), slog.Default())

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
		&bootstrap.Config{}, store, dialer, startTestRunner(t), staticConfig(newConfig), slog.Default())

	_, commands := dialer.snapshot()
	if len(commands) != 2 {
		t.Fatalf("commands = %q, want compose down then rm", commands)
	}
	if !strings.Contains(commands[0], "down --remove-orphans") {
		t.Errorf("first command = %q, want compose down", commands[0])
	}
	if commands[1] != "rm -rf '/srv/apps/app'" {
		t.Errorf("rm command = %q", commands[1])
	}
}
