package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/run"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// runnerState is one execution slot's live view: what it is, whether it can
// take work, and how much it is doing.
//
// It exists because [protocol.RunnerInfo] is a snapshot and a runner is not.
// Availability changes every five minutes (§20), the active count changes
// whenever a run starts or ends, and the heartbeat has to render both without
// holding a lock across a broker call.
type runnerState struct {
	cfg      *config.Runner
	ex       executor.Executor
	closer   io.Closer
	name     string
	executor string
	labels   []string
	limit    int

	mu        sync.Mutex
	available bool
	reason    string
}

func newRunnerState(c *config.Runner, ex executor.Executor, buildErr error) *runnerState {
	limit := c.Concurrency
	if limit <= 0 {
		limit = config.DefaultConcurrency
	}
	r := &runnerState{
		cfg:      c,
		ex:       ex,
		name:     c.Name,
		executor: string(c.Executor),
		labels:   append([]string(nil), c.Labels...),
		limit:    limit,
	}
	if buildErr != nil {
		// A runner whose executor could not even be constructed is dark for
		// the life of the process, and saying so is worth more than refusing
		// to start: a Mac whose Docker socket is missing should still run
		// its Xcode jobs, and should still explain the dark runner (§20).
		r.reason = buildErr.Error()
	}
	if ex != nil {
		r.closer, _ = ex.(io.Closer)
	}
	return r
}

// usable reports whether this runner has an executor at all. A runner that
// does not is never offered to the orchestrator, so a job whose runs_on
// matches it is refused with E_NO_RUNNER rather than failing at Prepare.
func (r *runnerState) usable() bool { return r.ex != nil }

// setAvailable records a preflight result and reports whether it changed, so
// the caller logs a transition rather than the same line every five minutes.
func (r *runnerState) setAvailable(ok bool, reason string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := r.available != ok || (!ok && r.reason != reason)
	r.available, r.reason = ok, reason
	if ok {
		r.reason = ""
	}
	return changed
}

func (r *runnerState) isAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.available
}

func (r *runnerState) unavailableReason() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reason
}

// info is the runner as a heartbeat has it, with active runs on it: every run
// with a place, whether or not its environment exists yet, since that is what
// leaves no room for another.
func (r *runnerState) info(active int) protocol.RunnerInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return protocol.RunnerInfo{
		Name:        r.name,
		Executor:    r.executor,
		Labels:      append([]string(nil), r.labels...),
		Concurrency: r.limit,
		Active:      active,
		Available:   r.available,
		Unavailable: r.reason,
	}
}

// ErrRunnerUnavailable is returned by a gated executor whose runner failed
// preflight. It maps to E_EXECUTOR, which §21 marks retryable — correctly, in
// that a Docker daemon that came back is a machine condition that resolves
// itself.
var ErrRunnerUnavailable = errors.New("agent: runner is unavailable")

// slots counts how many runs each runner has, and never lets one have more
// than its concurrency. On a Tart runner that is no tuning parameter: two guest
// VMs is Apple's licence ceiling (§13.2).
//
// Nothing here waits. A run that finds its runner full goes back to the queue
// (A133), where it costs no worker, and [Agent.claimOne] leaves it there until
// the runner has a place free. Waiting here instead, as this did until A133,
// kept a worker from every other runner's work, and what waited was failed
// after ten minutes.
type slots struct {
	// freed is told of each place that is given back.
	freed func()

	mu    sync.Mutex
	limit map[string]int
	held  map[string]string // run id → runner name
}

func newSlots(runners []*runnerState, freed func()) *slots {
	s := &slots{freed: freed, limit: make(map[string]int, len(runners)), held: map[string]string{}}
	for _, r := range runners {
		s.limit[r.name] = r.limit
	}
	return s
}

// take gives runID a place on runner, if there is one beyond the spare that
// are left for others. A run has one place at most: the one it had on another
// runner is given back with it.
func (s *slots) take(runner, runID string, spare int) bool {
	s.mu.Lock()
	had, moved := s.held[runID]
	if moved && had == runner {
		s.mu.Unlock()
		return true
	}
	ok := s.limit[runner]-len(s.on(runner)) > spare
	if ok {
		s.held[runID] = runner
	}
	s.mu.Unlock()
	if ok && moved {
		s.freed()
	}
	return ok
}

// release gives back the place runID has, if any. It is idempotent, and it is
// called from two places on purpose: the run's own teardown, once what it had
// on the runner is gone, and the pool once Execute returns, which is the only
// place guaranteed to run.
func (s *slots) release(runID string) {
	s.mu.Lock()
	_, ok := s.held[runID]
	delete(s.held, runID)
	s.mu.Unlock()
	if ok {
		s.freed()
	}
}

