package runlog_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/runlog"
)

const followID = "1744660000-aabbccdd"

type lockedBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (buffer *lockedBuffer) Write(p []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.Write(p)
}

func (buffer *lockedBuffer) String() string {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.String()
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func appendLog(t *testing.T, dir, text string) {
	t.Helper()
	runLog, err := runlog.Open(dir, followID)
	if err != nil {
		t.Fatal(err)
	}
	runLog.Println(text)
	if err := runLog.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFollow_FinishedRunCopiesLogAndReturns(t *testing.T) {
	dir := t.TempDir()
	appendLog(t, dir, "one")
	var out bytes.Buffer
	err := runlog.Follow(context.Background(), dir, followID, &out, nil, func() (bool, error) { return true, nil })
	if err != nil || out.String() != "one\n" {
		t.Fatalf("err=%v out=%q", err, out.String())
	}
}

// Lines written while following are streamed, and the lines written just
// before the run finishes are not cut off.
func TestFollow_StreamsUntilFinished(t *testing.T) {
	dir := t.TempDir()
	appendLog(t, dir, "header")
	var finished atomic.Bool
	wake := make(chan struct{}, 1)
	var out lockedBuffer
	result := make(chan error, 1)
	go func() {
		result <- runlog.Follow(context.Background(), dir, followID, &out, wake, func() (bool, error) { return finished.Load(), nil })
	}()

	waitFor(t, func() bool { return out.String() == "header\n" })
	appendLog(t, dir, "step")
	wake <- struct{}{}
	waitFor(t, func() bool { return out.String() == "header\nstep\n" })

	appendLog(t, dir, "last line")
	finished.Store(true)
	wake <- struct{}{}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "header\nstep\nlast line\n" {
		t.Errorf("out = %q", got)
	}
}

func TestFollow_WaitsForLogToAppear(t *testing.T) {
	dir := t.TempDir()
	var finished atomic.Bool
	wake := make(chan struct{}, 1)
	var out lockedBuffer
	result := make(chan error, 1)
	go func() {
		result <- runlog.Follow(context.Background(), dir, followID, &out, wake, func() (bool, error) { return finished.Load(), nil })
	}()

	appendLog(t, dir, "late")
	finished.Store(true)
	wake <- struct{}{}
	if err := <-result; err != nil || out.String() != "late\n" {
		t.Fatalf("err=%v out=%q", err, out.String())
	}
}

func TestFollow_Errors(t *testing.T) {
	dir := t.TempDir()
	done := func() (bool, error) { return true, nil }

	if err := runlog.Follow(context.Background(), dir, "../etc", &bytes.Buffer{}, nil, done); !errors.Is(err, runlog.ErrInvalidRunID) {
		t.Errorf("invalid id: %v", err)
	}
	if err := runlog.Follow(context.Background(), dir, followID, &bytes.Buffer{}, nil, done); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("finished run without log: %v", err)
	}
	statusErr := errors.New("store unavailable")
	if err := runlog.Follow(context.Background(), dir, followID, &bytes.Buffer{}, nil, func() (bool, error) { return false, statusErr }); !errors.Is(err, statusErr) {
		t.Errorf("finished error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, followID+".log"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runlog.Follow(ctx, dir, followID, &bytes.Buffer{}, nil, func() (bool, error) { return false, nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}
