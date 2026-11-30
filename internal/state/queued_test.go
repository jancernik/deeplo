package state

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func newQueuedDeployment(project, host string, queuedAt time.Time) *Deployment {
	return &Deployment{
		ID:        NewID(),
		Project:   project,
		Host:      host,
		CommitSha: "def5678",
		Branch:    "main",
		Status:    StatusPending,
		QueuedAt:  queuedAt,
	}
}

// The latest index drives dedupe, resume baselines and `deploys state`, so a
// run that never reached the host must not replace the last real deployment.
func TestSaveDeployment_UnexecutedRunsStayOutOfLatestIndex(t *testing.T) {
	for _, status := range []DeploymentStatus{StatusPending, StatusSkipped, StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			store := newTestStore(t)
			executed := newTestDeployment("app", "h1")
			if err := store.SaveDeployment(executed); err != nil {
				t.Fatal(err)
			}

			queued := newQueuedDeployment("app", "h1", time.Now().UTC().Add(time.Minute))
			queued.Status = status
			if err := store.SaveDeployment(queued); err != nil {
				t.Fatal(err)
			}

			latest, err := store.GetLatestDeployment("app", "h1")
			if err != nil || latest == nil || latest.ID != executed.ID {
				t.Fatalf("latest = %+v (err %v), want the executed run %s", latest, err, executed.ID)
			}
			got, err := store.GetDeployment(queued.ID)
			if err != nil || got == nil || got.Status != status {
				t.Fatalf("history record = %+v (err %v)", got, err)
			}
		})
	}
}

