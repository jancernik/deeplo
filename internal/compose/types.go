package compose

import (
	"fmt"
	"io"
	"strings"
	"time"
)

type DeployOptions struct {
	ComposeFiles []string
	PersistFiles []string
	// Pulls newer images before the swap, so a failed pull leaves the host unchanged.
	Pull bool
	// Runs each service from the given image, by service name, without pulling or building.
	PinnedImages map[string]string
	// Receives the output of `docker compose pull` as it is produced, when set.
	PullOutput io.Writer
	// Receives the output of `docker compose up` as it is produced, when set.
	Output io.Writer
	// How long to wait for health checks to leave the starting state. Zero skips the wait.
	HealthTimeout time.Duration
	// Receives the progress of the health check wait, when set.
	HealthOutput io.Writer
}

type DeployResult struct {
	Services []ServiceStatus
	// Set on pull deploys when the images before and after are known.
	Images *ImageReport
}

// The containers whose image changed in a deploy.
type ImageReport struct {
	Changed []ImageChange
}

type ImageChange struct {
	Container string
	Image     string // repository:tag
	From      string // previous image ID, empty for a new container
	To        string
}

// One row from `docker compose images --format json`.
type ContainerImage struct {
	ID            string `json:"ID"`
	ContainerName string `json:"ContainerName"`
	Repository    string `json:"Repository"`
	Tag           string `json:"Tag"`
}

type LogsOptions struct {
	Services []string // all services when empty
	Tail     string   // lines per container: "all" or a number, all when empty
	Follow   bool
}

// One row from `docker compose ps --format json`.
type ServiceStatus struct {
	ID         string      `json:"ID"`
	Name       string      `json:"Name"`
	Command    string      `json:"Command"`
	Project    string      `json:"Project"`
	Service    string      `json:"Service"`
	Image      string      `json:"Image"`
	State      string      `json:"State"`
	Status     string      `json:"Status"`
	Health     string      `json:"Health"`
	ExitCode   int         `json:"ExitCode"`
	Publishers []Publisher `json:"Publishers"`
}

type Publisher struct {
	URL           string `json:"URL"`
	TargetPort    int    `json:"TargetPort"`
	PublishedPort int    `json:"PublishedPort"`
	Protocol      string `json:"Protocol"`
}

// Returns why the container counts as failed, or "" when it runs or exited with code 0.
func (service ServiceStatus) Problem() string {
	switch {
	case strings.EqualFold(service.State, "running"):
		if strings.EqualFold(service.Health, "unhealthy") {
			return "is unhealthy"
		}
		return ""
	case strings.EqualFold(service.State, "exited"):
		if service.ExitCode == 0 {
			return ""
		}
		return fmt.Sprintf("exited with code %d", service.ExitCode)
	default:
		return fmt.Sprintf("is in state %q (expected running)", service.State)
	}
}
