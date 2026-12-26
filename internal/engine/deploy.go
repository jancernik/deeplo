package engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/mirror"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/reporter"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/ssh"
	"github.com/jancernik/deeplo/internal/state"
	"github.com/jancernik/deeplo/internal/utils"
)

func ShouldSkipDeploy(store *state.FileStore, project, host, sha string) bool {
	latest, err := store.GetLatestDeployment(project, host)
	if err != nil || latest == nil {
		return false
	}
	if latest.CommitSha != sha {
		return false
	}
	return latest.Status == state.StatusRunning ||
		latest.Status == state.StatusSuccess
}

// Performs the full deploy for one project-host target, moving the queued
// deployment to running and then to its final status.
func DeployTarget(
	ctx context.Context,
	env *bootstrap.Config,
	target planner.DeployTarget,
	event planner.RepoEvent,
	deployment *state.Deployment,
	sshEnv []string,
	dialer ssh.Dialer,
	store *state.FileStore,
	deployReporter reporter.Reporter,
	logger *slog.Logger,
) error {
	project := target.Project
	host := target.Host
	repo := target.Repo

	deployID := deployment.ID
	log := logger.With("project", project.Name, "host", host.Name, "id", deployID)
	startedAt := time.Now().UTC()
	deployment.Status = state.StatusRunning
	deployment.StartedAt = startedAt
	if err := store.SaveDeployment(deployment); err != nil {
		log.Warn("failed to save deployment start state", "err", err)
	}

	runLog, rlErr := runlog.Open(runsDir(env), deployID)
	if rlErr != nil {
		log.Warn("failed to open run log, deploy proceeds", "err", rlErr)
	}
	defer func() {
		if err := runLog.Close(); err != nil {
			log.Warn("close run log", "err", err)
		}
	}()

	runLog.Println("Started:  " + startedAt.Format(time.RFC3339))
	runLog.Println("")

	logURL := env.RunURL(deployID)

	reporterInfo := reporter.DeployInfo{
		RepoURL:     repo.URL,
		CommitSHA:   event.CommitSha,
		ProjectName: project.Name,
		HostName:    host.Name,
		Rollback:    event.Release != nil,
	}
	reportToken := deployReporter.DeployStarted(ctx, reporterInfo, logURL)
	deployment.ReportToken = reportToken

	deployErr := runDeploy(ctx, env, target, event, deployment, sshEnv, dialer, store, runLog, log, logger)

	elapsed := time.Since(startedAt).Round(time.Millisecond)

	summary := ConciseSummary(deployErr, host.Name)
	if event.Release != nil {
		summary = rollbackSummary(deployErr, host.Name)
	}
	if deployErr != nil {
		runLog.Println("")
		runLog.Logf("Deploy FAILED in %s - %s", elapsed, summary)
	} else {
		runLog.Logf("Deploy succeeded in %s", elapsed)
	}
	if deployReporter.Enabled() {
		var reportErr error
		if deployErr != nil {
			reportErr = deployReporter.DeployFailed(ctx, reporterInfo, reportToken, summary, logURL)
			deployment.ReportStatus = "failure"
		} else {
			reportErr = deployReporter.DeploySucceeded(ctx, reporterInfo, reportToken, summary, logURL)
			deployment.ReportStatus = "success"
		}
		if reportErr != nil {
			deployment.ReportError = reportErr.Error()
			log.Warn("reporting failed", "err", reportErr)
		}
	}

	now := time.Now().UTC()
	deployment.CompletedAt = &now
	if deployErr != nil {
		deployment.Status = state.StatusFailed
		deployment.Error = deployErr.Error()
	} else {
		deployment.Status = state.StatusSuccess
	}
	if err := store.SaveDeployment(deployment); err != nil {
		log.Warn("failed to save deployment final state", "err", err)
	}

	return deployErr
}

// Writes command output into the run log under a header added once output arrives.
type logSection struct {
	runLog      *runlog.RunLog
	header      string
	started     bool
	endsInBreak bool
}

func (section *logSection) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !section.started {
		section.started = true
		section.runLog.Println("")
		section.runLog.Println(section.header)
	}
	section.endsInBreak = p[len(p)-1] == '\n'
	return section.runLog.Write(p)
}

// Ends an unterminated last line.
func (section *logSection) end() {
	if section.started && !section.endsInBreak {
		section.runLog.Println("")
	}
}

func runsDir(env *bootstrap.Config) string {
	return filepath.Join(env.DataPath, "runs")
}

