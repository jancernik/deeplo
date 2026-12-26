package engine

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/mirror"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/reporter"
	"github.com/jancernik/deeplo/internal/runner"
	"github.com/jancernik/deeplo/internal/ssh"
	"github.com/jancernik/deeplo/internal/state"
	"github.com/jancernik/deeplo/internal/utils"
	"github.com/jancernik/deeplo/internal/webhook"
)

// A deploy run created for a target, or the already queued run it joined.
type QueuedRun struct {
	ID      string
	Project string
	Host    string
	Joined  bool
}

// Turns repo events into deploy runs on the runner. Each run is recorded as
// pending when queued, so it is visible and has an ID before it starts. A
// request for a target and commit that already has a queued run with the same
// deploy settings joins it, unless it asks for a redeploy or an image pull and
// the queued run does not.
type Dispatcher struct {
	getConfig      func() *config.Config
	env            *bootstrap.Config
	runner         *runner.Runner
	dialer         ssh.Dialer
	store          *state.FileStore
	deployReporter reporter.Reporter
	sshEnv         []string
	logger         *slog.Logger

	mutex  sync.Mutex
	queued map[queueKey]*queuedRun
}

type queueKey struct {
	project, host, sha string
	release            string // the release of a rollback, which only joins the same rollback
}

type queuedRun struct {
	id       string
	redeploy bool
	pull     bool
	target   planner.DeployTarget
}

func NewDispatcher(
	getConfig func() *config.Config,
	env *bootstrap.Config,
	deployRunner *runner.Runner,
	dialer ssh.Dialer,
	store *state.FileStore,
	deployReporter reporter.Reporter,
	sshEnv []string,
	logger *slog.Logger,
) *Dispatcher {
	return &Dispatcher{
		getConfig:      getConfig,
		env:            env,
		runner:         deployRunner,
		dialer:         dialer,
		store:          store,
		deployReporter: deployReporter,
		sshEnv:         sshEnv,
		logger:         logger,
		queued:         make(map[queueKey]*queuedRun),
	}
}

// Dispatches event, discarding the runs. Matches the callback type used by the
// poller, webhooks, and reconciliation.
func (dispatcher *Dispatcher) Handle(ctx context.Context, event planner.RepoEvent) {
	dispatcher.Dispatch(ctx, event)
}

