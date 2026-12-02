package dashboard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
	"unicode/utf8"
)

var heartbeat = 15 * time.Second

func startEventStream(w http.ResponseWriter, controller *http.ResponseController) error {
	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	return controller.Flush()
}

// Streams the type of each daemon event, for pages to refetch their live
// regions. A lagging client's stream ends; the page refetches on reconnect.
func (server *Server) events(w http.ResponseWriter, r *http.Request) {
	ctx, controller, stop := server.streams.Start(w, r)
	defer stop()
	subscription := server.config.Operations.Subscribe(64)
	defer subscription.Close()
	if err := startEventStream(w, controller); err != nil {
		return
	}

	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, err = fmt.Fprint(w, ": keepalive\n\n")
		case event, ok := <-subscription.Events():
			if !ok {
				return
			}
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, event.Type)
		}
		if err == nil {
			err = controller.Flush()
		}
		if err != nil {
			return
		}
	}
}

// Streams a run's log as "log" events carrying JSON strings, then a "done"
// event with the final status. Each connection starts from the beginning.
func (server *Server) logStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if run, err := server.config.Operations.Run(id); err != nil || run == nil {
		http.NotFound(w, r)
		return
	}
	ctx, controller, stop := server.streams.Start(w, r)
	defer stop()
	if err := startEventStream(w, controller); err != nil {
		return
	}

	stream := &logEvents{w: w, controller: controller}
	run, err := server.config.Operations.FollowRunLog(ctx, id, stream)
	if err != nil {
		if ctx.Err() == nil {
			server.config.Logger.Warn("dashboard log stream failed", "id", id, "err", err)
		}
		return
	}
	status := "unknown"
	if run != nil {
		status = string(run.Status)
	}
	_, _ = fmt.Fprintf(w, "event: done\ndata: %s\n\n", status)
	_ = controller.Flush()
}

// Sends log bytes as events, holding back a character split across writes.
// A log cut off mid-character drops that partial character.
type logEvents struct {
	w          http.ResponseWriter
	controller *http.ResponseController
	pending    []byte
}

func (stream *logEvents) Write(p []byte) (int, error) {
	data := append(stream.pending, p...)
	complete, rest := splitIncompleteRune(data)
	stream.pending = append([]byte(nil), rest...)
	if len(complete) == 0 {
		return len(p), nil
	}
	if err := stream.send(complete); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (stream *logEvents) send(data []byte) error {
	encoded, err := json.Marshal(string(data))
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stream.w, "event: log\ndata: %s\n\n", encoded); err != nil {
		return err
	}
	return stream.controller.Flush()
}

// Splits off a trailing UTF-8 sequence that is not complete yet.
func splitIncompleteRune(data []byte) (complete, rest []byte) {
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				return data[:i], data[i:]
			}
			break
		}
	}
	return data, nil
}
