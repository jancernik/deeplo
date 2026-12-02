package dashboard

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/state"
)

type sseEvent struct{ name, data string }

type sseReader struct{ reader *bufio.Reader }

// Opens a signed-in event stream on a real HTTP server.
func (fixture *fixture) stream(t *testing.T, path string) (*http.Response, *sseReader) {
	t.Helper()
	server := httptest.NewServer(fixture.server.httpServer.Handler)
	t.Cleanup(server.Close)
	// Bounds every read, so a stream that stops sending fails the test.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
	request.AddCookie(fixture.cookie)
	request.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, &sseReader{reader: bufio.NewReader(resp.Body)}
}

// Returns the next event, or a comment as an event named ":".
func (stream *sseReader) next(t *testing.T) sseEvent {
	t.Helper()
	var event sseEvent
	for {
		line, err := stream.reader.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended: %v", err)
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "" && event.name != "":
			return event
		case strings.HasPrefix(line, ": "):
			return sseEvent{name: ":", data: line[2:]}
		case strings.HasPrefix(line, "event: "):
			event.name = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			event.data = line[len("data: "):]
		}
	}
}

func TestEvents(t *testing.T) {
	previous := heartbeat
	heartbeat = 20 * time.Millisecond
	t.Cleanup(func() { heartbeat = previous })
	fixture := newFixture(t)

	resp, stream := fixture.stream(t, "/events")
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	if event := stream.next(t); event != (sseEvent{":", "keepalive"}) {
		t.Fatalf("first = %+v, want a keepalive", event)
	}
	fixture.saveRun(t, runID, "web", state.StatusPending)
	fixture.bus.Publish(events.Event{Type: events.TypeRepo})
	fixture.bus.Publish(events.Event{Type: events.TypeConfig})

	var got []string
	for len(got) < 3 {
		if event := stream.next(t); event.name != ":" {
			got = append(got, event.name+"="+event.data)
		}
	}
	if strings.Join(got, ",") != "run=run,repo=repo,config=config" {
		t.Errorf("events = %v", got)
	}
}

type laggedOperations struct{ Operations }

func (laggedOperations) Subscribe(int) *events.Subscription {
	bus := events.NewBus()
	subscription := bus.Subscribe(1)
	bus.Publish(events.Event{Type: events.TypeRun})
	bus.Publish(events.Event{Type: events.TypeRun})
	return subscription
}

// The browser reconnects and the page refetches, so a lagging client only
// needs the stream to end.
func TestEvents_EndWhenClientLags(t *testing.T) {
	fixture := newFixture(t)
	fixture.server.config.Operations = laggedOperations{fixture.server.config.Operations}
	_, stream := fixture.stream(t, "/events")
	if event := stream.next(t); event.name != "run" {
		t.Fatalf("event = %+v", event)
	}
	if line, err := stream.reader.ReadString('\n'); err == nil {
		t.Errorf("stream continued with %q", line)
	}
}

func TestLogStream(t *testing.T) {
	fixture := newFixture(t)
	fixture.saveRun(t, runID, "web", state.StatusRunning)
	fixture.writeLog(t, runID, "Run: "+runID+"\n")
	_, stream := fixture.stream(t, "/runs/"+runID+"/log/stream")

	if event := stream.next(t); event != (sseEvent{"log", `"Run: ` + runID + `\n"`}) {
		t.Fatalf("first = %+v", event)
	}
	fixture.writeLog(t, runID, "<b>done</b>\n")
	fixture.saveRun(t, runID, "web", state.StatusSuccess)

	var log []string
	for {
		event := stream.next(t)
		if event.name == "done" {
			if event.data != "success" {
				t.Errorf("done = %q", event.data)
			}
			break
		}
		log = append(log, event.data)
	}
	if strings.Join(log, "") != `"\u003cb\u003edone\u003c/b\u003e\n"` {
		t.Errorf("log events = %q", log)
	}

	resp := serve(t, fixture.server, http.MethodGet, "/runs/1700000009-ffffffff/log/stream", nil, withCookie(fixture.cookie))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown run: %d", resp.StatusCode)
	}
}

type unrecordedOperations struct{ Operations }

func (unrecordedOperations) FollowRunLog(context.Context, string, io.Writer) (*state.Deployment, error) {
	return nil, nil
}

// Log retention can remove the record while its log streams.
func TestLogStream_RecordRemoved(t *testing.T) {
	fixture := newFixture(t)
	fixture.saveRun(t, runID, "web", state.StatusRunning)
	fixture.server.config.Operations = unrecordedOperations{fixture.server.config.Operations}
	_, stream := fixture.stream(t, "/runs/"+runID+"/log/stream")
	if event := stream.next(t); event != (sseEvent{"done", "unknown"}) {
		t.Errorf("event = %+v", event)
	}
}

// Log output arrives in arbitrary chunks, and JSON would turn half a character
// into a replacement character.
func TestLogEvents_KeepCharactersWhole(t *testing.T) {
	recorder := httptest.NewRecorder()
	stream := &logEvents{w: recorder, controller: http.NewResponseController(recorder)}
	text := []byte("añb€")
	for _, chunk := range [][]byte{text[:2], text[2:5], text[5:6], text[6:]} {
		if _, err := stream.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	want := "event: log\ndata: \"a\"\n\nevent: log\ndata: \"ñb\"\n\nevent: log\ndata: \"€\"\n\n"
	if recorder.Body.String() != want {
		t.Errorf("events = %q, want %q", recorder.Body.String(), want)
	}
}

func TestSplitIncompleteRune(t *testing.T) {
	euro := []byte("€")
	for _, tc := range []struct {
		data, complete, rest string
	}{
		{"", "", ""},
		{"abc", "abc", ""},
		{"a" + string(euro[:1]), "a", string(euro[:1])},
		{"a" + string(euro[:2]), "a", string(euro[:2])},
		{"a€", "a€", ""},
		{"a\xff", "a\xff", ""},
	} {
		complete, rest := splitIncompleteRune([]byte(tc.data))
		if string(complete) != tc.complete || string(rest) != tc.rest {
			t.Errorf("%q: complete=%q rest=%q", tc.data, complete, rest)
		}
	}
}

type floodOperations struct{ Operations }

// Fills the subscription with more than the socket buffers hold.
func (floodOperations) Subscribe(int) *events.Subscription {
	bus := events.NewBus()
	subscription := bus.Subscribe(256)
	for range 256 {
		bus.Publish(events.Event{Type: events.Type(strings.Repeat("x", 64<<10))})
	}
	return subscription
}

// Shutdown must also end streams blocked writing to a client that stopped
// reading.
func TestShutdown_EndsStreamsBlockedOnSlowReaders(t *testing.T) {
	fixture := newFixture(t)
	fixture.server.config.Operations = floodOperations{fixture.server.config.Operations}
	fixture.saveRun(t, runID, "web", state.StatusRunning)
	fixture.writeLog(t, runID, strings.Repeat(strings.Repeat("x", 1023)+"\n", 16<<10))
	if err := fixture.server.Start(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/events", "/runs/" + runID + "/log/stream"} {
		conn, err := net.Dial("tcp", fixture.server.listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		request := "GET " + path + " HTTP/1.1\r\nHost: deeplo\r\nCookie: " + fixture.cookie.String() + "\r\n\r\n"
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
	}
	// Let both handlers fill the socket buffers.
	time.Sleep(300 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := fixture.server.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}
