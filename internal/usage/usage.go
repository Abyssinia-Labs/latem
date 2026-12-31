// Package usage measures the CPU and memory a job uses, while its steps run
// (amendment A134).
//
// A [Meter] asks the job's environment what it has used so far, every second,
// and works out the figures at the end. It only looks: nothing here fails,
// slows or delays a job, and a job that cannot be measured has no figures
// rather than wrong ones.
package usage

import (
	"cmp"
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

const (
	// interval is how often a job is looked at, and firstInterval how often in
	// its first firstFor: half of all jobs are over in seconds.
	interval      = time.Second
	firstInterval = 250 * time.Millisecond
	firstFor      = 5 * time.Second

	// cpuWindow is the shortest time a number of cores is worked out over, so
	// that a job's busiest seconds are seconds however often it is looked at.
	cpuWindow = time.Second

	// minSamples is how many times a job has to be looked at before anything is
	// said of its memory, or of its busiest seconds. The one look at a job that
	// is already over finds nothing held.
	minSamples = 3

	// maxFailures in a row end the measuring: an engine that cannot answer is
	// not asked every second for an hour.
	maxFailures = 5

	// readTimeout bounds one look, and lastWait how long the end of a job waits
	// for the last one.
	readTimeout = 5 * time.Second
	lastWait    = 2 * time.Second
)

// Machine knows which jobs are being measured at once.
type Machine struct {
	mu   sync.Mutex
	live map[*Meter]struct{}
	// since is when live last changed.
	since time.Time
}

// change adds or removes m, after the time that has passed is put down to
// those that shared it.
func (c *Machine) change(m *Meter, in bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.live) > 1 {
		for l := range c.live {
			l.shared += now.Sub(c.since)
		}
	}
	c.since = now
	if !in {
		delete(c.live, m)
		return
	}
	if c.live == nil {
		c.live = map[*Meter]struct{}{}
	}
	c.live[m] = struct{}{}
	for l := range c.live {
		l.others = max(l.others, len(c.live)-1)
	}
}

// Meter measures one job.
type Meter struct {
	src     executor.Measurable
	machine *Machine
	// others and shared are the machine's to write, under its lock.
	others int
	shared time.Duration

	stop     chan struct{}
	stopOnce sync.Once
	cancel   context.CancelFunc
	done     chan struct{}

	mu   sync.Mutex
	sum  sums
	wait *time.Duration
}

