package cache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// lockPoll is how often a waiter retries a non-blocking flock. Cache locks are
// held for the length of a build, so the retry rate is irrelevant to
// throughput and a coarse interval keeps a waiting run off the CPU.
const lockPoll = 50 * time.Millisecond

// lockSet holds the per-cache locks of one agent process.
//
// Two layers, because they defend against different things. flock excludes
// other processes — a second agent, or an operator running `latem cache prune`
// by hand — and survives a crash, since the kernel drops it when the process
// dies. The in-process gate excludes goroutines within this agent, which is
// the concurrency > 1 case RUNNER_SPEC §14.3 is actually about, and makes the
// timeout deterministic instead of dependent on flock's retry loop.
//
// Since A117 both layers are reader/writer locks: a shared hold admits other
// shared holds, an exclusive one admits nobody. A hold belongs to a holder (a
// run's id), because a cache that two runs share has to know whose hold a
// release drops.
type lockSet struct {
	mu    sync.Mutex
	gates map[string]*rwGate
	// held is path → holder → the open lock file. An exclusive hold is the
	// only entry under its path.
	held map[string]map[string]*os.File
}

// rwGate is one cache's in-process reader/writer gate.
//
// It is a state and a broadcast rather than a sync.RWMutex, because a waiter
// has to be able to give up — at the lock timeout, or when its run is
// cancelled — and a mutex cannot be waited on with a deadline.
type rwGate struct {
	readers int
	writer  bool
	// writersWaiting holds new shared holders back while an exclusive one
	// waits. Without it a steady stream of shared runs keeps the count above
	// zero forever, and a run that asks for the same cache exclusively times
	// out behind jobs that started after it.
	writersWaiting int
	// changed is closed, and replaced, whenever the gate frees up.
	changed chan struct{}
}

func (g *rwGate) admits(exclusive bool) bool {
	if exclusive {
		return !g.writer && g.readers == 0
	}
	return !g.writer && g.writersWaiting == 0
}

func (g *rwGate) take(exclusive bool) {
	if exclusive {
		g.writer = true
	} else {
		g.readers++
	}
}

func (g *rwGate) drop(exclusive bool) {
	if exclusive {
		g.writer = false
	} else {
		g.readers--
	}
	g.broadcast()
}

func (g *rwGate) broadcast() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func newLockSet() *lockSet {
	return &lockSet{gates: map[string]*rwGate{}, held: map[string]map[string]*os.File{}}
}

// gate returns path's gate. s.mu must be held.
func (s *lockSet) gate(path string) *rwGate {
	g, ok := s.gates[path]
	if !ok {
		g = &rwGate{changed: make(chan struct{})}
		s.gates[path] = g
	}
	return g
}

// acquire takes the lock at path for holder, exclusive or shared, waiting at
// most timeout.
//
// It returns [ErrLockTimeout] rather than blocking forever. A run that stops
// after ten minutes and says which cache it was waiting for is diagnosable; a
// run that sits in `preparing` until someone notices is not.
func (s *lockSet) acquire(ctx context.Context, path, holder string, mode LockMode, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	exclusive := mode.Exclusive()
	if err := s.enter(ctx, path, holder, exclusive, timer.C, timeout); err != nil {
		return err
	}

	f, err := s.flock(ctx, path, exclusive, timer)
	if err != nil {
		s.mu.Lock()
		s.gate(path).drop(exclusive)
		s.mu.Unlock()
		return err
	}

	s.mu.Lock()
	if s.held[path] == nil {
		s.held[path] = map[string]*os.File{}
	}
	s.held[path][holder] = f
	s.mu.Unlock()
	return nil
}

// enter waits for path's in-process gate to admit holder.
func (s *lockSet) enter(
	ctx context.Context, path, holder string, exclusive bool, expired <-chan time.Time, timeout time.Duration,
) error {
	s.mu.Lock()
	if _, dup := s.held[path][holder]; dup {
		s.mu.Unlock()
		// Two holds by one holder would make its single release ambiguous,
		// and an exclusive one would wait on itself until the timeout.
		return fmt.Errorf("cache: %s is already held by %s", path, holder)
	}
	g := s.gate(path)
	waiting := false
	defer func() {
		// Every way out of here — admitted, timed out, cancelled — stops
		// counting this waiter, and if it was holding shared holders back,
		// lets them see that it has gone.
		if waiting {
			g.writersWaiting--
			g.broadcast()
		}
		s.mu.Unlock()
	}()
	for {
		if g.admits(exclusive) {
			g.take(exclusive)
			return nil
		}
		if exclusive && !waiting {
			waiting = true
			g.writersWaiting++
		}
		changed := g.changed
		s.mu.Unlock()
		select {
		case <-changed:
			s.mu.Lock()
		case <-ctx.Done():
			s.mu.Lock()
			return ctx.Err()
		case <-expired:
			s.mu.Lock()
			return fmt.Errorf("%w: %s (%s)", ErrLockTimeout, path, timeout)
		}
	}
}

