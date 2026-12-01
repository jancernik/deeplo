package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jancernik/deeplo/internal/events"
)

// Trailer of a followed run log. It carries the run's final status, or
// "unknown" for a log without a run record. A stream that ends without it
// was cut off before the run finished.
const RunStatusTrailer = "Deeplo-Run-Status"

var eventsHeartbeat = 15 * time.Second

// Prepares a long-lived response. It lifts the server's write timeout and
// returns a context that also ends when the server starts shutting down.
// Ending it interrupts a write blocked on a client that stopped reading.
func (server *Server) startStream(w http.ResponseWriter, r *http.Request) (context.Context, *http.ResponseController, context.CancelFunc) {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	ctx, cancel := context.WithCancel(r.Context())
	stopAfter := context.AfterFunc(server.shuttingDown, cancel)
	stopInterrupt := context.AfterFunc(ctx, func() {
		_ = controller.SetWriteDeadline(time.Now())
	})
	return ctx, controller, func() {
		// Stop the interrupt first: a normal end still writes its trailer.
		stopInterrupt()
		stopAfter()
		cancel()
	}
}

// Writes a followed run log, sending the headers with the first bytes so an
// error found before then still gets a proper status.
type logStream struct {
	w          http.ResponseWriter
	controller *http.ResponseController
	started    bool
}

func (stream *logStream) start() {
	if stream.started {
		return
	}
	stream.started = true
	header := stream.w.Header()
	header.Set("Content-Type", "text/plain; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Trailer", RunStatusTrailer)
	stream.w.WriteHeader(http.StatusOK)
}

func (stream *logStream) Write(p []byte) (int, error) {
	stream.start()
	n, err := stream.w.Write(p)
	if err != nil {
		return n, err
	}
	return n, stream.controller.Flush()
}

func (server *Server) followRunLog(w http.ResponseWriter, r *http.Request, id string) {
	ctx, controller, stop := server.startStream(w, r)
	defer stop()

	stream := &logStream{w: w, controller: controller}
	run, err := server.config.Operations.FollowRunLog(ctx, id, stream)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return
	case !stream.started:
		writeRunLogError(w, id, err)
		return
	default:
		server.config.Logger.Warn("run log stream failed", "id", id, "err", err)
		return
	}
	stream.start()
	status := "unknown"
	if run != nil {
		status = string(run.Status)
	}
	w.Header().Set(RunStatusTrailer, status)
}

// Streams daemon events as SSE, named by event type with the JSON event as
// data. A client that falls behind gets a "lagged" event and the stream ends.
func (server *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	ctx, controller, stop := server.startStream(w, r)
	defer stop()

	subscription := server.config.Operations.Subscribe(64)
	defer subscription.Close()

	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if err := controller.Flush(); err != nil {
		return
	}

	heartbeat := time.NewTicker(eventsHeartbeat)
	defer heartbeat.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			_, err = fmt.Fprint(w, ": keepalive\n\n")
		case event, ok := <-subscription.Events():
			if !ok {
				if errors.Is(subscription.Err(), events.ErrLagged) {
					_, _ = fmt.Fprint(w, "event: lagged\ndata: {}\n\n")
					_ = controller.Flush()
				}
				return
			}
			var data []byte
			if data, err = json.Marshal(event); err == nil {
				_, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", event.Seq, event.Type, data)
			}
		}
		if err == nil {
			err = controller.Flush()
		}
		if err != nil {
			return
		}
	}
}
