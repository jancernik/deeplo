package service

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/state"
)

const runID = "1744660000-aabbccdd"

type syncBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (buffer *syncBuffer) Write(p []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.Write(p)
}

func (buffer *syncBuffer) String() string {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.String()
}

// Wires the store to a bus as the daemon does.
func newRunsService(t *testing.T) (*Service, *state.FileStore, string) {
	t.Helper()
	store := state.NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	bus := events.NewBus()
	store.SetRunObserver(bus.PublishRun)
	runsDir := t.TempDir()
	return New(Config{Store: store, RunsDir: runsDir, Events: bus, Logger: quietLogger()}), store, runsDir
}

func writeLine(t *testing.T, runsDir, line string) {
	t.Helper()
	runLog, err := runlog.Open(runsDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	runLog.Println(line)
	if err := runLog.Close(); err != nil {
		t.Fatal(err)
	}
}

func saveRun(t *testing.T, store *state.FileStore, status state.DeploymentStatus) {
	t.Helper()
	if err := store.SaveDeployment(&state.Deployment{ID: runID, Project: "web", Host: "vm-1", Status: status, QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func TestFollowRunLog_StreamsUntilRunFinishes(t *testing.T) {
	service, store, runsDir := newRunsService(t)
	saveRun(t, store, state.StatusPending)
	writeLine(t, runsDir, "Run: "+runID)

	var out syncBuffer
	type result struct {
		run *state.Deployment
		err error
	}
	done := make(chan result, 1)
	go func() {
		run, err := service.FollowRunLog(context.Background(), runID, &out)
		done <- result{run, err}
	}()

	saveRun(t, store, state.StatusRunning)
	writeLine(t, runsDir, "deploying")
	select {
	case got := <-done:
		t.Fatalf("follow returned while the run was running: %+v", got)
	case <-time.After(300 * time.Millisecond):
	}
	writeLine(t, runsDir, "Deploy succeeded")
	saveRun(t, store, state.StatusSuccess)

	select {
	case got := <-done:
		if got.err != nil || got.run == nil || got.run.Status != state.StatusSuccess {
			t.Fatalf("run=%+v err=%v", got.run, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not return after the run finished")
	}
	if want := "Run: " + runID + "\ndeploying\nDeploy succeeded\n"; out.String() != want {
		t.Errorf("log = %q, want %q", out.String(), want)
	}
}

func TestFollowRunLog_Errors(t *testing.T) {
	service, _, runsDir := newRunsService(t)
	if _, err := service.FollowRunLog(context.Background(), "nope", &bytes.Buffer{}); !errors.Is(err, runlog.ErrInvalidRunID) {
		t.Errorf("invalid id: %v", err)
	}
	if _, err := service.FollowRunLog(context.Background(), runID, &bytes.Buffer{}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unknown run: %v", err)
	}

	// A log without a record, as left by older versions, is printed as is.
	writeLine(t, runsDir, "legacy")
	var out bytes.Buffer
	run, err := service.FollowRunLog(context.Background(), runID, &out)
	if err != nil || run != nil || out.String() != "legacy\n" {
		t.Errorf("legacy log: run=%+v err=%v out=%q", run, err, out.String())
	}
}

func TestRun(t *testing.T) {
	service, store, _ := newRunsService(t)
	if _, err := service.Run("../x"); !errors.Is(err, runlog.ErrInvalidRunID) {
		t.Errorf("invalid id: %v", err)
	}
	if run, err := service.Run(runID); run != nil || err != nil {
		t.Errorf("missing run: %+v %v", run, err)
	}
	saveRun(t, store, state.StatusPending)
	if run, err := service.Run(runID); err != nil || run == nil || run.Status != state.StatusPending {
		t.Errorf("run = %+v, err = %v", run, err)
	}
}

// Every saved run record reaches subscribers, in order and as a snapshot.
func TestSubscribe_ReceivesRunUpdates(t *testing.T) {
	service, store, _ := newRunsService(t)
	subscription := service.Subscribe(4)
	defer subscription.Close()

	saveRun(t, store, state.StatusPending)
	saveRun(t, store, state.StatusRunning)

	for _, want := range []state.DeploymentStatus{state.StatusPending, state.StatusRunning} {
		select {
		case event := <-subscription.Events():
			if event.Type != events.TypeRun || event.Run.ID != runID || event.Run.Status != want {
				t.Errorf("event = %+v, want %s", event, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("no event for %s", want)
		}
	}
}