// flock opens the lock file and polls for the kernel lock until timer fires.
func (s *lockSet) flock(ctx context.Context, path string, exclusive bool, timer *time.Timer) (*os.File, error) {
	f, err := openLock(path)
	if err != nil {
		return nil, err
	}

	for {
		ok, err := tryFlock(f, exclusive)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("cache: locking %s: %w", path, err)
		}
		if ok {
			return f, nil
		}

		poll := time.NewTimer(lockPoll)
		select {
		case <-poll.C:
		case <-ctx.Done():
			poll.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
			poll.Stop()
			_ = f.Close()
			return nil, fmt.Errorf("%w: %s", ErrLockTimeout, path)
		}
	}
}

func openLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("cache: creating lock directory for %s: %w", path, err)
	}
	// #nosec G304 -- path is built by paths.lockPath from a runner and cache
	// name already checked against namePattern, which admits no separator and
	// no dot-leading name. Nothing here originates outside the machine.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cache: opening lock %s: %w", path, err)
	}
	return f, nil
}

// release drops holder's lock at path. Releasing a lock holder does not hold
// is a no-op, so [Manager.Release] is safe after a failed Acquire and safe to
// call twice — which is what a deferred release in a run that also releases on
// its happy path will do. It never touches another holder's shared hold.
func (s *lockSet) release(path, holder string) error {
	s.mu.Lock()
	f, ok := s.held[path][holder]
	if ok {
		delete(s.held[path], holder)
		if len(s.held[path]) == 0 {
			delete(s.held, path)
		}
	}
	s.mu.Unlock()
	if !ok {
		return nil
	}

	// The gate is told the mode by the flock rather than remembered: a gate
	// with a writer has exactly one holder, which is this one.
	err := unflock(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	// Free the gate last: a waiter that wakes before the flock is dropped
	// would spin through its poll interval for nothing.
	s.mu.Lock()
	g := s.gate(path)
	g.drop(g.writer)
	s.mu.Unlock()

	if err != nil {
		return fmt.Errorf("cache: releasing lock %s: %w", path, err)
	}
	return nil
}

// tryExclusive takes the lock at path exclusively if nobody — in this process
// or another — holds it either way, and returns its release. It does not
// wait: prune uses it, and a prune that queued behind a build would hold every
// run that asks for the cache after it (A117).
func (s *lockSet) tryExclusive(path string) (release func(), ok bool, err error) {
	s.mu.Lock()
	g := s.gate(path)
	if !g.admits(true) {
		s.mu.Unlock()
		return nil, false, nil
	}
	g.take(true)
	s.mu.Unlock()

	undo := func() {
		s.mu.Lock()
		s.gate(path).drop(true)
		s.mu.Unlock()
	}
	f, err := openLock(path)
	if err != nil {
		undo()
		return nil, false, err
	}
	got, err := tryFlock(f, true)
	if err != nil || !got {
		_ = f.Close()
		undo()
		if err != nil {
			return nil, false, fmt.Errorf("cache: locking %s: %w", path, err)
		}
		return nil, false, nil
	}
	return func() {
		_ = unflock(f)
		_ = f.Close()
		undo()
	}, true, nil
}

// waitExclusive is [lockSet.tryExclusive] that waits, at most timeout, for
// every holder to go. `latem cache rm` uses it: deleting a cache a build is
// reading is the corruption §14.3 exists to prevent, and the person who typed
// the command would rather wait than have it refused.
func (s *lockSet) waitExclusive(ctx context.Context, path string, timeout time.Duration) (func(), error) {
	const holder = "\x00latem-cache-rm"
	if err := s.acquire(ctx, path, holder, LockExclusive, timeout); err != nil {
		return nil, err
	}
	return func() { _ = s.release(path, holder) }, nil
}

// holders reports how many holds this process has on path.
func (s *lockSet) holders(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.held[path])
}