// Starts the log of a queued run with the details known before it executes.
func writeRunHeader(env *bootstrap.Config, run *state.Deployment, target planner.DeployTarget, logger *slog.Logger) {
	runLog, err := runlog.Open(runsDir(env), run.ID)
	if err != nil {
		logger.Warn("failed to create run log", "id", run.ID, "err", err)
		return
	}
	runLog.Println("Run:      " + run.ID)
	runLog.Println("Project:  " + target.Project.Name)
	runLog.Println("Host:     " + target.Host.Name + " (" + target.Host.Address + ")")
	runLog.Println("Commit:   " + run.CommitSha)
	runLog.Println("Branch:   " + run.Branch)
	runLog.Println("Source:   " + run.TriggerSource)
	if run.Pull {
		runLog.Println("Pull:     newest images")
	}
	if run.ReleaseID != "" {
		runLog.Println("Release:  " + run.ReleaseID)
	}
	runLog.Println("Queued:   " + run.QueuedAt.Format(time.RFC3339))
	if err := runLog.Close(); err != nil {
		logger.Warn("close run log", "id", run.ID, "err", err)
	}
}

func appendRunLog(env *bootstrap.Config, id string, logger *slog.Logger, line string) {
	runLog, err := runlog.Open(runsDir(env), id)
	if err != nil {
		logger.Warn("failed to open run log", "id", id, "err", err)
		return
	}
	runLog.Println(line)
	if err := runLog.Close(); err != nil {
		logger.Warn("close run log", "id", id, "err", err)
	}
}