func TestSaveDeployment_FirstUnexecutedRunCreatesNoLatest(t *testing.T) {
	store := newTestStore(t)
	if err := store.SaveDeployment(newQueuedDeployment("app", "h1", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if latest, _ := store.GetLatestDeployment("app", "h1"); latest != nil {
		t.Fatalf("pending run became latest: %+v", latest)
	}
	if all, _ := store.ListLatestDeployments(); len(all) != 0 {
		t.Fatalf("latest deployments = %+v", all)
	}
}

func TestSaveDeployment_PendingToRunningBecomesLatest(t *testing.T) {
	store := newTestStore(t)
	run := newQueuedDeployment("app", "h1", time.Now().UTC())
	if err := store.SaveDeployment(run); err != nil {
		t.Fatal(err)
	}
	run.Status = StatusRunning
	run.StartedAt = time.Now().UTC()
	if err := store.SaveDeployment(run); err != nil {
		t.Fatal(err)
	}
	latest, _ := store.GetLatestDeployment("app", "h1")
	if latest == nil || latest.ID != run.ID || latest.Status != StatusRunning {
		t.Fatalf("latest = %+v", latest)
	}
}

// History is ordered by queue time, falling back to start time for records
// written before queue tracking, so pending runs sort with everything else.
func TestListDeployments_OrdersByQueueOrStartTime(t *testing.T) {
	store := newTestStore(t)
	base := time.Now().UTC()

	legacy := newTestDeployment("app", "h1")
	legacy.StartedAt = base.Add(-2 * time.Minute)
	queuedThenStarted := newQueuedDeployment("app", "h1", base.Add(-time.Minute))
	queuedThenStarted.Status = StatusSuccess
	queuedThenStarted.StartedAt = base.Add(5 * time.Minute)
	pending := newQueuedDeployment("app", "h1", base)

	for _, deployment := range []*Deployment{pending, legacy, queuedThenStarted} {
		if err := store.SaveDeployment(deployment); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := store.ListDeployments("", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 || runs[0].ID != pending.ID || runs[1].ID != queuedThenStarted.ID || runs[2].ID != legacy.ID {
		t.Fatalf("order = %s, %s, %s", runs[0].ID, runs[1].ID, runs[2].ID)
	}
}

func TestGetDeployment(t *testing.T) {
	store := newTestStore(t)
	run := newTestDeployment("app", "h1")
	if err := store.SaveDeployment(run); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetDeployment(run.ID); err != nil || got == nil || got.ID != run.ID {
		t.Fatalf("got %+v, err %v", got, err)
	}
	if got, err := store.GetDeployment("1700000000-00000000"); err != nil || got != nil {
		t.Fatalf("missing run: got %+v, err %v", got, err)
	}
	if _, err := store.GetDeployment("../state/projects"); err == nil {
		t.Fatal("expected an error for a malformed ID")
	}
}

// A pending run has not started, so its JSON omits started_at.
func TestDeploymentJSON_PendingOmitsStartedAt(t *testing.T) {
	data, err := json.Marshal(newQueuedDeployment("app", "h1", time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "started_at") || !strings.Contains(string(data), "queued_at") {
		t.Errorf("json = %s", data)
	}
	executed, _ := json.Marshal(newTestDeployment("app", "h1"))
	if !strings.Contains(string(executed), "started_at") || strings.Contains(string(executed), "queued_at") {
		t.Errorf("executed json = %s", executed)
	}
}

func TestRecoverInterruptedRuns_CancelsPendingRuns(t *testing.T) {
	store := newTestStore(t)
	previous := newTestDeployment("app", "h1")
	pending := newQueuedDeployment("app", "h1", time.Now().UTC())
	for _, deployment := range []*Deployment{previous, pending} {
		if err := store.SaveDeployment(deployment); err != nil {
			t.Fatal(err)
		}
	}

	failed, cancelled, err := store.RecoverInterruptedRuns()
	if err != nil || failed != 0 || cancelled != 1 {
		t.Fatalf("failed=%d cancelled=%d err=%v", failed, cancelled, err)
	}
	got, _ := store.GetDeployment(pending.ID)
	if got.Status != StatusCancelled || got.CompletedAt == nil || !strings.Contains(got.Error, "before the deploy started") {
		t.Errorf("pending after recovery = %+v", got)
	}
	if latest, _ := store.GetLatestDeployment("app", "h1"); latest.ID != previous.ID || latest.Status != StatusSuccess {
		t.Errorf("recovery must keep the last executed deployment as latest, got %+v", latest)
	}
}

// A running run shadowed in the index, or one whose index write was lost,
// must still be settled from its history file.
func TestRecoverInterruptedRuns_SettlesRunningRunsMissingFromIndex(t *testing.T) {
	store := newTestStore(t)
	running := newTestDeployment("app", "h1")
	running.Status = StatusRunning
	if err := writeJSON(store.runFilePath(running.ID), running); err != nil {
		t.Fatal(err)
	}

	failed, cancelled, err := store.RecoverInterruptedRuns()
	if err != nil || failed != 1 || cancelled != 0 {
		t.Fatalf("failed=%d cancelled=%d err=%v", failed, cancelled, err)
	}
	if got, _ := store.GetDeployment(running.ID); got.Status != StatusFailed {
		t.Errorf("status = %q, want failed", got.Status)
	}
}

// The index and the history file must agree after recovery.
func TestRecoverInterruptedRuns_IndexMatchesHistory(t *testing.T) {
	store := newTestStore(t)
	running := newTestDeployment("app", "h1")
	running.Status = StatusRunning
	if err := store.SaveDeployment(running); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RecoverInterruptedRuns(); err != nil {
		t.Fatal(err)
	}
	latest, _ := store.GetLatestDeployment("app", "h1")
	history, _ := store.GetDeployment(running.ID)
	if latest.Status != StatusFailed || history.Status != StatusFailed || latest.Error != history.Error ||
		!latest.CompletedAt.Equal(*history.CompletedAt) {
		t.Errorf("index %+v vs history %+v", latest, history)
	}
}

// The index may reference a run whose file was removed by retention.
func TestRecoverInterruptedRuns_RunningInIndexWithoutHistoryFile(t *testing.T) {
	store := newTestStore(t)
	running := newTestDeployment("app", "h1")
	running.Status = StatusRunning
	if err := store.SaveDeployment(running); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.runFilePath(running.ID)); err != nil {
		t.Fatal(err)
	}
	failed, _, err := store.RecoverInterruptedRuns()
	if err != nil || failed != 1 {
		t.Fatalf("failed=%d err=%v", failed, err)
	}
	if latest, _ := store.GetLatestDeployment("app", "h1"); latest.Status != StatusFailed {
		t.Errorf("latest status = %q", latest.Status)
	}
}

func TestRecoverInterruptedRuns_IsIdempotent(t *testing.T) {
	store := newTestStore(t)
	if err := store.SaveDeployment(newQueuedDeployment("app", "h1", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RecoverInterruptedRuns(); err != nil {
		t.Fatal(err)
	}
	failed, cancelled, err := store.RecoverInterruptedRuns()
	if err != nil || failed != 0 || cancelled != 0 {
		t.Fatalf("second pass changed records: failed=%d cancelled=%d err=%v", failed, cancelled, err)
	}
}
