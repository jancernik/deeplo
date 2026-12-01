package events

import (
	"errors"
	"sync"
	"testing"

	"github.com/jancernik/deeplo/internal/state"
)

func receive(t *testing.T, subscription *Subscription) Event {
	t.Helper()
	select {
	case event, ok := <-subscription.Events():
		if !ok {
			t.Fatalf("subscription ended: %v", subscription.Err())
		}
		return event
	default:
		t.Fatal("no event delivered")
		return Event{}
	}
}

func TestBus_DeliversToEverySubscriberInOrder(t *testing.T) {
	bus := NewBus()
	first, second := bus.Subscribe(4), bus.Subscribe(4)

	bus.PublishRun(&state.Deployment{ID: "a"})
	bus.PublishRun(&state.Deployment{ID: "b"})

	for _, subscription := range []*Subscription{first, second} {
		one, two := receive(t, subscription), receive(t, subscription)
		if one.Seq != 1 || one.Run.ID != "a" || two.Seq != 2 || two.Run.ID != "b" {
			t.Errorf("events = %+v, %+v", one, two)
		}
		if one.Type != TypeRun || one.Time.IsZero() {
			t.Errorf("event not stamped: %+v", one)
		}
	}
}

// A full buffer must not block the publisher, and the subscriber must learn it
// missed events instead of seeing a silent gap.
func TestBus_SlowSubscriberIsDroppedAsLagged(t *testing.T) {
	bus := NewBus()
	slow, healthy := bus.Subscribe(1), bus.Subscribe(8)

	for range 3 {
		bus.Publish(Event{Type: TypeRun})
	}

	if event := receive(t, slow); event.Seq != 1 {
		t.Errorf("first buffered event = %+v", event)
	}
	if _, ok := <-slow.Events(); ok {
		t.Fatal("lagged subscription still open")
	}
	if !errors.Is(slow.Err(), ErrLagged) {
		t.Errorf("err = %v, want ErrLagged", slow.Err())
	}
	for want := uint64(1); want <= 3; want++ {
		if event := receive(t, healthy); event.Seq != want {
			t.Errorf("healthy subscriber got seq %d, want %d", event.Seq, want)
		}
	}
}

func TestBus_CloseEndsSubscriptions(t *testing.T) {
	bus := NewBus()
	open := bus.Subscribe(1)
	bus.Close()
	bus.Publish(Event{Type: TypeRun})

	if _, ok := <-open.Events(); ok || !errors.Is(open.Err(), ErrClosed) {
		t.Errorf("open subscription after Close: ok=%v err=%v", ok, open.Err())
	}
	late := bus.Subscribe(1)
	if _, ok := <-late.Events(); ok || !errors.Is(late.Err(), ErrClosed) {
		t.Errorf("subscription after Close: ok=%v err=%v", ok, late.Err())
	}
	late.Close()
}

func TestSubscription_CloseIsIdempotentAndStopsDelivery(t *testing.T) {
	bus := NewBus()
	subscription := bus.Subscribe(1)
	subscription.Close()
	subscription.Close()
	bus.Publish(Event{Type: TypeRun})

	if _, ok := <-subscription.Events(); ok || subscription.Err() != nil {
		t.Errorf("closed subscription: ok=%v err=%v", ok, subscription.Err())
	}
}

func TestBus_ConcurrentUse(t *testing.T) {
	bus := NewBus()
	var waitGroup sync.WaitGroup
	for range 4 {
		waitGroup.Go(func() {
			subscription := bus.Subscribe(1)
			for range subscription.Events() {
			}
		})
		waitGroup.Go(func() {
			for range 100 {
				bus.Publish(Event{Type: TypeRun})
			}
		})
	}
	// Each subscriber ends when it lags or the bus closes.
	go func() {
		for range 400 {
			bus.Publish(Event{Type: TypeRun})
		}
		bus.Close()
	}()
	waitGroup.Wait()
}