func titleStatus(status state.DeploymentStatus) string {
	text := string(status)
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// Performs the core mechanics for a single deploy target.
// git fetch - bundle extraction - SSH dial - docker compose up.
func runDeploy(
	ctx context.Context,
	env *bootstrap.Config,
	target planner.DeployTarget,
	event planner.RepoEvent,
	run *state.Deployment,
	sshEnv []string,
	dialer ssh.Dialer,
	store *state.FileStore,
	runLog *runlog.RunLog,
	connLog *slog.Logger,
	logger *slog.Logger,
) error {
	project := target.Project
	host := target.Host
	repo := target.Repo

	remoteDir := config.RemoteDir(host, project)
	if err := config.CheckRemoteDir(host.DeployDir, remoteDir); err != nil {
		runLog.Logf("FAILED: %v", err)
		return fmt.Errorf("unsafe remote directory: %w", err)
	}

	runLog.Logf("Fetching repository %s", repo.URL)
	gitRepo, err := mirror.Open(ctx, repo.URL, env.DataPath, sshEnv, logger)
	if err != nil {
		runLog.Logf("FAILED: %v", err)
		return fmt.Errorf("open repo: %w", err)
	}
	if err := gitRepo.EnsureCommit(ctx, event.CommitSha); err != nil {
		runLog.Logf("FAILED: %v", err)
		return fmt.Errorf("ensure commit: %w", err)
	}
	runLog.Logf("Commit %s is available", utils.ShortSha(event.CommitSha))

	tmpDir, err := os.MkdirTemp("", "deeplo-bundle-*")
	if err != nil {
		runLog.Logf("FAILED: creating temp dir: %v", err)
		return fmt.Errorf("mktemp: %w", err)
	}
	defer os.RemoveAll(tmpDir) //nolint:errcheck

	runLog.Logf("Extracting bundle from %s", project.RepoSubdir)
	bundle, err := buildBundle(ctx, gitRepo, event.CommitSha, project, tmpDir)
	if err != nil {
		runLog.Logf("FAILED: %v", err)
		return fmt.Errorf("build bundle: %w", err)
	}

	dialConfig := HostDialConfig(env, host)
	runLog.Logf("Connecting to %s (%s@%s:%d)", host.Name, dialConfig.User, host.Address, dialConfig.Port)
	conn, err := dialer.Dial(ctx, dialConfig)
	if err != nil {
		runLog.Logf("FAILED: %v", err)
		return fmt.Errorf("dial %s (%s): %w", host.Name, host.Address, err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			connLog.Warn("close SSH connection", "err", err)
		}
	}()

	executor := compose.NewExecutor(conn, remoteDir, project.Name, logger)
	keeper := &releaseKeeper{executor: executor, store: store, project: project, run: run, runLog: runLog, logger: connLog}
	images := hostImagesLock(host)
	images.RLock()
	unlock := sync.OnceFunc(images.RUnlock)
	defer unlock()
	before, beforeErr := executor.ContainerSources(ctx)
	if beforeErr != nil {
		connLog.Warn("could not list the images before the deploy", "err", beforeErr)
	}
	var pins map[string]string
	if event.Release != nil {
		if err := keeper.tag(ctx, event.Release.Images); err != nil {
			runLog.Logf("FAILED: %v. The host was not changed", err)
			runLog.Logf("Run 'deeplo rollback %s --list' to pick another release", project.Name)
			return fmt.Errorf("release images: %w", err)
		}
		pins = make(map[string]string, len(event.Release.Images))
		for _, image := range event.Release.Images {
			pins[image.Service] = image.Tag
		}
	}
	switch {
	case event.Release != nil:
		runLog.Logf("Restoring the images of release %s and running docker compose up in %s", event.Release.ID, remoteDir)
	case event.Pull:
		runLog.Logf("Pulling images and running docker compose up in %s", remoteDir)
	default:
		runLog.Logf("Running docker compose up in %s", remoteDir)
	}
	pullOutput := &logSection{runLog: runLog, header: "--- docker compose pull ---"}
	composeOutput := &logSection{runLog: runLog, header: "--- docker compose up ---"}
	healthOutput := &logSection{runLog: runLog, header: "--- Health checks ---"}
	result, err := executor.Deploy(ctx, bundle, compose.DeployOptions{
		ComposeFiles:  project.ComposeFiles,
		PersistFiles:  project.PersistFiles,
		Pull:          event.Pull,
		PullOutput:    pullOutput,
		Output:        composeOutput,
		HealthTimeout: project.HealthTimeout,
		HealthOutput:  healthOutput,
		PinnedImages:  pins,
	})
	pullOutput.end()
	composeOutput.end()
	healthOutput.end()
	if result != nil && result.Images != nil {
		writeImageReport(runLog, result.Images)
	}
	recordCtx, cancel := recordContext(ctx)
	defer cancel()
	if err != nil {
		switch {
		case strings.HasPrefix(err.Error(), "preflight:"):
			runLog.Logf("FAILED: docker compose config, the host was not changed")
		case strings.HasPrefix(err.Error(), "pull:"):
			runLog.Println("")
			runLog.Logf("FAILED: docker compose pull, the host was not changed")
		case strings.HasPrefix(err.Error(), "runtime check:"):
			runLog.Println("")
			runLog.Logf("FAILED: runtime verification")
			if result != nil && len(result.Services) > 0 {
				runLog.Println("")
				runLog.Println("--- Service states ---")
				for _, svc := range result.Services {
					state := svc.State
					if svc.Status != "" {
						state = svc.Status
					}
					runLog.Println("  " + svc.Service + ": " + state)
				}
			}
		default:
			runLog.Logf("FAILED: docker compose up")
		}
		runLog.Println("")
		runLog.Println("--- Error detail ---")
		runLog.Println(err.Error())
		if event.Release == nil && beforeErr == nil {
			keeper.failed(recordCtx, before)
		}
		return err
	}
	if event.Release != nil {
		if err := keeper.update(func(target *state.TargetReleases) { target.Restore(*event.Release, run.ID) }); err != nil {
			runLog.Logf("FAILED: the release runs, but the rollback could not be recorded: %v", err)
			return fmt.Errorf("record rollback: %w", err)
		}
		return nil
	}
	if err := keeper.record(recordCtx, result.Services); err != nil {
		keeper.warn("could not record the release, a rollback cannot return to this deploy", err)
		return nil
	}
	unlock()
	keeper.cleanup(ctx, host)
	return nil
}

func writeImageReport(runLog *runlog.RunLog, report *compose.ImageReport) {
	runLog.Println("")
	runLog.Println("--- Image changes ---")
	if len(report.Changed) == 0 {
		runLog.Println("  No image changed")
		return
	}
	for _, change := range report.Changed {
		from := "new"
		if change.From != "" {
			from = shortImageID(change.From)
		}
		runLog.Println("  " + change.Container + ": " + change.Image + " " + from + " -> " + shortImageID(change.To))
	}
}

func shortImageID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// Returns a short status description for a rollback outcome.
func rollbackSummary(err error, host string) string {
	if err == nil {
		return "Rolled back to this commit"
	}
	return "Rollback: " + ConciseSummary(err, host)
}

// Returns a short status description for a deploy outcome.
func ConciseSummary(err error, host string) string {
	if err == nil {
		return "Deployed successfully"
	}
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "open repo:"),
		strings.HasPrefix(msg, "ensure commit:"):
		return "Git fetch failed on " + host
	case strings.HasPrefix(msg, "build bundle:"):
		return "Bundle error on " + host
	case strings.HasPrefix(msg, "mktemp:"):
		return "Storage error on " + host
	case strings.HasPrefix(msg, "unsafe remote directory:"):
		return "Invalid deploy path for " + host
	case strings.HasPrefix(msg, "dial "):
		return "SSH connection failed for " + host
	case strings.HasPrefix(msg, "release images:"):
		return "Release images unavailable on " + host
	case strings.HasPrefix(msg, "preflight:"):
		return "Preflight failed on " + host
	case strings.HasPrefix(msg, "pull:"):
		return "Image pull failed on " + host
	case strings.HasPrefix(msg, "runtime check:"):
		return "Runtime verification failed on " + host
	default:
		return "Deploy failed on " + host
	}
}
