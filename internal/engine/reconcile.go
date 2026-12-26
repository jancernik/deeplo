package engine

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/runner"
	"github.com/jancernik/deeplo/internal/ssh"
	"github.com/jancernik/deeplo/internal/state"
	"github.com/jancernik/deeplo/internal/utils"
)

type TeardownTarget struct {
	ProjectName  string
	Host         config.Host
	RemoteDir    string
	ComposeFiles []string
	RemoveState  bool
}

// Compares oldConfig to newConfig and returns every project-host pair that needs to be torn down.
func FindTeardownTargets(oldConfig, newConfig *config.Config) []TeardownTarget {
	newProjects := newConfig.ProjectIndex()
	oldHosts := oldConfig.HostIndex()
	newHosts := newConfig.HostIndex()

	var targets []TeardownTarget

	for _, oldProject := range oldConfig.Projects {
		newProject, stillInConfig := newProjects[oldProject.Name]

		newTargetHosts := make(map[string]bool)
		if stillInConfig {
			for _, hostName := range newProject.Targets {
				newTargetHosts[hostName] = true
			}
		}

		for _, hostName := range oldProject.Targets {
			oldHost, ok := oldHosts[hostName]
			if !ok {
				continue
			}
			oldRemoteDir := config.RemoteDir(oldHost, oldProject)

			stillTargeted := stillInConfig && newTargetHosts[hostName]
			sameLocation := false
			if stillTargeted {
				if newHost, ok := newHosts[hostName]; ok {
					sameLocation = config.RemoteDir(newHost, newProject) == oldRemoteDir
				}
			}
			if sameLocation {
				continue
			}

			targets = append(targets, TeardownTarget{
				ProjectName:  oldProject.Name,
				Host:         oldHost,
				RemoteDir:    oldRemoteDir,
				ComposeFiles: oldProject.ComposeFiles,
				RemoveState:  !stillTargeted,
			})
		}
	}

	return targets
}

// Tears down every target returned by FindTeardownTargets that has a deployment record.
// Each teardown is level-triggered, if the target was re-added the teardown is skipped.
func ReconcileRemovals(
	ctx context.Context,
	oldConfig, newConfig *config.Config,
	env *bootstrap.Config,
	store *state.FileStore,
	dialer ssh.Dialer,
	jobRunner *runner.Runner,
	getConfig func() *config.Config,
	logger *slog.Logger,
) {
	targets := FindTeardownTargets(oldConfig, newConfig)
	if len(targets) == 0 {
		return
	}

	logger.Info("removing deleted targets", "targets", len(targets))

	var wg sync.WaitGroup
	for _, target := range targets {
		if !hasDeploymentRecord(store, target.ProjectName, target.Host.Name) {
			logger.Debug("no deployment record, skipping removal", "project", target.ProjectName, "host", target.Host.Name)
			continue
		}

		teardownTarget := target
		log := logger.With("project", teardownTarget.ProjectName, "host", teardownTarget.Host.Name)
		clearState := func() {
			if !teardownTarget.RemoveState {
				return
			}
			if _, err := store.DeleteLatestDeployment(teardownTarget.ProjectName, teardownTarget.Host.Name); err != nil {
				log.Warn("could not clear deployment state", "err", err)
			}
			if err := store.DeleteReleases(teardownTarget.ProjectName, teardownTarget.Host.Name); err != nil {
				log.Warn("could not clear releases", "err", err)
			}
		}
		wg.Add(1)
		job := runner.Job{
			ID:      "teardown:" + teardownTarget.ProjectName + "/" + teardownTarget.Host.Name,
			Project: teardownTarget.ProjectName,
			Host:    teardownTarget.Host.Name,
			DeployFunc: func(ctx context.Context) error {
				current := getConfig()
				if dir, ok := desiredRemoteDir(current, teardownTarget.ProjectName, teardownTarget.Host.Name); ok && dir == teardownTarget.RemoteDir {
					log.Info("target re-added before removal ran, skipping removal", "dir", teardownTarget.RemoteDir)
					return nil
				}
				// Another host entry for the same machine still deploys this
				// project here, under the same compose project name.
				if via, ok := current.TargetDeployingInto(teardownTarget.ProjectName, teardownTarget.Host, teardownTarget.RemoteDir); ok {
					log.Info("directory still deployed through another host entry, skipping removal", "dir", teardownTarget.RemoteDir, "via", via)
					if teardownTarget.RemoveState {
						moveReleases(store, teardownTarget.ProjectName, teardownTarget.Host.Name, via, log)
					}
					clearState()
					return nil
				}
				log.Info("removing deleted target", "dir", teardownTarget.RemoteDir)
				if err := recordTeardown(ctx, env, store, teardownTarget, dialer, log); err != nil {
					log.Warn("removal failed", "err", err)
					return err
				}
				log.Info("removal complete")
				clearState()
				return nil
			},
			OnComplete: func(runner.Result) { wg.Done() },
		}
		if err := jobRunner.Submit(ctx, job); err != nil {
			log.Warn("failed to submit teardown job", "err", err)
			wg.Done()
		}
	}
	wg.Wait()
}

