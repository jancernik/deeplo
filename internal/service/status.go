package service

import (
	"context"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/state"
)

type TargetState string

const (
	StateInSync TargetState = "in-sync"
	// The head has commits touching the project that are not deployed.
	StateOutOfDate   TargetState = "out-of-date"
	StateQueued      TargetState = "queued"
	StateDeploying   TargetState = "deploying"
	StateFailed      TargetState = "failed"
	StateNotDeployed TargetState = "not-deployed"
	// A rollback succeeded and automatic deploys are still paused.
	StateRolledBack TargetState = "rolled-back"
)

// The deploy status of one configured project and host.
type TargetStatus struct {
	Project string
	Host    string
	Repo    string
	Branch  string
	State   TargetState
	// The commit the target should run, empty when none is known yet.
	Head string
	// The latest deploy that reached the host, or nil.
	Latest *state.Deployment
	// Pending and running runs, oldest first.
	Active []*state.Deployment
	// Automatic deploys are paused since a rollback.
	Held bool
	// The release a rollback restores by default, or nil when there is none that the
	// current settings allow.
	Rollback *state.Release
}

type Status struct {
	// Deploys are paused while the config has blocking issues.
	Issues  []config.ValidationIssue
	Targets []TargetStatus
}

// Returns the status of every configured target in config order, from local
// state only.
func (service *Service) Status(ctx context.Context) (*Status, error) {
	deployConfig := service.options.GetConfig()
	latestRuns, err := service.options.Store.ListLatestDeployments()
	if err != nil {
		return nil, err
	}
	type targetKey struct{ project, host string }
	latestByTarget := make(map[targetKey]*state.Deployment, len(latestRuns))
	for _, run := range latestRuns {
		latestByTarget[targetKey{run.Project, run.Host}] = run
	}
	activeByTarget := make(map[targetKey][]*state.Deployment)
	for _, run := range service.options.Store.ActiveRuns() {
		key := targetKey{run.Project, run.Host}
		activeByTarget[key] = append(activeByTarget[key], run)
	}

	headByRepo := make(map[string]string)
	status := &Status{Issues: deployConfig.BlockingIssues(), Targets: []TargetStatus{}}
	for _, target := range planner.AllTargets(deployConfig) {
		head, known := headByRepo[target.Repo.Name]
		if !known {
			head, _ = service.headCommit(target.Repo)
			headByRepo[target.Repo.Name] = head
		}
		key := targetKey{target.Project.Name, target.Host.Name}
		targetStatus := TargetStatus{
			Project: target.Project.Name,
			Host:    target.Host.Name,
			Repo:    target.Repo.Name,
			Branch:  target.Repo.Branch,
			Head:    head,
			Latest:  latestByTarget[key],
			Active:  activeByTarget[key],
		}
		releases, err := service.options.Store.GetReleases(key.project, key.host)
		if err != nil {
			// The dispatcher does not deploy such a target automatically either.
			service.options.Logger.Error("could not read the releases of a target", "err", err)
			targetStatus.Held = true
		} else {
			targetStatus.Held = releases.Hold != nil
			release := rollbackRelease(releases, targetStatus.Latest)
			if release != nil && engine.CheckReleaseSettings(release, target.Project) == nil {
				targetStatus.Rollback = release
			}
		}
		targetStatus.State = service.targetState(ctx, target, targetStatus)
		status.Targets = append(status.Targets, targetStatus)
	}
	return status, nil
}

func (service *Service) targetState(ctx context.Context, target planner.DeployTarget, status TargetStatus) TargetState {
	for _, run := range status.Active {
		if run.Status == state.StatusRunning {
			return StateDeploying
		}
	}
	latest := status.Latest
	switch {
	case len(status.Active) > 0:
		return StateQueued
	case latest == nil:
		return StateNotDeployed
	case latest.Status == state.StatusFailed:
		return StateFailed
	case status.Held && latest.ReleaseID != "":
		return StateRolledBack
	case status.Head == "" || latest.CommitSha == status.Head:
		return StateInSync
	case service.untouchedSince(ctx, target, latest.CommitSha, status.Head):
		return StateInSync
	default:
		return StateOutOfDate
	}
}

// Reports whether the commits from deployed to head leave the project's watched
// paths untouched. A failed diff counts as touched.
func (service *Service) untouchedSince(ctx context.Context, target planner.DeployTarget, deployed, head string) bool {
	key := diffKey{target.Repo.URL, deployed, head}
	service.diffMutex.Lock()
	files, cached := service.diffs[key]
	service.diffMutex.Unlock()
	if !cached {
		var err error
		files, err = service.options.DiffFiles(ctx, target.Repo.URL, target.Repo.Branch, deployed, head)
		if err != nil {
			service.options.Logger.Debug("could not diff deployed commit against head",
				"repo", target.Repo.Name, "err", err)
			return false
		}
		service.diffMutex.Lock()
		// Diffs never change, so the cache only needs a bound.
		if len(service.diffs) >= maxCachedDiffs {
			clear(service.diffs)
		}
		service.diffs[key] = files
		service.diffMutex.Unlock()
	}
	return !planner.ProjectMatchesChangedFiles(target.Project, files)
}

const maxCachedDiffs = 256

type diffKey struct {
	repoURL, from, to string
}
