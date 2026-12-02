// Package httpstream supports long-lived HTTP responses, such as server-sent
// events, on servers with write timeouts and graceful shutdowns.
package httpstream

import (
	"context"
	"net/http"
	"time"
)

type Streams struct {
	closed   context.Context
	closeAll context.CancelFunc
}

func New() *Streams {
	closed, closeAll := context.WithCancel(context.Background())
	return &Streams{closed: closed, closeAll: closeAll}
}

// Ends every open stream. Pass it to http.Server.RegisterOnShutdown, since
// Shutdown otherwise waits for streams to finish.
func (streams *Streams) CloseAll() {
	streams.closeAll()
}

// Lifts the server's write timeout for w and returns a context that also ends
// on CloseAll. Ending it interrupts a write blocked on a client that stopped
// reading.
func (streams *Streams) Start(w http.ResponseWriter, r *http.Request) (context.Context, *http.ResponseController, context.CancelFunc) {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	ctx, cancel := context.WithCancel(r.Context())
	stopAfter := context.AfterFunc(streams.closed, cancel)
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
