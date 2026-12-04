package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/ssh"
)

// Answers commands per host address, recording what ran.
type fakeDialer struct {
	mutex    sync.Mutex
	dialErr  map[string]error
	run      func(address, command string) (string, string, error)
	dials    []ssh.DialConfig
	commands []string
	// Deadline of each dial context, zero when it has none.
	deadlines []time.Time
}

func (dialer *fakeDialer) Dial(ctx context.Context, dialConfig ssh.DialConfig) (ssh.Connection, error) {
	dialer.mutex.Lock()
	defer dialer.mutex.Unlock()
	dialer.dials = append(dialer.dials, dialConfig)
	deadline, _ := ctx.Deadline()
	dialer.deadlines = append(dialer.deadlines, deadline)
	if err := dialer.dialErr[dialConfig.Address]; err != nil {
		return nil, err
	}
	return &fakeConn{dialer: dialer, address: dialConfig.Address}, nil
}

type fakeConn struct {
	dialer  *fakeDialer
	address string
}

func (conn *fakeConn) Run(_ context.Context, command string) (string, string, error) {
	conn.dialer.mutex.Lock()
	conn.dialer.commands = append(conn.dialer.commands, conn.address+": "+command)
	conn.dialer.mutex.Unlock()
	if conn.dialer.run == nil {
		return "", "", nil
	}
	return conn.dialer.run(conn.address, command)
}
func (conn *fakeConn) Upload(context.Context, string, string) error { return nil }
func (conn *fakeConn) Close() error                                 { return nil }

func hostsService(deployConfig *config.Config, dialer ssh.Dialer) *Service {
	return New(Config{
		Env:       &bootstrap.Config{SSHUser: "deploy", SSHPort: 22, SSHPrivateKeyFile: "/key", SSHKnownHosts: "/kh", SSHHostKeyPolicy: "strict"},
		GetConfig: func() *config.Config { return deployConfig },
		Dialer:    dialer,
		Logger:    quietLogger(),
	})
}

func TestContainers_GroupsProjectsPerHost(t *testing.T) {
	deployConfig := &config.Config{
		Hosts: []config.Host{
			{Name: "vm-1", Address: "10.0.0.1", DeployDir: "/srv", Port: 2222},
			{Name: "vm-2", Address: "10.0.0.2", DeployDir: "/opt", User: "ops"},
			{Name: "idle", Address: "10.0.0.3", DeployDir: "/srv"},
		},
		Projects: []config.Project{
			{Name: "api", DeploySubdir: "api", ComposeFiles: []string{"compose.yml"}, Targets: []string{"vm-1", "vm-2", "unknown"}},
			{Name: "web", DeploySubdir: "www", ComposeFiles: []string{"compose.yml"}, Targets: []string{"vm-1"}},
		},
	}
	dialer := &fakeDialer{
		dialErr: map[string]error{"10.0.0.2": errors.New("connection refused")},
		run: func(_, command string) (string, string, error) {
			if strings.Contains(command, "'web'") {
				return "", "no such project", errors.New("exit status 1")
			}
			return `{"Service":"app","State":"running","Status":"Up 2 minutes","Health":"healthy"}`, "", nil
		},
	}

	hosts := hostsService(deployConfig, dialer).Containers(context.Background())

	if len(hosts) != 2 || hosts[0].Host != "vm-1" || hosts[1].Host != "vm-2" {
		t.Fatalf("hosts = %+v, want vm-1 then vm-2 (idle host and unknown target skipped)", hosts)
	}
	vm1 := hosts[0]
	if vm1.Err != nil || len(vm1.Projects) != 2 {
		t.Fatalf("vm-1 = %+v", vm1)
	}
	if api := vm1.Projects[0]; api.Project != "api" || api.Err != nil || len(api.Services) != 1 || api.Services[0].Health != "healthy" {
		t.Errorf("api on vm-1 = %+v", api)
	}
	if web := vm1.Projects[1]; web.Project != "web" || web.Err == nil || web.Services != nil {
		t.Errorf("web on vm-1 should carry its ps error, got %+v", web)
	}
	if vm2 := hosts[1]; vm2.Err == nil || !strings.HasPrefix(vm2.Err.Error(), "SSH dial: ") || vm2.Projects != nil {
		t.Errorf("vm-2 = %+v, want dial error", vm2)
	}

	var sawWebDir bool
	for _, command := range dialer.commands {
		if strings.HasPrefix(command, "10.0.0.1: cd '/srv/www' && docker compose --project-name 'web'") {
			sawWebDir = true
		}
	}
	if !sawWebDir {
		t.Errorf("web must run in its deploy_subdir, commands: %q", dialer.commands)
	}
	for _, dial := range dialer.dials {
		switch dial.Address {
		case "10.0.0.1":
			if dial.Port != 2222 || dial.User != "deploy" {
				t.Errorf("vm-1 dial = %+v", dial)
			}
		case "10.0.0.2":
			if dial.Port != 22 || dial.User != "ops" {
				t.Errorf("vm-2 dial = %+v", dial)
			}
		}
		if dial.PrivateKeyFile != "/key" || dial.KnownHostsFile != "/kh" || dial.HostKeyPolicy != "strict" {
			t.Errorf("dial lost daemon SSH settings: %+v", dial)
		}
	}
}

func TestProbe_ReportsEachHost(t *testing.T) {
	deployConfig := &config.Config{Hosts: []config.Host{
		{Name: "ok", Address: "10.0.0.1"},
		{Name: "down", Address: "10.0.0.2"},
		{Name: "broken", Address: "10.0.0.3"},
	}}
	dialer := &fakeDialer{
		dialErr: map[string]error{"10.0.0.2": errors.New("timeout")},
		run: func(address, command string) (string, string, error) {
			if address == "10.0.0.3" {
				return "", "", errors.New("exit status 127")
			}
			return strings.TrimPrefix(command, "echo ") + "\n", "", nil
		},
	}

	probes := hostsService(deployConfig, dialer).Probe(context.Background())

	if len(probes) != 3 {
		t.Fatalf("probes = %+v", probes)
	}
	if probes[0].Host != "ok" || probes[0].Address != "10.0.0.1" || probes[0].Err != nil {
		t.Errorf("ok = %+v", probes[0])
	}
	if probes[1].Err == nil || probes[2].Err == nil {
		t.Errorf("down/broken should fail: %+v %+v", probes[1], probes[2])
	}
}

func TestOpenRunLog(t *testing.T) {
	runsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runsDir, "1700000000-abcdef12.log"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	service := New(Config{RunsDir: runsDir})

	logFile, err := service.OpenRunLog("1700000000-abcdef12")
	if err != nil {
		t.Fatalf("OpenRunLog: %v", err)
	}
	data, _ := io.ReadAll(logFile)
	_ = logFile.Close()
	if string(data) != "hello\n" {
		t.Errorf("log = %q", data)
	}

	if _, err := service.OpenRunLog("1700000000-00000000"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing log err = %v, want fs.ErrNotExist", err)
	}
	for _, id := range []string{"../secrets", "1-abc/../../x", "", "1700000000-ABCDEF12"} {
		if _, err := service.OpenRunLog(id); !errors.Is(err, runlog.ErrInvalidRunID) {
			t.Errorf("OpenRunLog(%q) err = %v, want ErrInvalidRunID", id, err)
		}
	}
}
