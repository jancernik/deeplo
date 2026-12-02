package state

import (
	"testing"
	"time"
)

// Observers get a snapshot of each saved record, after the latest index is
// updated, and nothing for a save that failed.
func TestSetRunObserver(t *testing.T) {
	store := NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	var seen []*Deployment
	var latestAtNotify []*Deployment
	store.SetRunObserver(func(run *Deployment) {
		seen = append(seen, run)
		latest, _ := store.readLatestDeploymentByKey(indexKeyForProjectHost(run.Project, run.Host))
		latestAtNotify = append(latestAtNotify, latest)
	})

	run := newTestDeployment("web", "vm-1")
	run.Status = StatusRunning
	if err := store.SaveDeployment(run); err != nil {
		t.Fatal(err)
	}
	completedAt := time.Now().UTC()
	run.Status, run.CompletedAt = StatusSuccess, &completedAt
	if err := store.SaveDeployment(run); err != nil {
		t.Fatal(err)
	}
	*run.CompletedAt = time.Time{}
	if err := store.SaveDeployment(&Deployment{ID: "bad/id"}); err == nil {
		t.Fatal("expected the invalid record to fail")
	}

	if len(seen) != 2 || seen[0].Status != StatusRunning || seen[1].Status != StatusSuccess {
		t.Fatalf("seen = %+v", seen)
	}
	if seen[0] == run || seen[1].CompletedAt.IsZero() {
		t.Error("observer must get a copy the caller cannot change")
	}
	if latestAtNotify[1] == nil || latestAtNotify[1].Status != StatusSuccess {
		t.Errorf("latest index at notify = %+v, want already updated", latestAtNotify[1])
	}
}

func TestTerminal(t *testing.T) {
	for status, want := range map[DeploymentStatus]bool{
		StatusPending: false, StatusRunning: false,
		StatusSuccess: true, StatusFailed: true, StatusSkipped: true, StatusCancelled: true,
	} {
		if status.Terminal() != want {
			t.Errorf("%s.Terminal() = %v", status, !want)
		}
	}
}

func TestSetRepoObserver(t *testing.T) {
	store := NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	var seen []*RepoState
	store.SetRepoObserver(func(repo *RepoState) { seen = append(seen, repo) })

	repo := &RepoState{Repo: "infra", Branch: "main", LastSeenSha: "abc"}
	if err := store.SaveRepoState(repo); err != nil {
		t.Fatal(err)
	}
	repo.LastSeenSha = "changed after save"
	if len(seen) != 1 || seen[0].LastSeenSha != "abc" || seen[0].UpdatedAt.IsZero() {
		t.Errorf("seen = %+v, want a stamped copy of the saved state", seen)
	}
}
