package service

import (
	"context"
	"fmt"

	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/state"
	"github.com/jancernik/deeplo/internal/utils"
)

// Queues a rollback of project on every target, or only on hostName, and returns one
// run per target. Without releaseID each target returns to its own previous release,
// or to its last good one when its latest deploy did not succeed. With releaseID only
// the target that has the release rolls back. Queues nothing when a target cannot
// roll back. Automatic deploys of the targets pause until the next manual deploy.
func (service *Service) Rollback(_ context.Context, projectName, hostName, releaseID string) ([]engine.QueuedRun, error) {
	targets, err := service.manualTargets(projectName, hostName)
	if err != nil {
		return nil, err
	}
	type rollback struct {
		target  planner.DeployTarget
		release *state.Release
	}
	var rollbacks []rollback
	for _, target := range targets {
		releases, err := service.options.Store.GetReleases(target.Project.Name, target.Host.Name)
		if err != nil {
			return nil, err
		}
		var release *state.Release
		if releaseID != "" {
			if release = releases.Find(releaseID); release == nil {
				continue
			}
		} else {
			latest, err := service.options.Store.GetLatestDeployment(target.Project.Name, target.Host.Name)
			if err != nil {
				return nil, err
			}
			if release = rollbackRelease(releases, latest); release == nil {
				return nil, refusal(fmt.Errorf("%s on %s has no earlier release to roll back to", projectName, target.Host.Name), targets)
			}
		}
		if err := engine.CheckReleaseSettings(release, target.Project); err != nil {
			return nil, refusal(err, targets)
		}
		rollbacks = append(rollbacks, rollback{target, release})
	}
	if len(rollbacks) == 0 {
		return nil, fmt.Errorf("release %q not found, list them with: deeplo rollback %s --list", releaseID, projectName)
	}

	var runs []engine.QueuedRun
	for _, rollback := range rollbacks {
		service.options.Logger.Info("queuing rollback", "project", projectName, "host", rollback.target.Host.Name,
			"release", rollback.release.ID, "sha", utils.ShortSha(rollback.release.CommitSha))
		runs = append(runs, service.options.Dispatch(service.options.DeployCtx, engine.RollbackEvent(rollback.target, rollback.release))...)
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("no rollback was queued, see the daemon log")
	}
	return runs, nil
}

// Adds that no other host was rolled back either.
func refusal(err error, targets []planner.DeployTarget) error {
	if len(targets) == 1 {
		return err
	}
	return fmt.Errorf("%w. No host was rolled back, use --host to choose one", err)
}

// Returns the release a rollback restores by default, or nil when there is none. A
// rollback that did not succeed is tried again. The current release is the one to
// return to when a later deploy failed or could not be recorded.
func rollbackRelease(releases *state.TargetReleases, latest *state.Deployment) *state.Release {
	switch {
	case latest == nil || latest.ID == releases.CurrentRun:
		return releases.Previous()
	case latest.ReleaseID != "" && latest.Status != state.StatusSuccess:
		return releases.Find(latest.ReleaseID)
	default:
		return releases.Find(releases.Current)
	}
}

// The releases a project can return to on one host.
type HostReleases struct {
	Host    string
	Current string
	// Newest first.
	Releases []state.Release
}

// Returns the releases of project on every target, or only on hostName.
func (service *Service) Releases(projectName, hostName string) ([]HostReleases, error) {
	targets, err := projectTargets(service.options.GetConfig(), projectName, hostName)
	if err != nil {
		return nil, err
	}
	hosts := make([]HostReleases, len(targets))
	for i, target := range targets {
		releases, err := service.options.Store.GetReleases(target.Project.Name, target.Host.Name)
		if err != nil {
			return nil, err
		}
		hosts[i] = HostReleases{Host: target.Host.Name, Current: releases.Current, Releases: releases.Releases}
	}
	return hosts, nil
}
