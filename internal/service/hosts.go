package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/ssh"
)

const (
	containersTimeout = 30 * time.Second
	probeTimeout      = 10 * time.Second
)

// Observed compose state of the projects configured on one host.
type HostContainers struct {
	Host     string
	Err      error
	Projects []ProjectContainers
}

type ProjectContainers struct {
	Project  string
	Err      error
	Services []compose.ServiceStatus
}

type HostProbe struct {
	Host    string
	Address string
	Err     error
}

// Connects to every host with configured projects and runs docker compose ps
// for each project, one SSH connection per host, all hosts in parallel.
func (service *Service) Containers(ctx context.Context) []HostContainers {
	deployConfig := service.options.GetConfig()

	type hostWork struct {
		host     config.Host
		projects []config.Project
	}
	hostByName := deployConfig.HostIndex()
	work := make(map[string]*hostWork)
	var hostOrder []string
	for _, project := range deployConfig.Projects {
		for _, hostName := range project.Targets {
			if _, exists := work[hostName]; !exists {
				host, ok := hostByName[hostName]
				if !ok {
					continue
				}
				work[hostName] = &hostWork{host: host}
				hostOrder = append(hostOrder, hostName)
			}
			work[hostName].projects = append(work[hostName].projects, project)
		}
	}

	results := make([]HostContainers, len(hostOrder))
	var waitGroup sync.WaitGroup
	for index, hostName := range hostOrder {
		waitGroup.Go(func() {
			results[index] = service.hostContainers(ctx, work[hostName].host, work[hostName].projects)
		})
	}
	waitGroup.Wait()
	return results
}

func (service *Service) hostContainers(ctx context.Context, host config.Host, projects []config.Project) HostContainers {
	ctx, cancel := context.WithTimeout(ctx, containersTimeout)
	defer cancel()

	conn, err := service.options.Dialer.Dial(ctx, engine.HostDialConfig(service.options.Env, host))
	if err != nil {
		return HostContainers{Host: host.Name, Err: fmt.Errorf("SSH dial: %w", err)}
	}
	defer func() { _ = conn.Close() }()

	result := HostContainers{Host: host.Name}
	for _, project := range projects {
		executor := compose.NewExecutor(conn, config.RemoteDir(host, project), project.Name, service.options.Logger)
		services, err := executor.Ps(ctx, project.ComposeFiles)
		result.Projects = append(result.Projects, ProjectContainers{Project: project.Name, Err: err, Services: services})
	}
	return result
}

// Checks SSH connectivity to every configured host in parallel.
func (service *Service) Probe(ctx context.Context) []HostProbe {
	hosts := service.options.GetConfig().Hosts
	results := make([]HostProbe, len(hosts))
	var waitGroup sync.WaitGroup
	for index, host := range hosts {
		waitGroup.Go(func() {
			results[index] = HostProbe{Host: host.Name, Address: host.Address, Err: service.probeHost(ctx, host)}
		})
	}
	waitGroup.Wait()
	return results
}

func (service *Service) probeHost(ctx context.Context, host config.Host) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	conn, err := service.options.Dialer.Dial(ctx, engine.HostDialConfig(service.options.Env, host))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return ssh.Probe(ctx, conn)
}
