// Package service implements the daemon operations exposed to operators:
// inspecting deployment state and logs, observing hosts, and queuing deploys.
// The admin API is a thin adapter over it, and other front ends can reuse it.
package service

import (
	"context"
	"io"
	"log/slog"

	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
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

	// Returns the local mirror's head for a repo branch.
	MirrorHead func(repoURL, branch string) (string, bool)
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
}

func New(options Config) *Service {
	return &Service{options: options}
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

// Reloads the deploy config from its source.
func (service *Service) Reload(ctx context.Context) error {
	if service.options.Reload == nil {
		return nil
	}
	return service.options.Reload(ctx)
}