// Start begins to measure env, or returns nil when it cannot be. A nil Meter
// is one that measured nothing.
func (c *Machine) Start(env executor.Env) *Meter {
	src, ok := env.(executor.Measurable)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Meter{src: src, machine: c, stop: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	c.change(m, true)
	go m.run(ctx)
	return m
}

// Stop ends the measuring at this moment and returns at once: the last look is
// taken while the job's end goes on, and [Meter.Wait] waits for it.
func (m *Meter) Stop() {
	if m == nil {
		return
	}
	m.stopOnce.Do(func() {
		m.machine.change(m, false)
		time.AfterFunc(lastWait, m.cancel)
		close(m.stop)
	})
}

// Wait stops the measuring and waits for the last look, but not for long. The
// environment has to be there until it returns.
func (m *Meter) Wait() {
	if m == nil {
		return
	}
	m.Stop()
	select {
	case <-m.done:
	case <-time.After(lastWait):
	}
}

// Result is what was measured, or nil when nothing was.
func (m *Meter) Result() *protocol.ResourceUsage {
	if m == nil {
		return nil
	}
	m.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.sum.result()
	if u == nil {
		return nil
	}
	if m.wait != nil {
		// The environment is a moment older than the measuring.
		ms := min(m.wait.Milliseconds(), u.MeasuredMs)
		u.CPUWaitMs = &ms
	}
	m.machine.mu.Lock()
	defer m.machine.mu.Unlock()
	u.Others, u.SharedMs = m.others, min(m.shared.Milliseconds(), u.MeasuredMs)
	return u
}

func (m *Meter) run(ctx context.Context) {
	defer close(m.done)
	defer m.cancel()
	began, failures := time.Now(), 0
	for {
		if m.look(ctx) {
			failures = 0
		} else if failures++; failures == maxFailures {
			return
		}
		next := interval
		if time.Since(began) < firstFor {
			next = firstInterval
		}
		t := time.NewTimer(next)
		select {
		case <-t.C:
		case <-m.stop:
			t.Stop()
			m.look(ctx)
			wctx, cancel := context.WithTimeout(ctx, readTimeout)
			defer cancel()
			if w, ok := m.src.CPUWait(wctx); ok {
				m.mu.Lock()
				m.wait = &w
				m.mu.Unlock()
			}
			return
		}
	}
}

func (m *Meter) look(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	u, err := m.src.Usage(ctx)
	if err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sum.add(u)
	return true
}

// weighted is a value that held for a time.
type weighted struct {
	v   float64
	dur time.Duration
}

// sums is what the looks at one job come to.
type sums struct {
	first, last executor.Usage
	// looks is how many there were after the first, which only says where the
	// job began.
	looks int
	// mark is where the current CPU window began.
	mark        executor.Usage
	cores, held []weighted
	noMemory    bool
}

func (s *sums) add(u executor.Usage) {
	if s.first.At.IsZero() {
		s.first, s.last, s.mark = u, u, u
		s.noMemory = !u.HasMemory
		return
	}
	d := u.At.Sub(s.last.At)
	if d <= 0 {
		return
	}
	u.CPU = max(u.CPU, s.last.CPU)
	u.Simulators = max(u.Simulators, s.last.Simulators)
	u.SimulatorsLeftOut = max(u.SimulatorsLeftOut, s.last.SimulatorsLeftOut)
	s.looks++
	if u.HasMemory {
		s.held = append(s.held, weighted{float64(u.Memory), d})
	} else {
		s.noMemory = true
	}
	s.last = u
	if u.At.Sub(s.mark.At) >= cpuWindow {
		s.window(u)
	}
}

// window closes the current CPU window at u.
func (s *sums) window(u executor.Usage) {
	if d := u.At.Sub(s.mark.At); d > 0 {
		s.cores = append(s.cores, weighted{float64(u.CPU-s.mark.CPU) / float64(d), d})
	}
	s.mark = u
}

func (s *sums) result() *protocol.ResourceUsage {
	d := s.last.At.Sub(s.first.At)
	if s.looks == 0 || d.Milliseconds() == 0 {
		return nil
	}
	u := &protocol.ResourceUsage{
		Method:            s.last.Method,
		MeasuredMs:        d.Milliseconds(),
		Samples:           s.looks,
		CPUMs:             (s.last.CPU - s.first.CPU).Milliseconds(),
		CPUs:              math.Round(s.last.CPUs*100) / 100,
		Simulators:        s.last.Simulators,
		SimulatorsLeftOut: s.last.SimulatorsLeftOut,
	}
	if s.looks < minSamples {
		return u
	}
	cores := s.cores
	if tail := s.last.At.Sub(s.mark.At); tail > 0 {
		// What is left after the last whole window counts for as long as it was.
		cores = append(slices.Clone(cores), weighted{float64(s.last.CPU-s.mark.CPU) / float64(tail), tail})
	}
	u.CPUP95 = math.Round(p95(cores)*100) / 100
	if !s.noMemory {
		for _, h := range s.held {
			u.MemoryPeakBytes = max(u.MemoryPeakBytes, int64(h.v))
		}
		u.MemoryP95Bytes = int64(p95(s.held))
		u.MemoryTotalBytes = s.last.MemoryTotal
	}
	return u
}

// p95 is the value that the rest are at or below for 95% of the time.
func p95(vs []weighted) float64 {
	vs = slices.Clone(vs)
	slices.SortFunc(vs, func(a, b weighted) int { return cmp.Compare(a.v, b.v) })
	var total, seen time.Duration
	for _, v := range vs {
		total += v.dur
	}
	for _, v := range vs {
		if seen += v.dur; float64(seen) >= 0.95*float64(total) {
			return v.v
		}
	}
	return 0
}
