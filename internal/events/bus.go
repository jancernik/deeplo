// Package events fans out daemon events to in-process subscribers, such as
// API streams, log followers and the dashboard.
package events

import (
	"errors"
	"sync"
	"time"

	"github.com/jancernik/deeplo/internal/state"
)

type Type string

const (
	// A run record was written. Run holds the record as saved.
	TypeRun Type = "run"
)

// Subscribers share each event, so they must treat it as read-only.
type Event struct {
	Seq  uint64            `json:"seq"`
	Type Type              `json:"type"`
	Time time.Time         `json:"time"`
	Run  *state.Deployment `json:"run,omitempty"`
}

var (
	// Events were dropped because the subscriber fell behind. It should
	// reload its state and subscribe again.
	ErrLagged = errors.New("subscriber fell behind and missed events")
	ErrClosed = errors.New("event bus closed")
)

// Delivers events without blocking. A subscriber whose buffer is full is
// dropped with ErrLagged.
type Bus struct {
	mutex       sync.Mutex
	seq         uint64
	subscribers map[*Subscription]struct{}
	closed      bool
}

func NewBus() *Bus {
	return &Bus{subscribers: make(map[*Subscription]struct{})}
}

type Subscription struct {
	bus    *Bus
	events chan Event
	err    error
}

// Closed when the subscription ends. Err then reports why.
func (subscription *Subscription) Events() <-chan Event {
	return subscription.events
}

// Returns ErrLagged or ErrClosed after the bus ended the subscription, and nil
// otherwise.
func (subscription *Subscription) Err() error {
	subscription.bus.mutex.Lock()
	defer subscription.bus.mutex.Unlock()
	return subscription.err
}

func (subscription *Subscription) Close() {
	subscription.bus.mutex.Lock()
	defer subscription.bus.mutex.Unlock()
	subscription.bus.end(subscription, nil)
}

func (bus *Bus) Subscribe(buffer int) *Subscription {
	subscription := &Subscription{bus: bus, events: make(chan Event, max(buffer, 1))}
	bus.mutex.Lock()
	defer bus.mutex.Unlock()
	if bus.closed {
		subscription.err = ErrClosed
		close(subscription.events)
		return subscription
	}
	bus.subscribers[subscription] = struct{}{}
	return subscription
}

// Stamps event with the next sequence number and the current time.
func (bus *Bus) Publish(event Event) {
	bus.mutex.Lock()
	defer bus.mutex.Unlock()
	if bus.closed {
		return
	}
	bus.seq++
	event.Seq = bus.seq
	event.Time = time.Now().UTC()
	for subscription := range bus.subscribers {
		select {
		case subscription.events <- event:
		default:
			bus.end(subscription, ErrLagged)
		}
	}
}

// Matches state.FileStore.SetRunObserver.
func (bus *Bus) PublishRun(run *state.Deployment) {
	bus.Publish(Event{Type: TypeRun, Run: run})
}

// Ends every subscription with ErrClosed and drops later events.
func (bus *Bus) Close() {
	bus.mutex.Lock()
	defer bus.mutex.Unlock()
	bus.closed = true
	for subscription := range bus.subscribers {
		bus.end(subscription, ErrClosed)
	}
}

// Requires bus.mutex.
func (bus *Bus) end(subscription *Subscription, err error) {
	if _, ok := bus.subscribers[subscription]; !ok {
		return
	}
	delete(bus.subscribers, subscription)
	subscription.err = err
	close(subscription.events)
}
