package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/service"
)

// Trailer of a followed run log. It carries the run's final status, or
// "unknown" for a log without a run record. A stream that ends without it
// was cut off before the run finished.
const RunStatusTrailer = "Deeplo-Run-Status"

// Trailer of a container log stream. It carries "ok", or the error that ended
// the stream after its output started. A stream that ends without it was cut
// off, for example by a daemon shutdown.
const LogsStatusTrailer = "Deeplo-Logs-Status"

var eventsHeartbeat = 15 * time.Second

// Writes a streamed log, sending the headers with the first bytes so an error
// found before then still gets a proper status.
type logStream struct {
	w          http.ResponseWriter
	controller *http.ResponseController
	trailer    string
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
	header.Set("Trailer", stream.trailer)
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
	ctx, controller, stop := server.streams.Start(w, r)
	defer stop()

	stream := &logStream{w: w, controller: controller, trailer: RunStatusTrailer}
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
	ctx, controller, stop := server.streams.Start(w, r)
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

// Streams container logs. Errors found before any output get a JSON error,
// later ones end the stream with LogsStatusTrailer.
func (server *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	request := service.LogsRequest{
		Project:  query.Get("project"),
		Host:     query.Get("host"),
		Services: query["service"],
		Tail:     query.Get("tail"),
	}
	if request.Project == "" {
		writeError(w, http.StatusBadRequest, "project is required")
		return
	}
	if value := query.Get("follow"); value != "" {
		var err error
		if request.Follow, err = strconv.ParseBool(value); err != nil {
			writeError(w, http.StatusBadRequest, "follow must be true or false")
			return
		}
	}

	ctx, controller, stop := server.streams.Start(w, r)
	defer stop()
	stream := &logStream{w: w, controller: controller, trailer: LogsStatusTrailer}
	err := server.config.Operations.Logs(ctx, request, stream)
	var requestErr *service.RequestError
	switch {
	case err == nil:
		stream.start()
		w.Header().Set(LogsStatusTrailer, "ok")
	case ctx.Err() != nil:
	case !stream.started && errors.As(err, &requestErr):
		writeError(w, http.StatusBadRequest, err.Error())
	case !stream.started:
		writeError(w, http.StatusBadGateway, err.Error())
	default:
		w.Header().Set(LogsStatusTrailer, strings.Join(strings.Fields(err.Error()), " "))
	}
}
