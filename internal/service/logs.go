package service

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
)

// Upper bound for the SSH dial of a logs request. A followed log has no other limit.
const logsDialTimeout = 30 * time.Second

// Compose service names, which also keeps a name from being read as a flag.
var validServiceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// Selects the container logs of a project on one host.
type LogsRequest struct {
	Project string
	// May be empty when the project has a single target.
	Host     string
	Services []string
	// Lines per container: "all" or a number, all when empty.
	Tail   string
	Follow bool
}

// Reports a logs request with an unknown project or host, or an invalid option.
type RequestError struct{ message string }

func (err *RequestError) Error() string { return err.message }

func requestError(format string, args ...any) error {
	return &RequestError{message: fmt.Sprintf(format, args...)}
}

// Writes the container logs selected by request to w as they arrive. With
// Follow it runs until ctx ends or the containers stop.
func (service *Service) Logs(ctx context.Context, request LogsRequest, w io.Writer) error {
	project, host, err := service.logsTarget(request)
	if err != nil {
		return err
	}
	if request.Tail != "" && request.Tail != "all" {
		if lines, err := strconv.Atoi(request.Tail); err != nil || lines < 0 {
			return requestError("tail must be \"all\" or a number of lines")
		}
	}
	for _, name := range request.Services {
		if !validServiceName.MatchString(name) {
			return requestError("invalid service name %q", name)
		}
	}

	dialCtx, cancel := context.WithTimeout(ctx, logsDialTimeout)
	conn, err := service.options.Dialer.Dial(dialCtx, engine.HostDialConfig(service.options.Env, host))
	cancel()
	if err != nil {
		return fmt.Errorf("SSH dial %s: %w", host.Name, err)
	}
	defer func() { _ = conn.Close() }()

	executor := compose.NewExecutor(conn, config.RemoteDir(host, project), project.Name, service.options.Logger)
	return executor.Logs(ctx, project.ComposeFiles, compose.LogsOptions{
		Services: request.Services,
		Tail:     request.Tail,
		Follow:   request.Follow,
	}, w)
}

func (service *Service) logsTarget(request LogsRequest) (config.Project, config.Host, error) {
	deployConfig := service.options.GetConfig()
	project, ok := deployConfig.ProjectIndex()[request.Project]
	if !ok {
		return config.Project{}, config.Host{}, requestError("project %q not found", request.Project)
	}
	hostName := request.Host
	if hostName == "" {
		switch len(project.Targets) {
		case 0:
			return config.Project{}, config.Host{}, requestError("project %q has no configured targets", project.Name)
		case 1:
			hostName = project.Targets[0]
		default:
			return config.Project{}, config.Host{}, requestError("project %q runs on several hosts (%s), choose one",
				project.Name, strings.Join(project.Targets, ", "))
		}
	}
	if !slices.Contains(project.Targets, hostName) {
		return config.Project{}, config.Host{}, requestError("host %q is not a target of project %q", hostName, project.Name)
	}
	host, ok := deployConfig.HostIndex()[hostName]
	if !ok {
		return config.Project{}, config.Host{}, requestError("host %q not found", hostName)
	}
	return project, host, nil
}
