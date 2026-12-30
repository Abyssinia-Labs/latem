package run

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestClockContext_EndsByTheWallClock(t *testing.T) {
	tick := clockTick
	clockTick = time.Millisecond
	defer func() { clockTick = tick }()
	clock := &wallClock{at: time.Unix(1_800_000_000, 0)}
	at := func(d time.Duration) time.Time { return time.Unix(1_800_000_000, 0).Add(d) }
	ended := func(c context.Context) bool {
		select {
		case <-c.Done():
			return true
		case <-time.After(20 * time.Millisecond):
			return false
		}
	}

	parent, cancel := context.WithCancelCause(t.Context())
	c := newClockContext(parent, clock.now, at(time.Hour))
	defer c.stop()
	child, cancelChild := context.WithTimeout(c, time.Hour)
	defer cancelChild()
	clock.pass(59 * time.Minute)
	if ended(c) || c.Err() != nil {
		t.Fatal("it ended early")
	}
	if !c.extend(at(2 * time.Hour)) {
		t.Fatal("its end could not be moved")
	}
	clock.pass(time.Hour)
	if ended(child) {
		t.Fatal("it ended with its first end")
	}
	clock.pass(time.Minute)
	if !ended(child) || !errors.Is(child.Err(), context.DeadlineExceeded) || !errors.Is(c.Err(), context.DeadlineExceeded) {
		t.Errorf("past its end: %v, and a child of it: %v", c.Err(), child.Err())
	}
	if c.extend(at(9 * time.Hour)) {
		t.Error("one that is over was moved on")
	}

	other := newClockContext(parent, clock.now, at(9*time.Hour))
	defer other.stop()
	cancel(errCancelRequested)
	if !ended(other) || !errors.Is(other.Err(), context.Canceled) || !errors.Is(context.Cause(other), errCancelRequested) {
		t.Errorf("a cancelled run: %v, %v", other.Err(), context.Cause(other))
	}
	if late := newClockContext(t.Context(), clock.now, at(0)); !errors.Is(late.Err(), context.DeadlineExceeded) {
		t.Errorf("one past its end from the start: %v", late.Err())
	}
}
