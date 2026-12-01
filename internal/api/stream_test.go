package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/state"
)

const streamRunID = "1744660000-aabbccdd"

func saveStreamRun(t *testing.T, store *state.FileStore, status state.DeploymentStatus) {
	t.Helper()
	if err := store.SaveDeployment(&state.Deployment{ID: streamRunID, Project: "web", Host: "vm-1", Status: status, QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func appendStreamLog(t *testing.T, runsDir, line string) {
	t.Helper()
	runLog, err := runlog.Open(runsDir, streamRunID)
	if err != nil {
		t.Fatal(err)
	}
	runLog.Println(line)
	if err := runLog.Close(); err != nil {
		t.Fatal(err)
	}
}

// Serves server over real HTTP, which trailers and write deadlines need.
func serveHTTP(t *testing.T, server *Server, writeTimeout time.Duration) string {
	t.Helper()
	httpServer := httptest.NewUnstartedServer(server.httpServer.Handler)
	httpServer.Config.WriteTimeout = writeTimeout
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	return httpServer.URL
}

func readLine(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read stream: %v (got %q)", err, line)
	}
	return line
}

// The stream outlives the server's write timeout, delivers lines as they are
// written, and ends with the final status in the trailer.
func TestFollowRunLog_StreamsUntilFinished(t *testing.T) {
	server, runsDir := newTestServer(t, nil)
	store := storeOf(server)
	saveStreamRun(t, store, state.StatusRunning)
	appendStreamLog(t, runsDir, "Run: "+streamRunID)
	url := serveHTTP(t, server, 100*time.Millisecond)

	resp, err := http.Get(url + "/api/v1/runs/" + streamRunID + "/log?follow=true")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("status=%d content-type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(resp.Body)
	if line := readLine(t, reader); line != "Run: "+streamRunID+"\n" {
		t.Fatalf("first line = %q", line)
	}

	time.Sleep(200 * time.Millisecond)
	appendStreamLog(t, runsDir, "Deploy succeeded")
	saveStreamRun(t, store, state.StatusSuccess)

	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("stream cut off: %v", err)
	}
	if string(rest) != "Deploy succeeded\n" {
		t.Errorf("rest = %q", rest)
	}
	if got := resp.Trailer.Get(RunStatusTrailer); got != "success" {
		t.Errorf("trailer = %q, want success", got)
	}
}

func TestFollowRunLog_FinishedAndMissingRuns(t *testing.T) {
	server, runsDir := newTestServer(t, nil)
	url := serveHTTP(t, server, 0)

	for _, tc := range []struct {
		id, wantError string
		wantStatus    int
	}{
		{"bad", "invalid run ID format", http.StatusBadRequest},
		{streamRunID, "log not found: " + streamRunID, http.StatusNotFound},
	} {
		resp, err := http.Get(url + "/api/v1/runs/" + tc.id + "/log?follow=true")
		if err != nil {
			t.Fatal(err)
		}
		var body errorBody
		_ = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantStatus || body.Error != tc.wantError || resp.Trailer.Get(RunStatusTrailer) != "" {
			t.Errorf("%s: status=%d body=%+v", tc.id, resp.StatusCode, body)
		}
	}

	// A log without a record has nothing left to wait for.
	appendStreamLog(t, runsDir, "legacy")
	resp, err := http.Get(url + "/api/v1/runs/" + streamRunID + "/log?follow=true")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(data) != "legacy\n" || resp.Trailer.Get(RunStatusTrailer) != "unknown" {
		t.Errorf("legacy log = %q, trailer %q", data, resp.Trailer.Get(RunStatusTrailer))
	}
}

func readEvent(t *testing.T, reader *bufio.Reader) (name, data string) {
	t.Helper()
	for {
		line := strings.TrimRight(readLine(t, reader), "\n")
		switch {
		case line == "" && name != "":
			return name, data
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func TestEvents_StreamsRunUpdates(t *testing.T) {
	previous := eventsHeartbeat
	eventsHeartbeat = 20 * time.Millisecond
	t.Cleanup(func() { eventsHeartbeat = previous })

	server, _ := newTestServer(t, nil)
	url := serveHTTP(t, server, 100*time.Millisecond)
	resp, err := http.Get(url + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content-type = %q", resp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(resp.Body)

	if line := readLine(t, reader); line != ": keepalive\n" {
		t.Fatalf("first line = %q, want a keepalive", line)
	}
	// Outlast the write timeout before the first event.
	time.Sleep(150 * time.Millisecond)
	saveStreamRun(t, storeOf(server), state.StatusPending)

	name, data := readEvent(t, reader)
	var event events.Event
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		t.Fatalf("data %q: %v", data, err)
	}
	if name != "run" || event.Type != events.TypeRun || event.Run == nil || event.Run.ID != streamRunID || event.Run.Status != state.StatusPending {
		t.Errorf("event %s = %+v", name, event)
	}
}

func TestEvents_LaggedClientIsTold(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.subscribe = func(int) *events.Subscription {
			bus := events.NewBus()
			subscription := bus.Subscribe(1)
			bus.PublishRun(&state.Deployment{ID: "a"})
			bus.PublishRun(&state.Deployment{ID: "b"})
			return subscription
		}
	})
	resp, err := http.Get(serveHTTP(t, server, 0) + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	reader := bufio.NewReader(resp.Body)

	if name, _ := readEvent(t, reader); name != "run" {
		t.Errorf("first event = %q, want the buffered run", name)
	}
	if name, _ := readEvent(t, reader); name != "lagged" {
		t.Errorf("second event = %q, want lagged", name)
	}
	if rest, _ := io.ReadAll(reader); len(rest) != 0 {
		t.Errorf("stream continued after lagged: %q", rest)
	}
}

// Shutdown must end open streams instead of waiting for them, and a follow
// cut short carries no status trailer.
func TestShutdown_EndsOpenStreams(t *testing.T) {
	server, runsDir := newTestServer(t, nil)
	saveStreamRun(t, storeOf(server), state.StatusRunning)
	appendStreamLog(t, runsDir, "running")

	server.config.SocketPath = filepath.Join(t.TempDir(), "deeplo.sock")
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", server.config.SocketPath)
		},
	}}
	follow, err := client.Get("http://deeplo/api/v1/runs/" + streamRunID + "/log?follow=true")
	if err != nil {
		t.Fatal(err)
	}
	defer follow.Body.Close() //nolint:errcheck
	eventStream, err := client.Get("http://deeplo/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer eventStream.Body.Close() //nolint:errcheck
	if line := readLine(t, bufio.NewReader(follow.Body)); line != "running\n" {
		t.Fatalf("line = %q", line)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	if err := server.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("Shutdown waited %s for open streams", elapsed)
	}
	_, _ = io.ReadAll(follow.Body)
	if got := follow.Trailer.Get(RunStatusTrailer); got != "" {
		t.Errorf("interrupted follow has trailer %q", got)
	}
	if _, err := os.Stat(server.config.SocketPath); !os.IsNotExist(err) {
		t.Errorf("socket left behind: %v", err)
	}
}

// Shutdown must also end streams blocked writing to a client that stopped
// reading.
func TestShutdown_EndsStreamsBlockedOnSlowReaders(t *testing.T) {
	server, runsDir := newTestServer(t, func(ops *fakeOps) {
		ops.subscribe = func(int) *events.Subscription {
			bus := events.NewBus()
			subscription := bus.Subscribe(256)
			for range 256 {
				bus.PublishRun(&state.Deployment{ID: "a", Error: strings.Repeat("x", 64<<10)})
			}
			return subscription
		}
	})
	saveStreamRun(t, storeOf(server), state.StatusRunning)
	appendStreamLog(t, runsDir, strings.Repeat(strings.Repeat("x", 1023)+"\n", 16<<10))

	server.config.SocketPath = filepath.Join(t.TempDir(), "deeplo.sock")
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/runs/" + streamRunID + "/log?follow=true", "/api/v1/events"} {
		conn, err := net.Dial("unix", server.config.SocketPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: deeplo\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
	}
	// Let both handlers fill the socket buffers.
	time.Sleep(300 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

type deadlineRecorder struct {
	httptest.ResponseRecorder
	deadlines chan time.Time
}

func (recorder *deadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	recorder.deadlines <- deadline
	return nil
}

// Shutdown interrupts a stream's writes. A normal end must not, since the
// trailer is written after the handler returns.
func TestStartStream_InterruptsWritesOnlyWhenCut(t *testing.T) {
	server, _ := newTestServer(t, nil)
	recorder := &deadlineRecorder{deadlines: make(chan time.Time, 4)}
	request := httptest.NewRequest(http.MethodGet, "/", nil)

	_, _, stop := server.startStream(recorder, request)
	if deadline := <-recorder.deadlines; !deadline.IsZero() {
		t.Fatalf("first deadline = %v, want the timeout lifted", deadline)
	}
	stop()
	select {
	case deadline := <-recorder.deadlines:
		t.Fatalf("normal end set deadline %v", deadline)
	case <-time.After(50 * time.Millisecond):
	}

	ctx, _, stop := server.startStream(recorder, request)
	defer stop()
	<-recorder.deadlines
	server.signalShutdown()
	<-ctx.Done()
	select {
	case deadline := <-recorder.deadlines:
		if deadline.IsZero() || deadline.After(time.Now()) {
			t.Errorf("shutdown deadline = %v, want one already passed", deadline)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not interrupt writes")
	}
}
