package compose

import (
	"fmt"
	"io"
	"strings"
)

type DeployOptions struct {
	ComposeFiles []string
	PersistFiles []string
	// Receives the output of `docker compose up` as it is produced, when set.
	Output io.Writer
}

type DeployResult struct {
	Services []ServiceStatus
}

// One row from `docker compose ps --format json`.
type ServiceStatus struct {
	ID         string      `json:"ID"`
	Name       string      `json:"Name"`
	Command    string      `json:"Command"`
	Project    string      `json:"Project"`
	Service    string      `json:"Service"`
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
