package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jancernik/deeplo/internal/reporter"
	"github.com/jancernik/deeplo/internal/utils"
)

const (
	defaultAPIBase = "https://api.github.com"
	apiVersion     = "2022-11-28"
	maxDescription = 140
)

type Config struct {
	TokenFile       string
	Environment     string
	EnvironmentHost bool
	APIURL          string // defaults to the public API
}

type Reporter struct {
	token           string
	apiBase         string
	gitHost         string
	environmentBase string
	environmentHost bool
	client          *http.Client
	logger          *slog.Logger
}

func New(config Config, logger *slog.Logger) (reporter.Reporter, error) {
	if config.TokenFile == "" {
		return &Reporter{}, nil
	}
	data, err := os.ReadFile(config.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("read github token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return nil, fmt.Errorf("github token file %q is empty", config.TokenFile)
	}
	apiBase := strings.TrimSuffix(config.APIURL, "/")
	return newReporter(token, apiBase, gitHost(apiBase), config.Environment, config.EnvironmentHost, nil, logger), nil
}

func newReporter(token, apiBase, gitHost, environmentBase string, environmentHost bool, client *http.Client, logger *slog.Logger) *Reporter {
	if apiBase == "" {
		apiBase = defaultAPIBase
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Reporter{
		token:           token,
		apiBase:         apiBase,
		gitHost:         gitHost,
		environmentBase: environmentBase,
		environmentHost: environmentHost,
		client:          client,
		logger:          logger.With("component", "github"),
	}
}

func (githubReporter *Reporter) Enabled() bool {
	return githubReporter != nil && githubReporter.token != ""
}

func (githubReporter *Reporter) DeployStarted(ctx context.Context, info reporter.DeployInfo, logURL string) string {
	if !githubReporter.Enabled() {
		return ""
	}

	deploymentContext, err := githubReporter.deployContext(info)
	if err != nil {
		githubReporter.logContextError(info, err)
		return ""
	}

	deploymentID, err := githubReporter.createDeployment(ctx, deploymentContext)
	if err != nil {
		githubReporter.logger.Warn("create deployment failed",
			"owner", deploymentContext.owner, "repo", deploymentContext.repo, "sha", utils.ShortSha(deploymentContext.sha), "err", err)
		return ""
	}
	githubReporter.logger.Debug("deployment created",
		"owner", deploymentContext.owner, "repo", deploymentContext.repo, "deployment_id", deploymentID)

	description := "Deployment started"
	if info.Rollback {
		description = "Rollback started"
	}
	if err := githubReporter.createDeploymentStatus(ctx, deploymentContext.owner, deploymentContext.repo, deploymentID, "in_progress", description, logURL); err != nil {
		githubReporter.logger.Warn("deployment status in_progress failed", "err", err)
	}
	if err := githubReporter.createCommitStatus(ctx, deploymentContext, "pending", description, logURL); err != nil {
		githubReporter.logger.Warn("commit status pending failed", "err", err)
	}

	return strconv.FormatInt(deploymentID, 10)
}

func (githubReporter *Reporter) DeploySucceeded(ctx context.Context, info reporter.DeployInfo, token, summary, logURL string) error {
	if !githubReporter.Enabled() {
		return nil
	}
	return githubReporter.reportFinish(ctx, info, token, true, summary, logURL)
}

func (githubReporter *Reporter) DeployFailed(ctx context.Context, info reporter.DeployInfo, token, summary, logURL string) error {
	if !githubReporter.Enabled() {
		return nil
	}
	return githubReporter.reportFinish(ctx, info, token, false, summary, logURL)
}

func (githubReporter *Reporter) reportFinish(ctx context.Context, info reporter.DeployInfo, token string, success bool, summary, logURL string) error {
	deploymentContext, err := githubReporter.deployContext(info)
	if err != nil {
		githubReporter.logContextError(info, err)
		return nil
	}

	ghState := "failure"
	commitState := "failure"
	if success {
		ghState = "success"
		commitState = "success"
	}
	summary = truncate(summary, maxDescription)

	var firstErr error
	save := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if token != "" {
		deploymentID, parseErr := strconv.ParseInt(token, 10, 64)
		if parseErr != nil {
			githubReporter.logger.Warn("invalid deployment token, skipping deployment status update", "token", token, "err", parseErr)
		} else {
			err := githubReporter.createDeploymentStatus(ctx, deploymentContext.owner, deploymentContext.repo, deploymentID, ghState, summary, logURL)
			if err != nil {
				githubReporter.logger.Warn("deployment status update failed",
					"state", ghState, "deployment_id", deploymentID, "err", err)
			}
			save(err)
		}
	}

	err = githubReporter.createCommitStatus(ctx, deploymentContext, commitState, summary, logURL)
	if err != nil {
		githubReporter.logger.Warn("commit status update failed",
			"state", commitState, "sha", utils.ShortSha(deploymentContext.sha), "err", err)
	}
	save(err)

	return firstErr
}

// Returns the host of the repos an API serves: the API host without an "api." prefix,
// so api.github.com serves github.com.
func gitHost(apiBase string) string {
	parsed, err := url.Parse(apiBase)
	if err != nil || apiBase == "" {
		return "github.com"
	}
	return strings.TrimPrefix(parsed.Hostname(), "api.")
}

// Returned by ParseOwnerRepo for a URL on another host.
var errOtherHost = errors.New("repo is not on the GitHub host")

// Reports whether repoURL is on the host the API at apiURL serves. An empty apiURL is the
// public API.
func ServesRepo(apiURL, repoURL string) bool {
	_, _, err := ParseOwnerRepo(repoURL, gitHost(apiURL))
	return !errors.Is(err, errOtherHost)
}

// Reports whether urlHost is host. github.com also has a www host and an SSH over HTTPS host.
func sameHost(urlHost, host string) bool {
	urlHost = strings.ToLower(urlHost)
	if host == "github.com" && (urlHost == "www.github.com" || urlHost == "ssh.github.com") {
		return true
	}
	return urlHost == strings.ToLower(host)
}

// Parses owner and repo from a repo URL on host. URLs on other hosts return errOtherHost.
func ParseOwnerRepo(repoURL, host string) (owner, repo string, err error) {
	urlHost, repoPath, ok := splitRepoURL(strings.TrimSpace(repoURL))
	if !ok || !sameHost(urlHost, host) {
		return "", "", fmt.Errorf("%w %s: %q", errOtherHost, host, repoURL)
	}
	parts := strings.SplitN(strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git"), "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("cannot parse GitHub owner/repo from URL %q", repoURL)
	}
	return parts[0], parts[1], nil
}

// Splits scheme://[user@]host[:port]/path and [user@]host:path git URLs.
func splitRepoURL(repoURL string) (host, repoPath string, ok bool) {
	if strings.Contains(repoURL, "://") {
		parsed, err := url.Parse(repoURL)
		if err != nil {
			return "", "", false
		}
		return parsed.Hostname(), parsed.Path, parsed.Hostname() != ""
	}
	authority, repoPath, found := strings.Cut(repoURL, ":")
	if !found || strings.Contains(authority, "/") {
		return "", "", false
	}
	if _, afterUser, hasUser := strings.Cut(authority, "@"); hasUser {
		authority = afterUser
	}
	return authority, repoPath, authority != ""
}

type deployContext struct {
	owner         string
	repo          string
	sha           string
	environment   string
	commitContext string
}

// Logs repos on other hosts at debug, since a config can mix hosts. Other errors warn.
func (githubReporter *Reporter) logContextError(info reporter.DeployInfo, err error) {
	if errors.Is(err, errOtherHost) {
		githubReporter.logger.Debug("not reporting, repo is on another host", "url", info.RepoURL, "github_host", githubReporter.gitHost)
		return
	}
	githubReporter.logger.Warn("cannot build deploy context, skipping", "url", info.RepoURL, "err", err)
}

func (githubReporter *Reporter) deployContext(info reporter.DeployInfo) (deployContext, error) {
	owner, repo, err := ParseOwnerRepo(info.RepoURL, githubReporter.gitHost)
	if err != nil {
		return deployContext{}, err
	}

	var environment string
	if githubReporter.environmentHost {
		environment = info.HostName + "/" + info.ProjectName
	} else {
		environment = info.ProjectName
	}
	if githubReporter.environmentBase != "" {
		environment = githubReporter.environmentBase + "/" + environment
	}

	return deployContext{
		owner:         owner,
		repo:          repo,
		sha:           info.CommitSHA,
		environment:   environment,
		commitContext: "deeplo/" + environment,
	}, nil
}
