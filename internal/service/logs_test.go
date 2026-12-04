package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
)

func logsConfig() *config.Config {
	return &config.Config{
		Hosts: []config.Host{
			{Name: "vm-1", Address: "10.0.0.1", DeployDir: "/srv"},
			{Name: "vm-2", Address: "10.0.0.2", DeployDir: "/srv"},
		},
		Projects: []config.Project{
			{Name: "web", DeploySubdir: "www", ComposeFiles: []string{"compose.yml"}, Targets: []string{"vm-1"}},
			{Name: "api", DeploySubdir: "api", ComposeFiles: []string{"compose.yml"}, Targets: []string{"vm-1", "vm-2"}},
			{Name: "idle", DeploySubdir: "idle", ComposeFiles: []string{"compose.yml"}},
			{Name: "lost", DeploySubdir: "lost", ComposeFiles: []string{"compose.yml"}, Targets: []string{"gone"}},
		},
	}
}

func TestLogs_RunsComposeLogsOnTheTarget(t *testing.T) {
	dialer := &fakeDialer{run: func(_, _ string) (string, string, error) { return "web-1  | ready\n", "", nil }}
	var output strings.Builder
	err := hostsService(logsConfig(), dialer).Logs(context.Background(),
		LogsRequest{Project: "web", Services: []string{"app"}, Tail: "50", Follow: true}, &output)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if output.String() != "web-1  | ready\n" {
		t.Errorf("output = %q", output.String())
	}
	if len(dialer.deadlines) != 1 || dialer.deadlines[0].IsZero() || time.Until(dialer.deadlines[0]) > logsDialTimeout {
		t.Errorf("the dial must be bounded by logsDialTimeout, deadlines = %v", dialer.deadlines)
	}
	want := "10.0.0.1: cd '/srv/www' && docker compose --project-name 'web' -f 'compose.yml' logs --no-color --tail '50' --follow -- 'app'"
	if len(dialer.commands) != 1 || dialer.commands[0] != want {
		t.Errorf("commands = %q, want %q", dialer.commands, want)
	}

	dialer.commands = nil
	if err := hostsService(logsConfig(), dialer).Logs(context.Background(), LogsRequest{Project: "api", Host: "vm-2", Tail: "all"}, &output); err != nil {
		t.Fatalf("Logs on a chosen host: %v", err)
	}
	if len(dialer.commands) != 1 || !strings.HasPrefix(dialer.commands[0], "10.0.0.2: cd '/srv/api' ") {
		t.Errorf("commands = %q", dialer.commands)
	}
}

func TestLogs_RejectsInvalidRequests(t *testing.T) {
	for _, tc := range []struct {
		request LogsRequest
		message string
	}{
		{LogsRequest{Project: "nope"}, `project "nope" not found`},
		{LogsRequest{Project: "api"}, `project "api" runs on several hosts (vm-1, vm-2), choose one`},
		{LogsRequest{Project: "idle"}, `project "idle" has no configured targets`},
		{LogsRequest{Project: "web", Host: "vm-2"}, `host "vm-2" is not a target of project "web"`},
		{LogsRequest{Project: "lost"}, `host "gone" not found`},
		{LogsRequest{Project: "web", Tail: "-1"}, `tail must be "all" or a number of lines`},
		{LogsRequest{Project: "web", Tail: "ten"}, `tail must be "all" or a number of lines`},
		{LogsRequest{Project: "web", Services: []string{"--follow"}}, `invalid service name "--follow"`},
		{LogsRequest{Project: "web", Services: []string{"a b"}}, `invalid service name "a b"`},
	} {
		dialer := &fakeDialer{}
		err := hostsService(logsConfig(), dialer).Logs(context.Background(), tc.request, &strings.Builder{})
		var requestErr *RequestError
		if !errors.As(err, &requestErr) || err.Error() != tc.message {
			t.Errorf("%+v: err = %v, want request error %q", tc.request, err, tc.message)
		}
		if len(dialer.dials) != 0 {
			t.Errorf("%+v: invalid request dialed the host", tc.request)
		}
	}
}

func TestLogs_ReportsHostFailures(t *testing.T) {
	dialer := &fakeDialer{dialErr: map[string]error{"10.0.0.1": errors.New("connection refused")}}
	err := hostsService(logsConfig(), dialer).Logs(context.Background(), LogsRequest{Project: "web"}, &strings.Builder{})
	var requestErr *RequestError
	if err == nil || errors.As(err, &requestErr) || err.Error() != "SSH dial vm-1: connection refused" {
		t.Errorf("dial failure: %v", err)
	}

	dialer = &fakeDialer{run: func(_, _ string) (string, string, error) {
		return "", "no such service: wbe", errors.New("exit status 1")
	}}
	var output strings.Builder
	err = hostsService(logsConfig(), dialer).Logs(context.Background(), LogsRequest{Project: "web", Services: []string{"wbe"}}, &output)
	if err == nil || errors.As(err, &requestErr) || output.String() != "no such service: wbe" {
		t.Errorf("compose failure: %v, output %q", err, output.String())
	}
}
