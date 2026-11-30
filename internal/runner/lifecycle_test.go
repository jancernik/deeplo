package runner_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/runner"
)

func blockingJob(id, project, host string, started chan<- struct{}, release <-chan struct{}) runner.Job {
	return runner.Job{
		ID: id, Project: project, Host: host,
		DeployFunc: func(context.Context) error {
			started <- struct{}{}
			<-release
			return nil
		},
	}
}

// A backlog on one host must not consume the global worker slots: a job for
// another host starts while the busy host's queued job is still waiting.
func TestRunner_BusyHostDoesNotStarveOtherHosts(t *testing.T) {
	r := newRunner(t, runner.Config{MaxWorkers: 2, MaxHostConcurrency: 1})
	release := make(chan struct{})
	defer close(release)

	firstStarted := make(chan struct{}, 1)
	if err := r.Submit(context.Background(), blockingJob("a1", "p1", "host-a", firstStarted, release)); err != nil {
		t.Fatal(err)
	}
	waitCh(t, firstStarted, "a1 started")

	// Several jobs queue on host-a. With the old ordering each would grab a
	// global slot before waiting on the host, leaving none for host-b.
	for i := range 3 {
		job := blockingJob(fmt.Sprintf("a%d", i+2), fmt.Sprintf("p%d", i+2), "host-a", make(chan struct{}, 1), release)
		if err := r.Submit(context.Background(), job); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)

	otherStarted := make(chan struct{}, 1)
	if err := r.Submit(context.Background(), blockingJob("b1", "p9", "host-b", otherStarted, release)); err != nil {
		t.Fatal(err)
	}
	waitCh(t, otherStarted, "host-b job started while host-a is busy")
}

// A job still waiting for a slot when Stop is called never starts, even once
// the slot frees up, and reports an error through OnComplete.
func TestRunner_NoJobStartsAfterStop(t *testing.T) {
	for attempt := range 10 {
		r := runner.New(runner.Config{MaxWorkers: 4, MaxHostConcurrency: 1}, slog.Default())
		r.Start()

		release := make(chan struct{})
		started := make(chan struct{}, 1)
		if err := r.Submit(context.Background(), blockingJob("first", "p1", "h", started, release)); err != nil {
			t.Fatal(err)
		}
		waitCh(t, started, "first started")

		var waiterRan atomic.Bool
		waiterDone := make(chan error, 1)
		if err := r.Submit(context.Background(), runner.Job{
			ID: "waiter", Project: "p2", Host: "h",
			DeployFunc: func(context.Context) error { waiterRan.Store(true); return nil },
			OnComplete: func(result runner.Result) { waiterDone <- result.Err },
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)

		stopped := make(chan struct{})
		go func() { r.Stop(); close(stopped) }()
		time.Sleep(10 * time.Millisecond)
		close(release)
		waitCh(t, stopped, "stop returned")

		if waiterRan.Load() {
			t.Fatalf("attempt %d: a waiting job started after Stop", attempt)
		}
		select {
		case err := <-waiterDone:
			if err == nil {
				t.Fatalf("attempt %d: waiter completed without an error", attempt)
			}
		case <-time.After(waitTimeout):
			t.Fatalf("attempt %d: waiter OnComplete not called", attempt)
		}
	}
}

// Jobs still in the queue when Stop runs never execute but must report back,
// so callers can settle the records they created at submit time.
func TestRunner_StopCompletesQueuedJobs(t *testing.T) {
	r := runner.New(runner.Config{MaxWorkers: 1, MaxHostConcurrency: 1}, slog.Default())
	// Not started: every submitted job stays in the queue.

	var mutex sync.Mutex
	var errs []error
	for i := range 3 {
		if err := r.Submit(context.Background(), runner.Job{
			ID: fmt.Sprintf("j%d", i), Project: "p", Host: "h",
			DeployFunc: func(context.Context) error { t.Error("queued job ran"); return nil },
			OnComplete: func(result runner.Result) {
				mutex.Lock()
				errs = append(errs, result.Err)
				mutex.Unlock()
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	r.Stop()

	mutex.Lock()
	defer mutex.Unlock()
	if len(errs) != 3 {
		t.Fatalf("OnComplete called %d times, want 3", len(errs))
	}
	for _, err := range errs {
		if err == nil || err.Error() != "runner stopped" {
			t.Errorf("err = %v, want runner stopped", err)
		}
	}
}

// A job waiting on its project lock aborts promptly when the runner stops,
// without waiting for the job holding the lock.
func TestRunner_StopAbortsProjectLockWait(t *testing.T) {
	r := runner.New(runner.Config{MaxWorkers: 4, MaxHostConcurrency: 4}, slog.Default())
	r.Start()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	if err := r.Submit(context.Background(), blockingJob("holder", "p", "h", started, release)); err != nil {
		t.Fatal(err)
	}
	waitCh(t, started, "holder started")

	waiterDone := make(chan error, 1)
	if err := r.Submit(context.Background(), runner.Job{
		ID: "waiter", Project: "p", Host: "h",
		DeployFunc: func(context.Context) error { return nil },
		OnComplete: func(result runner.Result) { waiterDone <- result.Err },
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	go r.Stop()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) && (err == nil || err.Error() != "acquire project lock: runner stopped") {
			t.Errorf("err = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter kept waiting on the project lock after Stop")
	}
	close(release)
}
