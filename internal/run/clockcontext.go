package run

import (
	"context"
	"sync"
	"time"
)

// clockContext ends a run with a release when the wall clock says so (A132).
//
// A context's own deadline goes by a clock that stands while the machine
// sleeps, and a release's hour doesn't: a run could otherwise begin hours after
// its owner looked. So this one reads the clock every second.
type clockContext struct {
	context.Context // the run's: its cancel ends this too
	now             func() time.Time
	done            chan struct{}
	stopped         chan struct{}
	stopOnce        sync.Once

	mu  sync.Mutex
	end time.Time
	err error
}

// clockTick is how often it looks.
var clockTick = time.Second

func newClockContext(parent context.Context, now func() time.Time, end time.Time) *clockContext {
	c := &clockContext{
		Context: parent, now: now, end: end.Round(0),
		done: make(chan struct{}), stopped: make(chan struct{}),
	}
	if !c.over() {
		go c.watch()
	}
	return c
}

func (c *clockContext) watch() {
	t := time.NewTicker(clockTick)
	defer t.Stop()
	for {
		select {
		case <-c.stopped:
			return
		case <-c.Context.Done():
			c.over()
			return
		case <-t.C:
			if c.over() {
				return
			}
		}
	}
}

// over looks once, and ends the context when its time has come.
func (c *clockContext) over() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return true
	}
	switch err := c.Context.Err(); {
	case err != nil:
		c.err = err
	case !c.now().Before(c.end):
		c.err = context.DeadlineExceeded
	default:
		return false
	}
	close(c.done)
	return true
}

// extend moves the end, and reports false when the context is over already.
func (c *clockContext) extend(end time.Time) bool {
	if c.over() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end = end.Round(0)
	return c.err == nil
}

// stop ends the watch, not the context.
func (c *clockContext) stop() { c.stopOnce.Do(func() { close(c.stopped) }) }

func (c *clockContext) Done() <-chan struct{} { return c.done }

func (c *clockContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Deadline says nothing: what it would name is no time of the clock that a
// caller compares it with.
func (c *clockContext) Deadline() (time.Time, bool) { return time.Time{}, false }