// Queues a deploy run for each target of event and returns the runs. Targets
// already deployed at the event's commit are skipped unless event.Redeploy.
func (dispatcher *Dispatcher) Dispatch(ctx context.Context, event planner.RepoEvent) []QueuedRun {
	log := dispatcher.logger.With(
		"repo", event.RepoName,
		"branch", event.Branch,
		"sha", utils.ShortSha(event.CommitSha),
		"source", event.Source,
	)

	deployConfig := dispatcher.getConfig()
	if issues := deployConfig.BlockingIssues(); len(issues) > 0 {
		log.Warn("config has blocking issues, not deploying",
			"issues", len(issues), "field", issues[0].Field, "reason", issues[0].Message)
		return nil
	}

	targets := planner.Plan(deployConfig, event)
	if len(targets) == 0 {
		log.Info("push event matched no deploy targets")
		return nil
	}

	log.Info("push event: queueing deploy targets", "targets", len(targets))

	var (
		runs         []QueuedRun
		resultsMutex sync.Mutex
		results      []runner.Result
		waitGroup    sync.WaitGroup
		heldRepo     string
	)

	for _, target := range targets {
		if !event.Redeploy && ShouldSkipDeploy(dispatcher.store, target.Project.Name, target.Host.Name, event.CommitSha) {
			log.Info("deploy dedup: already deployed, skipping",
				"project", target.Project.Name,
				"host", target.Host.Name,
			)
			continue
		}

		if !event.Redeploy && dispatcher.held(target) {
			log.Info("automatic deploys are paused since a rollback, skipping",
				"project", target.Project.Name, "host", target.Host.Name)
			heldRepo = target.Repo.URL
			continue
		}
		key := queueKey{project: target.Project.Name, host: target.Host.Name, sha: event.CommitSha}
		if event.Release != nil {
			key.release = event.Release.ID
		}
		entry, run, joined, err := dispatcher.enqueue(key, target, event)
		if err != nil {
			log.Error("not deploying, could not save whether automatic deploys are paused",
				"project", target.Project.Name, "host", target.Host.Name, "err", err)
			continue
		}
		runs = append(runs, QueuedRun{ID: entry.id, Project: target.Project.Name, Host: target.Host.Name, Joined: joined})
		if joined {
			log.Info("deploy already queued, joining it",
				"project", target.Project.Name, "host", target.Host.Name, "run", entry.id)
			continue
		}

		waitGroup.Add(1)
		jobID := fmt.Sprintf("%s/%s@%s", target.Project.Name, target.Host.Name, utils.ShortSha(event.CommitSha))
		var started atomic.Bool

		job := runner.Job{
			ID:      jobID,
			Project: target.Project.Name,
			Host:    target.Host.Name,
			DeployFunc: func(ctx context.Context) error {
				started.Store(true)
				dispatcher.release(key, entry)
				if !TargetDesired(dispatcher.getConfig(), target.Project.Name, target.Host.Name) {
					log.Info("target no longer in config, skipping deploy",
						"project", target.Project.Name, "host", target.Host.Name)
					dispatcher.settle(run, state.StatusSkipped, "target no longer in config")
					return nil
				}
				if reason := dispatcher.supersededBy(run, event); reason != "" {
					log.Info("skipping deploy", "project", target.Project.Name, "host", target.Host.Name, "reason", reason)
					dispatcher.settle(run, state.StatusSkipped, reason)
					return nil
				}
				if !event.Redeploy && ShouldSkipDeploy(dispatcher.store, target.Project.Name, target.Host.Name, event.CommitSha) {
					log.Info("deploy dedup: already deployed, skipping",
						"project", target.Project.Name, "host", target.Host.Name)
					dispatcher.settle(run, state.StatusSkipped, "already deployed at "+utils.ShortSha(event.CommitSha))
					return nil
				}
				if dispatcher.env.DeployTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, dispatcher.env.DeployTimeout)
					defer cancel()
				}
				return DeployTarget(ctx, dispatcher.env, target, event, run, dispatcher.sshEnv, dispatcher.dialer, dispatcher.store, dispatcher.deployReporter, dispatcher.logger)
			},
			OnComplete: func(result runner.Result) {
				if !started.Load() {
					dispatcher.release(key, entry)
					dispatcher.settle(run, state.StatusCancelled, "cancelled before start: "+errorText(result.Err))
				}
				resultsMutex.Lock()
				results = append(results, result)
				resultsMutex.Unlock()
				waitGroup.Done()
			},
		}

		if err := dispatcher.runner.Submit(ctx, job); err != nil {
			log.Error("failed to submit deploy job", "job", jobID, "err", err)
			dispatcher.release(key, entry)
			dispatcher.settle(run, state.StatusCancelled, "not queued: "+err.Error())
			waitGroup.Done()
		}
	}

	if heldRepo != "" {
		dispatcher.fetch(ctx, heldRepo, event.CommitSha, log)
	}

	go func() {
		waitGroup.Wait()
		resultsMutex.Lock()
		defer resultsMutex.Unlock()
		if len(results) == 0 {
			return
		}
		var failed int
		for _, result := range results {
			if result.Err != nil {
				failed++
			}
		}
		if failed > 0 {
			log.Error("deploy summary: failures", "total", len(results), "failed", failed)
		} else {
			log.Info("deploy summary: all succeeded", "total", len(results))
		}
	}()

	return runs
}

const fetchTimeout = time.Minute

// Fetches a commit that is not deployed, so the status shows it as the newest one.
func (dispatcher *Dispatcher) fetch(ctx context.Context, repoURL, sha string, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	repo, err := mirror.Open(ctx, repoURL, dispatcher.env.DataPath, dispatcher.sshEnv, dispatcher.logger)
	if err == nil {
		err = repo.EnsureCommit(ctx, sha)
	}
	if err != nil {
		log.Warn("could not fetch a commit that is not deployed", "err", err)
	}
}

// Returns the queued run for key that covers event, or records a new pending
// run. The record is written under the mutex so a joined ID always exists. Fails when
// the pause that the run starts or ends cannot be saved.
func (dispatcher *Dispatcher) enqueue(key queueKey, target planner.DeployTarget, event planner.RepoEvent) (*queuedRun, *state.Deployment, bool, error) {
	dispatcher.mutex.Lock()
	defer dispatcher.mutex.Unlock()

	if existing, ok := dispatcher.queued[key]; ok && (existing.redeploy || !event.Redeploy) &&
		(existing.pull || !event.Pull) &&
		!deployConfigChanged(existing.target.Project, target.Project) &&
		!hostConfigChanged(existing.target.Host, target.Host) {
		if err := dispatcher.updateHold(target, event, existing.id, time.Now().UTC()); err != nil {
			return nil, nil, false, err
		}
		return existing, nil, true, nil
	}

	run := &state.Deployment{
		ID:            state.NewID(),
		Project:       target.Project.Name,
		Host:          target.Host.Name,
		CommitSha:     event.CommitSha,
		Branch:        event.Branch,
		TriggerSource: string(event.Source),
		Pull:          event.Pull,
		Status:        state.StatusPending,
		QueuedAt:      time.Now().UTC(),
	}
	if event.Release != nil {
		run.ReleaseID = event.Release.ID
	}
	if err := dispatcher.updateHold(target, event, run.ID, run.QueuedAt); err != nil {
		return nil, nil, false, err
	}
	if err := dispatcher.store.SaveDeployment(run); err != nil {
		dispatcher.logger.Warn("failed to save queued deployment", "id", run.ID, "err", err)
	}
	writeRunHeader(dispatcher.env, run, target, dispatcher.logger)

	entry := &queuedRun{id: run.ID, redeploy: event.Redeploy, pull: event.Pull, target: target}
	dispatcher.queued[key] = entry
	return entry, run, false, nil
}

