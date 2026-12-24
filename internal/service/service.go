// Package service implements the daemon operations exposed to operators:
// inspecting deployment state and logs, observing hosts, and queuing deploys.
// The admin API is a thin adapter over it, and other front ends can reuse it.
package service

import (
	"context"
	"io"
	"log/slog"
	"sync"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/ssh"
	"github.com/jancernik/deeplo/internal/state"
)

type Config struct {
	Env       *bootstrap.Config
	GetConfig func() *config.Config
	Store     *state.FileStore
	RunsDir   string
	Dialer    ssh.Dialer
	// Carries run updates from the store. Without one, nothing is published
	// and log followers rely on polling.
	Events *events.Bus

	// Returns the local mirror's head for a repo branch.
	MirrorHead func(repoURL, branch string) (string, bool)
	// Asks the remote for the head of a repo branch.
	RemoteHead func(ctx context.Context, repoURL, branch string) (string, error)
	// Lists the files that differ between two commits in the local mirror.
	DiffFiles func(ctx context.Context, repoURL, branch, from, to string) ([]string, error)
	// Queues the deploy runs for an event.
	Dispatch func(ctx context.Context, event planner.RepoEvent) []engine.QueuedRun
	// Reloads the deploy config from its source.
	Reload func(ctx context.Context) error

	// Scopes queued deploys, which outlive the request that started them.
	DeployCtx context.Context
	Logger    *slog.Logger
}

type Service struct {
	options Config

	diffMutex sync.Mutex
	diffs     map[diffKey][]string
}

func New(options Config) *Service {
	if options.Events == nil {
		options.Events = events.NewBus()
	}
	return &Service{options: options, diffs: make(map[diffKey][]string)}
}

// Returns the latest recorded deployment per project-host pair.
func (service *Service) LatestDeployments() ([]*state.Deployment, error) {
	return service.options.Store.ListLatestDeployments()
}

// Returns recorded runs, newest first, optionally filtered. limit <= 0 means all.
func (service *Service) Runs(project, host string, limit int) ([]*state.Deployment, error) {
	return service.options.Store.ListDeployments(project, host, limit)
}

// Opens the log of run id. Returns runlog.ErrInvalidRunID for a malformed ID
// and an error wrapping fs.ErrNotExist when there is no log.
func (service *Service) OpenRunLog(id string) (io.ReadCloser, error) {
	return runlog.OpenFile(service.options.RunsDir, id)
}

// Returns run id, or nil when there is none. Returns runlog.ErrInvalidRunID
// for a malformed ID.
func (service *Service) Run(id string) (*state.Deployment, error) {
	if !state.ValidRunID.MatchString(id) {
		return nil, runlog.ErrInvalidRunID
	}
	return service.options.Store.GetDeployment(id)
}

// Subscribes to daemon events with room for buffer pending ones. The caller
// must Close the subscription.
func (service *Service) Subscribe(buffer int) *events.Subscription {
	return service.options.Events.Subscribe(buffer)
}

// Writes the log of run id to w as it is written and returns the run once it
// has finished and its whole log is copied. A run without a record is treated
// as finished and returns nil. Errors match OpenRunLog.
func (service *Service) FollowRunLog(ctx context.Context, id string, w io.Writer) (*state.Deployment, error) {
	subscription := service.Subscribe(16)
	defer subscription.Close()
	wake := make(chan struct{}, 1)
	go func() {
		for event := range subscription.Events() {
			if event.Run != nil && event.Run.ID == id {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()

	var run *state.Deployment
	finished := func() (bool, error) {
		var err error
		run, err = service.Run(id)
		if err != nil {
			return false, err
		}
		return run == nil || run.Status.Terminal(), nil
	}
	if err := runlog.Follow(ctx, service.options.RunsDir, id, w, wake, finished); err != nil {
		return nil, err
	}
	return run, nil
}

// Reloads the deploy config from its source.
func (service *Service) Reload(ctx context.Context) error {
	if service.options.Reload == nil {
		return nil
	}
	return service.options.Reload(ctx)
}