// on lists the runs with a place on runner. The caller holds mu.
func (s *slots) on(runner string) []string {
	var out []string
	for id, r := range s.held {
		if r == runner {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (s *slots) holders(runner string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on(runner)
}

// full lists the runners with no place free.
func (s *slots) full() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for name, limit := range s.limit {
		if len(s.on(name)) >= limit {
			out = append(out, name)
		}
	}
	return out
}

// Take is [run.Slots]: a place on runner for a run that has just learned it
// needs one. Runs that wait for the runner and came first go first. A freed
// place is theirs from the moment they are claimed, and this closes the moment
// before that.
//
// An agent that is stopping, or about to become another program, gives none.
// The run has begun nothing, so it is the next agent's, in the place it had.
// That is so too when its place was kept for it from the claim on (A135).
func (a *Agent) Take(ctx context.Context, r store.Run, runner string) (why string, ok bool) {
	a.claiming.Lock()
	defer a.claiming.Unlock()

	switch {
	case a.draining.Load():
		return "latem is stopping on this machine", false
	case a.paused.Load():
		return "latem is about to restart on this machine", false
	}
	ahead, err := a.db.Ahead(ctx, r, runner, a.leftAlone())
	if err != nil {
		a.log.Warn("reading who waits for a runner; this run goes first", "run_id", r.ID, "runner", runner, "err", err)
	}
	if a.slots.take(runner, r.ID, ahead) {
		return "", true
	}
	limit, holders := a.slots.limit[runner], a.slots.holders(runner)
	switch {
	case limit == 0:
		return fmt.Sprintf("this machine has no runner %q", runner), false
	case len(holders) < limit:
		return fmt.Sprintf("runner %q runs %d at a time, and a run that came first is next", runner, limit), false
	case len(holders) == 1:
		return fmt.Sprintf("runner %q runs %d at a time, and %s has it", runner, limit, holders[0]), false
	default:
		return fmt.Sprintf("runner %q runs %d at a time, and %s have it", runner, limit, strings.Join(holders, ", ")), false
	}
}

// Free is [run.Slots].
func (a *Agent) Free(runID string) { a.slots.release(runID) }

var _ run.Slots = (*Agent)(nil)

// gatedExecutor wraps a runner's executor with the two things §20 requires of
// every runner and no executor implements for itself: never accept a run onto
// a runner that cannot execute it, and never exceed the runner's concurrency.
//
// Everything else is passed straight through. In particular Reap and Preflight
// are not gated, because reconciliation and recovery both have to work
// precisely when the runner is unavailable.
type gatedExecutor struct {
	inner executor.Executor
	state *runnerState
	slots *slots
}

var (
	_ executor.Executor  = (*gatedExecutor)(nil)
	_ executor.ToolAsker = (*gatedExecutor)(nil)
)

func (g *gatedExecutor) Name() string { return g.inner.Name() }

func (g *gatedExecutor) Preflight(ctx context.Context) error { return g.inner.Preflight(ctx) }

func (g *gatedExecutor) Reap(ctx context.Context, live func(string) bool) ([]executor.Reaped, error) {
	return g.inner.Reap(ctx, live)
}

// AskTools is the runner's own, which a job's versions are chosen by (A127)
// and its missing tools found with (A128): a wrapper that hid it had every job
// told that the machine has nothing. A runner that cannot be asked is unsure.
func (g *gatedExecutor) AskTools(ctx context.Context, login bool, queries []executor.ToolQuery) []executor.ToolAnswer {
	if asker, ok := g.inner.(executor.ToolAsker); ok {
		return asker.AskTools(ctx, login, queries)
	}
	out := make([]executor.ToolAnswer, len(queries))
	for i := range out {
		out[i].Unsure = true
	}
	return out
}

func (g *gatedExecutor) Prepare(ctx context.Context, spec executor.Spec) (executor.Env, error) {
	if !g.state.isAvailable() {
		return nil, fmt.Errorf("%w: %s: %s", ErrRunnerUnavailable, g.state.name, g.state.unavailableReason())
	}
	// It has its place since gate 16. This is what holds the limit whatever
	// the way here was, and it does not wait.
	if !g.slots.take(g.state.name, spec.RunID, 0) {
		return nil, fmt.Errorf("agent: run %s has no place on runner %q, which is full", spec.RunID, g.state.name)
	}
	return g.inner.Prepare(ctx, spec)
}
