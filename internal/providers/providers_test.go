package providers

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/reporter"
	"github.com/jancernik/deeplo/internal/webhook"
)

// recordingHandler captures the warning messages emitted during a test.
type recordingHandler struct {
	warnings []string
}

func (handler *recordingHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (handler *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		handler.warnings = append(handler.warnings, record.Message)
	}
	return nil
}

func (handler *recordingHandler) WithAttrs(_ []slog.Attr) slog.Handler { return handler }
func (handler *recordingHandler) WithGroup(_ string) slog.Handler      { return handler }

func multiHostConfig() *config.Config {
	return &config.Config{
		Projects: []config.Project{
			{Name: "identity", Targets: []string{"vm-1", "vm-2"}},
			{Name: "nginx", Targets: []string{"vm-1"}},
		},
	}
}

func TestWarnAmbiguousReporting_WarnsForMultiHostProject(t *testing.T) {
	handler := &recordingHandler{}
	env := &bootstrap.Config{GitHubTokenFile: "/run/token", GitHubEnvironmentHost: false}

	WarnAmbiguousReporting(env, multiHostConfig(), slog.New(handler))

	if len(handler.warnings) != 1 {
		t.Fatalf("expected exactly one warning (for the multi-host project), got %d: %v",
			len(handler.warnings), handler.warnings)
	}
}

func TestWarnAmbiguousReporting_SilentWhenEnvironmentHost(t *testing.T) {
	handler := &recordingHandler{}
	env := &bootstrap.Config{GitHubTokenFile: "/run/token", GitHubEnvironmentHost: true}

	WarnAmbiguousReporting(env, multiHostConfig(), slog.New(handler))

	if len(handler.warnings) != 0 {
		t.Errorf("expected no warnings when EnvironmentHost is true, got %v", handler.warnings)
	}
}

func TestWarnAmbiguousReporting_SilentWhenReportingDisabled(t *testing.T) {
	handler := &recordingHandler{}
	env := &bootstrap.Config{GitHubTokenFile: "", GitHubEnvironmentHost: false}

	WarnAmbiguousReporting(env, multiHostConfig(), slog.New(handler))

	if len(handler.warnings) != 0 {
		t.Errorf("expected no warnings when reporting is disabled, got %v", handler.warnings)
	}
}

func repoConfig(mode config.TriggerMode) *config.Config {
	return &config.Config{Repos: []config.RepoConfig{{Name: "app", TriggerMode: mode}}}
}

// Without a webhook secret, a poll-only config needs no webhooks, so no warning.
func TestRegisterWebhooks_SilentWhenPollOnly(t *testing.T) {
	handler := &recordingHandler{}
	env := &bootstrap.Config{GitHubWebhookSecretFile: ""}
	noop := func(context.Context, webhook.PushEvent) {}

	if err := RegisterWebhooks(http.NewServeMux(), env, repoConfig(config.TriggerModePoll), context.Background(), noop, slog.New(handler)); err != nil {
		t.Fatalf("RegisterWebhooks: %v", err)
	}
	if len(handler.warnings) != 0 {
		t.Errorf("poll-only config should not warn, got %v", handler.warnings)
	}
}

// Without a webhook secret, a webhook or hybrid repo warns that deploys won't trigger.
func TestRegisterWebhooks_WarnsWhenWebhookRepoUnconfigured(t *testing.T) {
	for _, mode := range []config.TriggerMode{config.TriggerModeWebhook, config.TriggerModeHybrid} {
		handler := &recordingHandler{}
		env := &bootstrap.Config{GitHubWebhookSecretFile: ""}
		noop := func(context.Context, webhook.PushEvent) {}

		if err := RegisterWebhooks(http.NewServeMux(), env, repoConfig(mode), context.Background(), noop, slog.New(handler)); err != nil {
			t.Fatalf("RegisterWebhooks(%s): %v", mode, err)
		}
		if len(handler.warnings) != 1 {
			t.Errorf("%s repo without secret should warn once, got %v", mode, handler.warnings)
		}
	}
}

func TestWarnAmbiguousReporting_SilentForSingleHostProjects(t *testing.T) {
	handler := &recordingHandler{}
	env := &bootstrap.Config{GitHubTokenFile: "/run/token", GitHubEnvironmentHost: false}
	deployConfig := &config.Config{
		Projects: []config.Project{
			{Name: "nginx", Targets: []string{"vm-1"}},
			{Name: "adminer", Targets: []string{"vm-2"}},
		},
	}

	WarnAmbiguousReporting(env, deployConfig, slog.New(handler))

	if len(handler.warnings) != 0 {
		t.Errorf("expected no warnings for single-host projects, got %v", handler.warnings)
	}
}

func TestWarnUnreportedRepos(t *testing.T) {
	const enterpriseAPI = "https://ghe.example.com/api/v3"
	cases := []struct {
		name      string
		tokenFile string
		apiURL    string
		repoURLs  []string
		wantWarn  bool
	}{
		{name: "no repo on the host", tokenFile: "/run/token", apiURL: enterpriseAPI, repoURLs: []string{"git@github.com:acme/app.git", "git@gitlab.com:acme/api.git"}, wantWarn: true},
		{name: "no repo on github.com by default", tokenFile: "/run/token", repoURLs: []string{"git@gitlab.com:acme/api.git"}, wantWarn: true},
		{name: "one repo on the host", tokenFile: "/run/token", apiURL: enterpriseAPI, repoURLs: []string{"git@gitlab.com:acme/api.git", "git@ghe.example.com:acme/app.git"}},
		{name: "reporting disabled", apiURL: enterpriseAPI, repoURLs: []string{"git@github.com:acme/app.git"}},
		{name: "no repos", tokenFile: "/run/token"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			handler := &recordingHandler{}
			deployConfig := &config.Config{}
			for _, repoURL := range testCase.repoURLs {
				deployConfig.Repos = append(deployConfig.Repos, config.RepoConfig{URL: repoURL})
			}
			env := &bootstrap.Config{GitHubTokenFile: testCase.tokenFile, GitHubAPIURL: testCase.apiURL}

			WarnUnreportedRepos(env, deployConfig, slog.New(handler))

			if got := len(handler.warnings) == 1; got != testCase.wantWarn {
				t.Errorf("warnings = %v, want a warning: %v", handler.warnings, testCase.wantWarn)
			}
		})
	}
}

func TestBuildReporter_UsesAPIURLFromEnv(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id": 42}`)) //nolint:errcheck
	}))
	defer server.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"DEEPLO_GITHUB_TOKEN_FILE": tokenFile, "DEEPLO_GITHUB_API_URL": server.URL}
	env := bootstrap.LoadEnvFrom(func(key string) string { return values[key] })

	built, err := BuildReporter(env, slog.New(&recordingHandler{}))
	if err != nil {
		t.Fatalf("BuildReporter: %v", err)
	}
	info := reporter.DeployInfo{RepoURL: "git@127.0.0.1:acme/app.git", CommitSHA: "abc", ProjectName: "app", HostName: "vm-1"}
	if id := built.DeployStarted(context.Background(), info, ""); id != "42" {
		t.Errorf("deployment ID = %q, want the one from the configured API", id)
	}
}