// Runs teardown as a recorded run with its own log, so removals show in history.
func recordTeardown(
	ctx context.Context,
	env *bootstrap.Config,
	store *state.FileStore,
	target TeardownTarget,
	dialer ssh.Dialer,
	logger *slog.Logger,
) error {
	startedAt := time.Now().UTC()
	run := &state.Deployment{
		ID:            state.NewID(),
		Kind:          state.KindTeardown,
		Project:       target.ProjectName,
		Host:          target.Host.Name,
		TriggerSource: "removal",
		Status:        state.StatusRunning,
		QueuedAt:      startedAt,
		StartedAt:     startedAt,
	}
	if err := store.SaveDeployment(run); err != nil {
		logger.Warn("failed to save teardown start state", "id", run.ID, "err", err)
	}

	runLog, err := runlog.Open(runsDir(env), run.ID)
	if err != nil {
		logger.Warn("failed to create run log, teardown proceeds", "id", run.ID, "err", err)
	}
	defer func() {
		if err := runLog.Close(); err != nil {
			logger.Warn("close run log", "id", run.ID, "err", err)
		}
	}()
	runLog.Println("Run:      " + run.ID)
	runLog.Println("Kind:     teardown")
	runLog.Println("Project:  " + target.ProjectName)
	runLog.Println("Host:     " + target.Host.Name + " (" + target.Host.Address + ")")
	runLog.Println("Started:  " + startedAt.Format(time.RFC3339))
	runLog.Println("")
	runLog.Logf("Removing %s", target.RemoteDir)

	teardownErr := teardown(ctx, env, store, target, dialer, logger)

	now := time.Now().UTC()
	run.CompletedAt = &now
	if teardownErr != nil {
		run.Status = state.StatusFailed
		run.Error = teardownErr.Error()
		runLog.Logf("FAILED: %v", teardownErr)
	} else {
		run.Status = state.StatusSuccess
		runLog.Logf("Removed in %s", now.Sub(startedAt).Round(time.Millisecond))
	}
	if err := store.SaveDeployment(run); err != nil {
		logger.Warn("failed to save teardown final state", "id", run.ID, "err", err)
	}
	return teardownErr
}

// Connects to the host, stops the compose project, and removes its directory with
// the staging and previous dirs of its deploys. A successful down always removes them.
// The releases go too, unless the project only moves to another directory.
func teardown(
	ctx context.Context,
	env *bootstrap.Config,
	store *state.FileStore,
	target TeardownTarget,
	dialer ssh.Dialer,
	logger *slog.Logger,
) error {
	// The previous config may predate path validation, so check before rm -rf.
	if err := config.CheckRemoteDir(target.Host.DeployDir, target.RemoteDir); err != nil {
		return fmt.Errorf("refusing teardown: %w", err)
	}
	conn, err := dialer.Dial(ctx, HostDialConfig(env, target.Host))
	if err != nil {
		return fmt.Errorf("dial %s (%s): %w", target.Host.Name, target.Host.Address, err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			logger.Warn("close SSH connection", "err", err)
		}
	}()

	executor := compose.NewExecutor(conn, target.RemoteDir, target.ProjectName, logger)
	if err := executor.Down(ctx, target.ComposeFiles); err != nil {
		return fmt.Errorf("compose down: %w", err)
	}

	if err := executor.RemoveDirs(ctx); err != nil {
		return fmt.Errorf("remove project dirs: %w", err)
	}
	if target.RemoveState {
		removeReleases(ctx, executor, store, target.ProjectName, target.Host, logger)
	}

	return nil
}

func hasDeploymentRecord(store *state.FileStore, project, host string) bool {
	if store == nil {
		return false
	}
	deployment, err := store.GetLatestDeployment(project, host)
	return err == nil && deployment != nil
}

// Compares oldConfig to newConfig and returns the full DeployTarget objects for every new project-host pair.
func FindAddedDeployTargets(oldConfig, newConfig *config.Config) []planner.DeployTarget {
	type pair struct{ project, host string }
	oldPairs := make(map[pair]bool)
	for _, project := range oldConfig.Projects {
		for _, hostName := range project.Targets {
			oldPairs[pair{project.Name, hostName}] = true
		}
	}

	var targets []planner.DeployTarget
	for _, target := range planner.AllTargets(newConfig) {
		if oldPairs[pair{target.Project.Name, target.Host.Name}] {
			continue
		}
		targets = append(targets, target)
	}
	return targets
}

