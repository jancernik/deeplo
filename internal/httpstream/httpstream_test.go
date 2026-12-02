package httpstream

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A stream outlives the server's write timeout and ends on CloseAll, which
// Shutdown runs so it does not wait for open streams.
func TestStreams(t *testing.T) {
	streams := New()
	ended := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, controller, stop := streams.Start(w, r)
		defer stop()
		for tick := 0; ; tick++ {
			if _, err := fmt.Fprintf(w, "%d\n", tick); err != nil || controller.Flush() != nil {
				return
			}
			select {
			case <-ctx.Done():
				close(ended)
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	server.Config.WriteTimeout = 50 * time.Millisecond
	server.Config.RegisterOnShutdown(streams.CloseAll)
	server.Start()
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	reader := bufio.NewReader(resp.Body)
	for range 10 {
		if _, err := reader.ReadString('\n'); err != nil {
			t.Fatalf("stream cut before 200ms: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Config.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown waited for the stream: %v", err)
	}
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("stream context not ended")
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

// CloseAll interrupts a stream's writes. A normal end must not, since the
// trailer is written after the handler returns.
func TestStart_InterruptsWritesOnlyWhenCut(t *testing.T) {
	streams := New()
	recorder := &deadlineRecorder{deadlines: make(chan time.Time, 4)}
	request := httptest.NewRequest(http.MethodGet, "/", nil)

	_, _, stop := streams.Start(recorder, request)
	if deadline := <-recorder.deadlines; !deadline.IsZero() {
		t.Fatalf("first deadline = %v, want the timeout lifted", deadline)
	}
	stop()
	select {
	case deadline := <-recorder.deadlines:
		t.Fatalf("normal end set deadline %v", deadline)
	case <-time.After(50 * time.Millisecond):
	}

	ctx, _, stop := streams.Start(recorder, request)
	defer stop()
	<-recorder.deadlines
	streams.CloseAll()
	<-ctx.Done()
	select {
	case deadline := <-recorder.deadlines:
		if deadline.IsZero() || deadline.After(time.Now()) {
			t.Errorf("CloseAll deadline = %v, want one already passed", deadline)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CloseAll did not interrupt writes")
	}
}
