package dashboard

import (
	"strings"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/service"
	"github.com/jancernik/deeplo/internal/state"
)

// A colored label with an explanation shown on hover, focus and tap.
type badge struct{ Label, Class, Tip string }

var targetTips = map[service.TargetState]string{
	service.StateInSync:      "Up to date. No newer commits affect this project.",
	service.StateOutOfDate:   "Newer commits affect this project and are not deployed yet.",
	service.StateQueued:      "A run is waiting to start.",
	service.StateDeploying:   "A run is in progress.",
	service.StateFailed:      "The last run failed. Open it to see why.",
	service.StateNotDeployed: "Nothing has been deployed here yet.",
	service.StateRolledBack:  "An earlier release is deployed. Automatic deploys are paused until the next manual deploy.",
}

var runTips = map[state.DeploymentStatus]string{
	state.StatusPending:   "The run is waiting to start.",
	state.StatusRunning:   "The run is in progress.",
	state.StatusSuccess:   "The run finished successfully.",
	state.StatusFailed:    "The run failed. Its page shows the error.",
	state.StatusSkipped:   "The run was not needed. Its page shows why.",
	state.StatusCancelled: "The run was cancelled before it started. Its page shows why.",
}

var containerTips = map[string]string{
	"running":    "The container is running.",
	"unhealthy":  "The container is running, but its health check fails.",
	"exited":     "The container has stopped. Its status shows the exit code.",
	"restarting": "The container stopped and Docker is restarting it.",
	"created":    "The container was created but has not started.",
	"paused":     "The container is paused in Docker.",
	"dead":       "Docker could not remove the container completely.",
}

// Returns the state of target, and whether its automatic deploys are paused when the
// state does not say so. A rolled-back state implies the pause, and a queued or
// running rollback soon ends in a state that shows it.
func targetBadges(target service.TargetStatus) []badge {
	badges := []badge{{string(target.State), string(target.State), targetTips[target.State]}}
	switch target.State {
	case service.StateRolledBack, service.StateQueued, service.StateDeploying:
		return badges
	}
	if target.Held {
		badges = append(badges, badge{"paused", "paused", "Automatic deploys are paused after a rollback. Deploy to resume them."})
	}
	return badges
}

func runBadge(status state.DeploymentStatus) badge {
	return badge{string(status), string(status), runTips[status]}
}

func containerBadge(container compose.ServiceStatus) badge {
	label := container.State
	if strings.EqualFold(container.Health, "unhealthy") {
		label = "unhealthy"
	}
	class := "skipped"
	switch {
	case container.Problem() != "":
		class = "failed"
	case strings.EqualFold(container.State, "running"):
		class = "success"
	}
	return badge{label, class, containerTips[strings.ToLower(label)]}
}
