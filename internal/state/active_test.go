package state

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestActiveRuns_TracksPendingAndRunningUntilFinished(t *testing.T) {
	store := NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	queuedAt := time.Now().UTC()
	first := &Deployment{ID: NewID(), Project: "web", Host: "vm-1", Status: StatusPending, QueuedAt: queuedAt}
	second := &Deployment{ID: NewID(), Project: "api", Host: "vm-1", Status: StatusPending, QueuedAt: queuedAt.Add(time.Second)}
	for _, run := range []*Deployment{second, first} {
		if err := store.SaveDeployment(run); err != nil {
			t.Fatal(err)
		}
	}
	first.Status = StatusRunning
	if err := store.SaveDeployment(first); err != nil {
		t.Fatal(err)
	}

	active := store.ActiveRuns()
	if len(active) != 2 || active[0].ID != first.ID || active[0].Status != StatusRunning || active[1].ID != second.ID {
		t.Fatalf("active = %+v, want first (running) then second", active)
	}
	active[0].Status = StatusFailed
	if store.ActiveRuns()[0].Status != StatusRunning {
		t.Error("callers must get copies")
	}

	first.Status = StatusSuccess
	second.Status = StatusCancelled
	for _, run := range []*Deployment{first, second} {
		if err := store.SaveDeployment(run); err != nil {
			t.Fatal(err)
		}
	}
	if active := store.ActiveRuns(); len(active) != 0 {
		t.Errorf("finished runs still active: %+v", active)
	}
}

// Retention cleanup can delete a run while history is listed. That run is
// skipped, not reported as unreadable.
func TestListDeployments_SkipsRunRemovedDuringScan(t *testing.T) {
	store := NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveDeployment(newTestDeployment("web", "vm-1")); err != nil {
		t.Fatal(err)
	}
	// Listed by the scan but fails to open, like a file removed meanwhile.
	gone := filepath.Join(store.dataPath, "history", "runs", "1700000000-deadbeef.json")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), gone); err != nil {
		t.Fatal(err)
	}

	runs, err := store.ListDeployments("", "", 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%d err=%v", len(runs), err)
	}
}

// Listing history while runs are saved must neither race nor return torn records.
func TestListDeployments_ConcurrentWithSaves(t *testing.T) {
	store := NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	var waitGroup sync.WaitGroup
	waitGroup.Go(func() {
		for range 200 {
			if err := store.SaveDeployment(newTestDeployment("web", "vm-1")); err != nil {
				t.Error(err)
			}
		}
	})
	waitGroup.Go(func() {
		for range 50 {
			if _, err := store.ListDeployments("", "", 0); err != nil {
				t.Error(err)
			}
		}
	})
	waitGroup.Wait()
}
