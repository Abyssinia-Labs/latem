package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// A run's turn (A133): a place on its runner, and its concurrency group when
// it has one (gate 16). Both are taken without waiting, or neither is and the
// run goes back to the queue. So a run that waits holds nothing that another
// needs, a worker least of all, and no time passes that is its job's.
//
// The turn comes before anything that is spent once or fetched for this job
// alone: its release, its secrets, its tools. A run may come here several
// times, and each time but the last nothing has happened to it.

// Slots is how many runs each runner has at once, which the agent counts.
type Slots interface {
	// Take takes a place on runner for r, which keeps it until Free. It never
	// waits: ok is false when r has to, and why says for what. Taking the
	// place a run has already is no second one.
	Take(ctx context.Context, r store.Run, runner string) (why string, ok bool)
	Free(runID string)
}

// noSlots is for an orchestrator that nobody gave any: every runner has room.
type noSlots struct{}

func (noSlots) Take(context.Context, store.Run, string) (string, bool) { return "", true }
func (noSlots) Free(string)                                            {}

// waiting is what each run that was sent back to the queue waits for, so that
// it is not claimed only to be sent back again. That is known to this process
// alone, and until a config is applied: a runner's labels, and the group a job
// names, can come out otherwise by the next one. A run that is not in here is
// looked at again, which costs a checkout and can't go wrong.
type waiting struct {
	mu   sync.Mutex
	runs map[string]wait
}

type wait struct {
	runner, group string
	// setup is a run that installs tools, which needs none of what makes a
	// runner dark.
	setup bool
}

func (w *waiting) add(runID string, what wait) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runs == nil {
		w.runs = map[string]wait{}
	}
	w.runs[runID] = what
}

func (w *waiting) take(runID string) (wait, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	was, ok := w.runs[runID]
	delete(w.runs, runID)
	return was, ok
}

func (w *waiting) clear() {
	w.mu.Lock()
	defer w.mu.Unlock()
	clear(w.runs)
}

// Waiting is the runs that wait for what they can't have yet: a runner in full
// or in dark, or a concurrency group that another run holds.
func (o *Orchestrator) Waiting(full, dark []string) []string {
	o.waiting.mu.Lock()
	defer o.waiting.mu.Unlock()
	var out []string
	for id, w := range o.waiting.runs {
		_, held := o.groups.holder(w.group)
		if held || slices.Contains(full, w.runner) || (!w.setup && slices.Contains(dark, w.runner)) {
			out = append(out, id)
		}
	}
	return out
}

// waitError is why a run waits, from where only an error comes out.
type waitError struct{ why string }

func (e *waitError) Error() string { return "run: waiting: " + e.why }

// takeSlot takes the run's place on runner. Teardown gives it back, after what
// was made there is gone.
func (x *execution) takeSlot(ctx context.Context, runner *Runner) error {
	if why, ok := x.o.slots.Take(ctx, x.run, runner.Name); !ok {
		return &waitError{why}
	}
	if !x.hasSlot {
		x.hasSlot = true
		x.onTeardown("place on runner "+runner.Name, func(context.Context) error {
			x.o.slots.Free(x.run.ID)
			return nil
		})
	}
	return nil
}

// takeTurn takes the group and then the place. A run that lacks the place gives
// the group back with the rest of what it has.
func (x *execution) takeTurn(ctx context.Context) error {
	if group := x.resolved.ConcurrencyGroup; group != "" {
		if !x.o.groups.acquire(group, x.run.ID) {
			holder, _ := x.o.groups.holder(group)
			return &waitError{fmt.Sprintf("concurrency group %q is held by run %s", group, holder)}
		}
		x.onTeardown("concurrency group "+group, func(context.Context) error {
			x.o.groups.release(group, x.run.ID)
			return nil
		})
	}
	return x.takeSlot(ctx, x.runner)
}

// sendBack is "wait, do not fail" (amendments A14 and A133): preparing →
// queued, at the place in the queue the run was claimed from and with the
// deadline that goes with it.
//
// Everything of this attempt is over before the run can be claimed again: its
// workspace is gone, its log is closed, and a cancel no longer finds it here.
// Queued first and torn down after, a second attempt could begin beside the
// first, and have its place on the runner given back by it.
func (x *execution) sendBack(ctx context.Context, w *waitError) Result {
	x.note("%s; waiting in the queue", w.why)
	x.teardown(ctx)
	x.ws = nil // there is nothing left to collect from
	if cancelled := x.h.leave(); cancelled {
		if x.run.Setup != nil {
			return x.endSetup(ctx, outcome{})
		}
		return x.finish(ctx, outcome{})
	}
	x.closeLogs(ctx)
	x.emitter = nil

	queued := x.run.QueuedAt
	if queued.IsZero() {
		queued = x.o.now()
	}
	expires := queued.Add(x.o.queueTTL())
	u := protocol.Update{State: protocol.StateQueued, ExpiresAt: &expires, RefNormalized: x.refNormalized, SHA: x.sha}

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	u.Runner = x.runner.Name
	// What it waits for is remembered by the config it was decided by. One
	// applied since has cleared the rest, and is not to find this one after.
	x.o.gate.RLock()
	if x.decidedBy == x.o.config() || x.run.Setup != nil {
		w := wait{runner: x.runner.Name, setup: x.run.Setup != nil}
		if x.resolved != nil {
			w.group = x.resolved.ConcurrencyGroup
		}
		x.o.waiting.add(x.run.ID, w)
	}
	x.o.gate.RUnlock()
	if err := x.o.store.Requeue(sctx, x.run, u); err != nil {
		x.o.waiting.take(x.run.ID)
		return x.raced(fmt.Errorf("run %s: back to the queue: %w", x.run.ID, err))
	}
	x.run.State = protocol.StateQueued
	x.o.reporter.enqueue(x.run.ID, u)
	return Result{
		RunID:    x.run.ID,
		State:    protocol.StateQueued,
		Runner:   u.Runner,
		Requeued: true,
	}
}

// waits reports whether err is a run's wait for its turn.
func waits(err error) (*waitError, bool) {
	var w *waitError
	return w, errors.As(err, &w)
}

// forget lets go of what is kept of a run that has ended.
func (o *Orchestrator) forget(runID string) {
	o.reporter.forget(runID)
	o.waiting.take(runID)
}
