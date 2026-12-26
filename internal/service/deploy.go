package service

import (
	"context"
	"fmt"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/utils"
)

// Queues a forced deploy of project at the latest known commit of its repo, to
// every target or only to hostName, and returns one run per target. With pull,
// the deploy first pulls the newest images. A target with the same deploy
// already queued returns that run. Resumes automatic deploys that a rollback
// paused. The deploy runs on DeployCtx, so it outlives ctx.
func (service *Service) Deploy(ctx context.Context, projectName, hostName string, pull bool) ([]engine.QueuedRun, error) {
	targets, err := service.manualTargets(projectName, hostName)
	if err != nil {
		return nil, err
	}
	repo := targets[0].Repo

	sha, err := service.deployCommit(ctx, repo, targets)
	if err != nil {
		return nil, err
	}

	targetNames := make([]string, len(targets))
	for index, target := range targets {
		targetNames[index] = target.Project.Name + "/" + target.Host.Name
	}
	service.options.Logger.Info("queuing manual deploy",
		"project", projectName, "targets", targetNames, "sha", utils.ShortSha(sha), "pull", pull)

	runs := service.options.Dispatch(service.options.DeployCtx, planner.RepoEvent{
		Source:        planner.TriggerRedeploy,
		RepoName:      repo.Name,
		Branch:        repo.Branch,
		CommitSha:     sha,
		ForcedTargets: targets,
		Redeploy:      true,
		Pull:          pull,
	})
	if len(runs) == 0 {
		return nil, fmt.Errorf("no deploy was queued, see the daemon log")
	}
	return runs, nil
}

// Returns the targets of a deploy that a user asked for. Fails while the config is invalid.
func (service *Service) manualTargets(projectName, hostName string) ([]planner.DeployTarget, error) {
	deployConfig := service.options.GetConfig()
	if issues := deployConfig.BlockingIssues(); len(issues) > 0 {
		return nil, fmt.Errorf("config is invalid, deploys are paused until it is fixed: %s: %s", issues[0].Field, issues[0].Message)
	}
	return projectTargets(deployConfig, projectName, hostName)
}

// Returns the configured targets of a project, or only the one on hostName.
func projectTargets(deployConfig *config.Config, projectName, hostName string) ([]planner.DeployTarget, error) {
	project, ok := deployConfig.ProjectIndex()[projectName]
	if !ok {
		return nil, fmt.Errorf("project %q not found", projectName)
	}
	repo, ok := deployConfig.RepoIndex()[project.Repo]
	if !ok {
		return nil, fmt.Errorf("repo %q not found for project %q", project.Repo, projectName)
	}

	hostByName := deployConfig.HostIndex()
	var targets []planner.DeployTarget
	for _, targetName := range project.Targets {
		if hostName != "" && targetName != hostName {
			continue
		}
		host, ok := hostByName[targetName]
		if !ok {
			continue
		}
		targets = append(targets, planner.DeployTarget{Project: project, Host: host, Repo: repo})
	}
	if hostName != "" && len(targets) == 0 {
		return nil, fmt.Errorf("host %q is not a target of project %q", hostName, projectName)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("project %q has no configured targets", projectName)
	}
	return targets, nil
}

const remoteHeadTimeout = 30 * time.Second

// Returns the commit a manual deploy of targets uses. The deploy that ends a pause asks
// the remote, since the known head can still be the commit that was rolled back from.
func (service *Service) deployCommit(ctx context.Context, repo config.RepoConfig, targets []planner.DeployTarget) (string, error) {
	for _, target := range targets {
		releases, err := service.options.Store.GetReleases(target.Project.Name, target.Host.Name)
		if err != nil {
			return "", err
		}
		if releases.Hold == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, remoteHeadTimeout)
		defer cancel()
		sha, err := service.options.RemoteHead(ctx, repo.URL, repo.Branch)
		if err != nil {
			return "", fmt.Errorf("could not get the newest commit, automatic deploys stay paused: %w", err)
		}
		if sha == "" {
			return "", fmt.Errorf("branch %q not found in repo %q, automatic deploys stay paused", repo.Branch, repo.Name)
		}
		return sha, nil
	}
	return service.headCommit(repo)
}

// Returns the mirror head of repo's branch, falling back to the last deployed commit.
func (service *Service) headCommit(repo config.RepoConfig) (string, error) {
	if sha, ok := service.options.MirrorHead(repo.URL, repo.Branch); ok && sha != "" {
		return sha, nil
	}
	repoState, err := service.options.Store.GetRepoState(repo.Name, repo.Branch)
	if err != nil || repoState == nil || repoState.LastDeployedSha == "" {
		return "", fmt.Errorf("no known commit for repo %q; push a commit first", repo.Name)
	}
	return repoState.LastDeployedSha, nil
}
