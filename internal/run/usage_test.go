package run

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/result"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// measuredEnv is a fakeEnv that can say what its run uses (A134): a core and a
// half all the time, and 300 MB.
type measuredEnv struct {
	*fakeEnv
	began  time.Time
	err    error
	looks  atomic.Int64
	closed atomic.Bool // whether a look came after the environment was closed
}

func (e *measuredEnv) Usage(context.Context) (executor.Usage, error) {
	e.looks.Add(1)
	if e.closeCount() > 0 {
		e.closed.Store(true)
	}
	d := time.Since(e.began)
	return executor.Usage{Method: protocol.UsageContainer, At: e.began.Add(d), CPU: d * 3 / 2,
		Memory: 300 << 20, HasMemory: true, CPUs: 6, MemoryTotal: 12 << 30}, e.err
}

func (e *measuredEnv) CPUWait(context.Context) (time.Duration, bool) { return 0, e.err == nil }

type measuredExecutor struct {
	*fakeExecutor
	env *measuredEnv
}

func (m measuredExecutor) Prepare(ctx context.Context, spec executor.Spec) (executor.Env, error) {
	if _, err := m.fakeExecutor.Prepare(ctx, spec); err != nil {
		return nil, err
	}
	return m.env, nil
}

func (h *harness) measured(stepTakes time.Duration) *measuredEnv {
	e := &measuredEnv{fakeEnv: h.env, began: time.Now()}
	h.runners[0].Executor = measuredExecutor{h.exec, e}
	h.env.exec = func(ctx context.Context, _ executor.Step, _, _ io.Writer) (int, error) {
		select {
		case <-time.After(stepTakes):
			return 1, nil
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	return e
}

// What a job used goes with its end, whichever end that is, and into its
// result file. It is on no update before.
func TestUsage_IsOnARunsEndAndInItsResult(t *testing.T) {
	h := newHarness(t)
	e := h.measured(900 * time.Millisecond)
	o := h.build()
	h.admit(o, h.request("secretive"))
	if res := h.again(o); res.State != protocol.StateFailed {
		t.Fatalf("res = %+v", res)
	}
	u := terminalUpdate(t, h, "run1").Usage
	if u == nil || u.Method != protocol.UsageContainer || u.MeasuredMs < 800 || u.CPUMs < u.MeasuredMs*14/10 ||
		u.CPUP95 != 1.5 || u.MemoryPeakBytes != 300<<20 || u.CPUWaitMs == nil || *u.CPUWaitMs != 0 || u.Others != 0 {
		t.Fatalf("usage = %+v", u)
	}
	for _, r := range h.broker.updates() {
		if !r.update.State.IsTerminal() && r.update.Usage != nil {
			t.Errorf("%s has it already", r.update.State)
		}
	}
	kept, err := result.Read(h.cfg.Paths.Logs, "run1")
	if err != nil || kept.Usage == nil || kept.Usage.CPUMs != u.CPUMs || kept.Usage.MemoryP95Bytes != 300<<20 {
		t.Errorf("result: %+v, %v", kept, err)
	}
	if e.closed.Load() {
		t.Error("it was still being measured after its environment was gone")
	}
}

// Nothing ran: a run that waits for its turn has no figures, and neither has
// one that is stopped before its first step.
func TestUsage_NoneOfARunThatRanNothing(t *testing.T) {
	h := newHarness(t)
	h.opts.Slots = taken()
	e := h.measured(0)
	o := h.build()
	h.admit(o, h.request("secretive"))
	if res := h.again(o); !res.Requeued {
		t.Fatalf("res = %+v", res)
	}
	for _, r := range h.broker.updates() {
		if r.update.Usage != nil {
			t.Errorf("%s: %+v", r.update.State, r.update.Usage)
		}
	}
	if n := e.looks.Load(); n != 0 {
		t.Errorf("it was looked at %d times", n)
	}
	if _, err := result.Read(h.cfg.Paths.Logs, "run1"); err == nil {
		t.Error("an attempt that ran nothing left a result")
	}
}

// A job that can't be measured is a job like any other.
func TestUsage_AFailureToMeasureIsNoneOfTheJobs(t *testing.T) {
	h := newHarness(t)
	e := h.measured(0)
	h.env.exec = nil
	e.err = errors.New("the daemon does not say")
	o := h.build()
	h.admit(o, h.request("secretive"))
	succeeded(t, h.again(o))
	if u := terminalUpdate(t, h, "run1").Usage; u != nil {
		t.Errorf("usage = %+v", u)
	}
	if kept, err := result.Read(h.cfg.Paths.Logs, "run1"); err != nil || kept.Usage != nil {
		t.Errorf("result: %+v, %v", kept, err)
	}
}
