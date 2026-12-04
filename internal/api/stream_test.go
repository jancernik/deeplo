package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/service"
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

func getLogs(t *testing.T, url, query string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(url + "/api/v1/logs" + query)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	return resp, string(data)
}

func TestHandleLogs_PassesTheRequest(t *testing.T) {
	var got service.LogsRequest
	var deadline bool
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.logs = func(ctx context.Context, request service.LogsRequest, w io.Writer) error {
			got = request
			_, deadline = ctx.Deadline()
			if _, err := io.WriteString(w, "web-1  | ready\n"); err != nil {
				return err
			}
			time.Sleep(150 * time.Millisecond)
			_, err := io.WriteString(w, "web-1  | still here\n")
			return err
		}
	})
	url := serveHTTP(t, server, 50*time.Millisecond)

	resp, body := getLogs(t, url, "?project=web&host=vm-1&service=app&service=db&tail=20&follow=true")
	if resp.StatusCode != http.StatusOK || body != "web-1  | ready\nweb-1  | still here\n" || resp.Trailer.Get(LogsStatusTrailer) != "ok" {
		t.Fatalf("status=%d body=%q trailer=%q", resp.StatusCode, body, resp.Trailer.Get(LogsStatusTrailer))
	}
	want := service.LogsRequest{Project: "web", Host: "vm-1", Services: []string{"app", "db"}, Tail: "20", Follow: true}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("request = %+v, want %+v", got, want)
	}
	if deadline {
		t.Error("a followed log must not inherit the write timeout")
	}
}

func TestHandleLogs_Errors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		query   string
		err     error
		output  string
		status  int
		message string
		trailer string
	}{
		{name: "no project", query: "", status: http.StatusBadRequest, message: "project is required"},
		{name: "bad follow", query: "?project=web&follow=maybe", status: http.StatusBadRequest, message: "follow must be true or false"},
		{name: "invalid request", query: "?project=nope", err: requestErrorFor(t, "nope"), status: http.StatusBadRequest, message: `project "nope" not found`},
		{name: "host failure", query: "?project=web", err: errors.New("SSH dial vm-1: refused"), status: http.StatusBadGateway, message: "SSH dial vm-1: refused"},
		{name: "failure after output", query: "?project=web", output: "no such service: wbe\n", err: errors.New("compose logs: exit status 1\n(stderr: no such service)"),
			status: http.StatusOK, trailer: "compose logs: exit status 1 (stderr: no such service)"},
		{name: "no output", query: "?project=web", status: http.StatusOK, trailer: "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			server, _ := newTestServer(t, func(ops *fakeOps) {
				ops.logs = func(_ context.Context, _ service.LogsRequest, w io.Writer) error {
					called = true
					if tc.output != "" {
						_, _ = io.WriteString(w, tc.output)
					}
					return tc.err
				}
			})
			resp, body := getLogs(t, serveHTTP(t, server, time.Second), tc.query)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d (body %q)", resp.StatusCode, tc.status, body)
			}
			if tc.message != "" && !strings.Contains(body, `"error":`+strconv.Quote(tc.message)) {
				t.Errorf("body = %q, want error %q", body, tc.message)
			}
			if tc.status == http.StatusOK && body != tc.output {
				t.Errorf("body = %q, want %q", body, tc.output)
			}
			if tc.status == http.StatusOK && resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Errorf("content type = %q", resp.Header.Get("Content-Type"))
			}
			if got := resp.Trailer.Get(LogsStatusTrailer); got != tc.trailer {
				t.Errorf("trailer = %q, want %q", got, tc.trailer)
			}
			if tc.query == "" && called {
				t.Error("request without a project reached the service")
			}
		})
	}
}

// Returns the error the service gives for an unknown project.
func requestErrorFor(t *testing.T, project string) error {
	t.Helper()
	svc := service.New(service.Config{GetConfig: func() *config.Config { return &config.Config{} }})
	err := svc.Logs(context.Background(), service.LogsRequest{Project: project}, io.Discard)
	if err == nil {
		t.Fatal("want an error")
	}
	return err
}

// A follow cut by a daemon shutdown ends without the status trailer, so the
// client can tell it from containers that stopped.
func TestHandleLogs_ShutdownLeavesNoStatus(t *testing.T) {
	server, _ := newTestServer(t, func(ops *fakeOps) {
		ops.logs = func(ctx context.Context, _ service.LogsRequest, w io.Writer) error {
			if _, err := io.WriteString(w, "web-1  | ready\n"); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
	})
	url := serveHTTP(t, server, time.Second)
	resp, err := http.Get(url + "/api/v1/logs?project=web&follow=true")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	reader := bufio.NewReader(resp.Body)
	if line := readLine(t, reader); line != "web-1  | ready\n" {
		t.Fatalf("first line = %q", line)
	}
	server.streams.CloseAll()
	_, _ = io.ReadAll(reader)
	if got := resp.Trailer.Get(LogsStatusTrailer); got != "" {
		t.Errorf("trailer = %q, want none", got)
	}
}