// Pauses the automatic deploys of the target when event is a rollback, and resumes
// them when it is a manual deploy or a settings change.
func (dispatcher *Dispatcher) updateHold(target planner.DeployTarget, event planner.RepoEvent, runID string, since time.Time) error {
	request := &state.Hold{RunID: runID, Since: since}
	var hold, resumed *state.Hold
	switch {
	case event.Release != nil:
		hold = request
	case event.Redeploy && dispatcher.held(target):
		resumed = request
	default:
		return nil
	}
	return dispatcher.store.UpdateReleases(target.Project.Name, target.Host.Name, func(releases *state.TargetReleases) {
		releases.Hold, releases.Resumed = hold, resumed
	})
}

// Reports whether automatic deploys of target are paused. State that cannot be read
// counts as paused.
func (dispatcher *Dispatcher) held(target planner.DeployTarget) bool {
	releases, err := dispatcher.store.GetReleases(target.Project.Name, target.Host.Name)
	if err != nil {
		dispatcher.logger.Error("could not read whether automatic deploys are paused", "err", err)
		return true
	}
	return releases.Hold != nil
}

// Returns why a run that is about to start must not, or "". Queued runs of a target
// can start in any order, so one from before a rollback, or from before the deploy
// that ended its pause, must not undo it.
func (dispatcher *Dispatcher) supersededBy(run *state.Deployment, event planner.RepoEvent) string {
	releases, err := dispatcher.store.GetReleases(run.Project, run.Host)
	if err != nil {
		return "could not read whether automatic deploys are paused: " + err.Error()
	}
	hold, resumed := releases.Hold, releases.Resumed
	outdatedBy := func(request *state.Hold) bool {
		return request != nil && request.RunID != run.ID && !run.QueuedAt.After(request.Since)
	}
	switch {
	case event.Release != nil && (hold == nil || hold.RunID != run.ID):
		return "superseded by a later deploy or rollback"
	case hold != nil && !event.Redeploy:
		return "automatic deploys are paused since a rollback"
	case outdatedBy(hold):
		return "superseded by a later rollback"
	case outdatedBy(resumed):
		return "superseded by the deploy that followed a rollback"
	}
	return ""
}

// Forgets entry once its run starts or is abandoned, so later requests queue anew.
func (dispatcher *Dispatcher) release(key queueKey, entry *queuedRun) {
	dispatcher.mutex.Lock()
	defer dispatcher.mutex.Unlock()
	if dispatcher.queued[key] == entry {
		delete(dispatcher.queued, key)
	}
}

// Records the final status of a run that never reached the host.
func (dispatcher *Dispatcher) settle(run *state.Deployment, status state.DeploymentStatus, reason string) {
	now := time.Now().UTC()
	run.Status = status
	run.Error = reason
	run.CompletedAt = &now
	// Log first: followers stop reading once the record is final.
	appendRunLog(dispatcher.env, run.ID, dispatcher.logger, fmt.Sprintf("%-10s%s (%s)", titleStatus(status)+":", now.Format(time.RFC3339), reason))
	if err := dispatcher.store.SaveDeployment(run); err != nil {
		dispatcher.logger.Warn("failed to save deployment", "id", run.ID, "status", status, "err", err)
	}
}

func errorText(err error) string {
	if err == nil {
		return "unknown reason"
	}
	return err.Error()
}