// Dispatches a deploy event for every repo that gained new project-host pairs.
// Only the new targets are deployed, without redeploying existing targets.
func ReconcileAdditions(
	ctx context.Context,
	oldConfig, newConfig *config.Config,
	store *state.FileStore,
	getMirrorHead func(repoURL, branch string) (string, bool),
	onDeploy func(context.Context, planner.RepoEvent),
	logger *slog.Logger,
) {
	if store == nil {
		return
	}
	targets := FindAddedDeployTargets(oldConfig, newConfig)
	if len(targets) == 0 {
		return
	}

	targetsByRepo := make(map[string][]planner.DeployTarget)
	for _, target := range targets {
		targetsByRepo[target.Repo.Name] = append(targetsByRepo[target.Repo.Name], target)
	}

	for repoName, repoTargets := range targetsByRepo {
		repoConfig := repoTargets[0].Repo

		sha := knownHead(store, getMirrorHead, repoConfig)
		if sha == "" {
			logger.Debug("no known commit for repo, skipping new target deploys",
				"repo", repoName, "branch", repoConfig.Branch)
			continue
		}

		logger.Debug("dispatching deploy for newly added targets",
			"repo", repoName, "branch", repoConfig.Branch, "sha", utils.ShortSha(sha),
			"targets", len(repoTargets))
		onDeploy(ctx, planner.RepoEvent{
			Source:        planner.TriggerReconcileAddition,
			RepoName:      repoName,
			Branch:        repoConfig.Branch,
			CommitSha:     sha,
			ForcedTargets: repoTargets,
		})
	}
}

// Returns the newest known commit of repo's branch, or "". The mirror also has commits
// that no push event reported, such as the one of a manual deploy.
func knownHead(store *state.FileStore, getMirrorHead func(repoURL, branch string) (string, bool), repo config.RepoConfig) string {
	if sha, ok := getMirrorHead(repo.URL, repo.Branch); ok && sha != "" {
		return sha
	}
	repoState, err := store.GetRepoState(repo.Name, repo.Branch)
	if err != nil || repoState == nil {
		return ""
	}
	return repoState.LastDeployedSha
}

func deployConfigChanged(oldProject, newProject config.Project) bool {
	return oldProject.RepoSubdir != newProject.RepoSubdir ||
		oldProject.DeploySubdir != newProject.DeploySubdir ||
		!slices.Equal(oldProject.ComposeFiles, newProject.ComposeFiles) ||
		!slices.Equal(oldProject.ExtraFiles, newProject.ExtraFiles) ||
		!slices.Equal(oldProject.PersistFiles, newProject.PersistFiles)
}

func hostConfigChanged(oldHost, newHost config.Host) bool {
	return oldHost.Address != newHost.Address ||
		oldHost.DeployDir != newHost.DeployDir ||
		oldHost.User != newHost.User ||
		oldHost.Port != newHost.Port
}

// Dispatches a redeploy for every existing project-host pair whose
// deploy configuration changed between oldConfig and newConfig.
func ReconcileProjectChanges(
	ctx context.Context,
	oldConfig, newConfig *config.Config,
	store *state.FileStore,
	getMirrorHead func(repoURL, branch string) (string, bool),
	onDeploy func(context.Context, planner.RepoEvent),
	logger *slog.Logger,
) {
	if store == nil {
		return
	}

	oldProjects := oldConfig.ProjectIndex()
	oldHosts := oldConfig.HostIndex()
	repoByName := newConfig.RepoIndex()
	hostByName := newConfig.HostIndex()

	targetsByRepo := make(map[string][]planner.DeployTarget)

	for _, newProject := range newConfig.Projects {
		oldProject, existed := oldProjects[newProject.Name]
		if !existed {
			continue
		}
		projectChanged := deployConfigChanged(oldProject, newProject)

		repo, ok := repoByName[newProject.Repo]
		if !ok {
			continue
		}

		oldTargetSet := make(map[string]bool, len(oldProject.Targets))
		for _, hostName := range oldProject.Targets {
			oldTargetSet[hostName] = true
		}

		for _, hostName := range newProject.Targets {
			if !oldTargetSet[hostName] {
				continue
			}
			host, ok := hostByName[hostName]
			if !ok {
				continue
			}
			oldHost, hostExisted := oldHosts[hostName]
			hostChanged := hostExisted && hostConfigChanged(oldHost, host)
			if !projectChanged && !hostChanged {
				continue
			}
			targetsByRepo[repo.Name] = append(targetsByRepo[repo.Name], planner.DeployTarget{
				Project: newProject,
				Host:    host,
				Repo:    repo,
			})
		}
	}

	if len(targetsByRepo) == 0 {
		return
	}

	logger.Info("redeploying projects with changed config", "repos", len(targetsByRepo))

	for repoName, repoTargets := range targetsByRepo {
		repoConfig := repoTargets[0].Repo
		sha := knownHead(store, getMirrorHead, repoConfig)
		if sha == "" {
			logger.Warn("no known commit for repo, skipping changed-config redeploy",
				"repo", repoName, "branch", repoConfig.Branch)
			continue
		}
		logger.Info("dispatching redeploy for projects with changed config",
			"repo", repoName, "branch", repoConfig.Branch, "sha", utils.ShortSha(sha),
			"targets", len(repoTargets))
		onDeploy(ctx, planner.RepoEvent{
			Source:        planner.TriggerReconcileProjectChange,
			RepoName:      repoName,
			Branch:        repoConfig.Branch,
			CommitSha:     sha,
			ForcedTargets: repoTargets,
			Redeploy:      true,
		})
	}
}
