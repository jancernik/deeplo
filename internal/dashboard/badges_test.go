package dashboard

import (
	"testing"

	"github.com/jancernik/deeplo/internal/service"
	"github.com/jancernik/deeplo/internal/state"
)

func TestTargetBadges(t *testing.T) {
	pausedBadge := map[service.TargetState]bool{
		service.StateRolledBack: false, service.StateQueued: false, service.StateDeploying: false,
		service.StateFailed: true, service.StateInSync: true, service.StateOutOfDate: true, service.StateNotDeployed: true,
	}
	for targetState, want := range pausedBadge {
		badges := targetBadges(service.TargetStatus{State: targetState, Held: true})
		if got := len(badges) == 2 && badges[1].Label == "paused"; got != want {
			t.Errorf("%s: paused badge = %v, want %v", targetState, got, want)
		}
		for _, shown := range badges {
			if shown.Tip == "" {
				t.Errorf("%s: badge %s has no tip", targetState, shown.Label)
			}
		}
		if got := targetBadges(service.TargetStatus{State: targetState}); len(got) != 1 {
			t.Errorf("%s: badges without a pause = %v", targetState, got)
		}
	}
}

func TestRunBadgeHasTip(t *testing.T) {
	for _, status := range []state.DeploymentStatus{state.StatusPending, state.StatusRunning, state.StatusSuccess,
		state.StatusFailed, state.StatusSkipped, state.StatusCancelled} {
		if runBadge(status).Tip == "" {
			t.Errorf("%s has no tip", status)
		}
	}
}