// Returns the callback passed to the webhook handler. A push deploys every repo entry
// with its URL and branch, so one repo can be listed once per branch.
func MakeWebhookPushHandler(
	getConfig func() *config.Config,
	store *state.FileStore,
	onDeploy func(context.Context, planner.RepoEvent),
	reloadConfigRepo func(ctx context.Context, repoName string) error,
	logger *slog.Logger,
) func(context.Context, webhook.PushEvent) {
	var mutex sync.Mutex
	var lastConfig *config.Config
	var reposByFullName map[string][]config.RepoConfig

	return func(ctx context.Context, push webhook.PushEvent) {
		log := logger.With("repo_full_name", push.RepoFullName, "branch", push.Branch)

		mutex.Lock()
		currentConfig := getConfig()
		if currentConfig != lastConfig {
			lastConfig = currentConfig
			reposByFullName = BuildRepoFullNameIndex(currentConfig.Repos)
		}
		repos := reposByFullName[strings.ToLower(push.RepoFullName)]
		mutex.Unlock()

		if len(repos) == 0 {
			log.Warn("no repo configured for repository")
			return
		}
		var branches []string
		for _, repo := range repos {
			if push.Branch == repo.Branch {
				handleRepoPush(ctx, push, repo, store, onDeploy, reloadConfigRepo, log)
			} else {
				branches = append(branches, repo.Branch)
			}
		}
		if len(branches) == len(repos) {
			log.Debug("branch mismatch, skipping", "configured_branches", branches)
		}
	}
}

func handleRepoPush(
	ctx context.Context,
	push webhook.PushEvent,
	repo config.RepoConfig,
	store *state.FileStore,
	onDeploy func(context.Context, planner.RepoEvent),
	reloadConfigRepo func(ctx context.Context, repoName string) error,
	log *slog.Logger,
) {
	if repo.TriggerMode != config.TriggerModeWebhook && repo.TriggerMode != config.TriggerModeHybrid {
		log.Debug("repo is not webhook-enabled, skipping",
			"repo", repo.Name,
			"trigger_mode", repo.TriggerMode,
		)
		return
	}

	if reloadConfigRepo != nil {
		if err := reloadConfigRepo(ctx, repo.Name); err != nil {
			log.Warn("config repo reload failed, deferring deploy until config is valid",
				"repo", repo.Name, "err", err)
			return
		}
	}

	changedFiles := push.ChangedFiles
	if store != nil {
		repoState, err := store.GetRepoState(repo.Name, push.Branch)
		if err != nil {
			log.Warn("failed to read repo state", "repo", repo.Name, "err", err)
		} else {
			firstSeen := repoState == nil || repoState.LastDeployedSha == ""
			if repoState == nil {
				repoState = &state.RepoState{
					Repo:   repo.Name,
					Branch: push.Branch,
				}
			}
			repoState.LastSeenSha = push.CommitSha
			repoState.LastDeployedSha = push.CommitSha
			repoState.LastDeliveryID = push.DeliveryID
			repoState.TriggerSource = string(planner.TriggerWebhook)
			if err := store.SaveRepoState(repoState); err != nil {
				log.Warn("failed to save repo state", "repo", repo.Name, "err", err)
			}
			if firstSeen {
				changedFiles = nil
			}
		}
	}

	onDeploy(ctx, planner.RepoEvent{
		Source:       planner.TriggerWebhook,
		DeliveryID:   push.DeliveryID,
		RepoName:     repo.Name,
		Branch:       push.Branch,
		CommitSha:    push.CommitSha,
		ChangedFiles: changedFiles,
	})
}

// Maps each "owner/repo" full name, lowercased like GitHub matches it, to the repos
// with that URL.
func BuildRepoFullNameIndex(repos []config.RepoConfig) map[string][]config.RepoConfig {
	index := make(map[string][]config.RepoConfig, len(repos))
	for _, repo := range repos {
		if fullName := strings.ToLower(RepoFullName(repo.URL)); fullName != "" {
			index[fullName] = append(index[fullName], repo)
		}
	}
	return index
}

// Extracts "owner/repo" from a git clone URL: the path after the host, or the last
// two segments of a local path.
func RepoFullName(repoURL string) string {
	repoPath, hasHost := repoURL, false
	if scheme, rest, ok := strings.Cut(repoURL, "://"); ok {
		_, repoPath, _ = strings.Cut(rest, "/")
		hasHost = scheme != "file"
	} else if host, rest, ok := strings.Cut(repoURL, ":"); ok && !strings.Contains(host, "/") {
		repoPath, hasHost = rest, true
	}
	repoPath = strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git")
	if !hasHost {
		if parts := strings.Split(repoPath, "/"); len(parts) >= 2 {
			return parts[len(parts)-2] + "/" + parts[len(parts)-1]
		}
	}
	return repoPath
}

// Drains the runner's results channel so completed jobs do not block on send.
func DrainResults(results <-chan runner.Result) {
	for range results {
	}
}
