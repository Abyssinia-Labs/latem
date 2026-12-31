package native

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

var _ executor.Measurable = (*runEnv)(nil)

// simulatorRoot is the process that every process of one booted iOS simulator
// descends from. launchd starts it, not the step that asked for the simulator,
// so no process tree of a step has it.
const simulatorRoot = "launchd_sim"

// proc is one process of the machine's. Its pid and start together are its own
// for good; a pid alone is given out again.
type proc struct {
	pid, ppid, pgid int
	start           int64
	name            string
}

type procKey struct {
	pid   int
	start int64
}

// procUse is what a process used until now: itself, and with the children it
// has waited for, whose time the system adds to its own. held is the memory it
// holds, on a system that says so.
type procUse struct {
	cpu  time.Duration
	held int64
}

// procTable is the machine's processes, by the two questions the tracker has.
type procTable interface {
	list() ([]proc, error)
	// use is false for a process that has ended or isn't this user's.
	use(p proc) (procUse, bool)
	// holds is whether use knows the memory.
	holds() bool
	// now is this moment, as proc.start counts.
	now() int64
}

// tracker follows the processes of one run (A134).
//
// They are the steps' own, everything those started, and on a Mac each
// simulator that booted since the run began. A process that was once the run's
// stays so: a daemon outlives the shell that started it and then has launchd
// for its parent. What it cannot see is one that detached between two looks,
// and what a service that ran before the run did for it: a simulator that was
// up already, a Gradle daemon an earlier job left, a container a step started
// through Docker.
//
// The CPU time is right however rarely it looks. A process that ends adds its
// time to the parent that waits for it, and a step's shell reports all of its
// own as it ends ([tracker.ended]).
type tracker struct {
	table procTable

	mu    sync.Mutex
	began int64
	// steps are the running steps' shells, by pid.
	steps map[int]bool
	ours  map[procKey]*member
	// over are the shells that ended since the last look, which waited for what
	// ended with them.
	over map[int]bool
	// gone is the time of what has ended and no process of ours has taken over.
	gone                  time.Duration
	simulators, simsStood map[procKey]bool
}

type member struct {
	ppid int
	cpu  time.Duration
}

// newTracker is a tracker for a run that begins now, or nil on a system with
// no table.
func newTracker(t procTable) *tracker {
	if t == nil {
		return nil
	}
	return &tracker{table: t, began: t.now(), steps: map[int]bool{}, over: map[int]bool{}, ours: map[procKey]*member{},
		simulators: map[procKey]bool{}, simsStood: map[procKey]bool{}}
}

// started takes in a step's shell.
func (t *tracker) started(pid int) {
	if t == nil || pid <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.steps[pid] = true
}

// ended lets a step's shell go, with the CPU time that it and all it waited for
// had used in the end.
func (t *tracker) ended(cmd *exec.Cmd) {
	pid := processGroupOf(cmd)
	if t == nil || pid <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.steps[pid] {
		return
	}
	delete(t.steps, pid)
	t.over[pid] = true
	for k := range t.ours {
		if k.pid == pid {
			delete(t.ours, k)
		}
	}
	if ps := cmd.ProcessState; ps != nil {
		t.gone += ps.UserTime() + ps.SystemTime()
	}
}

// look reads the machine once.
func (t *tracker) look() (executor.Usage, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	procs, err := t.table.list()
	if err != nil {
		return executor.Usage{}, err
	}

	kids := make(map[int][]proc, len(procs))
	var queue []proc
	for _, p := range procs {
		kids[p.ppid] = append(kids[p.ppid], p)
		k := procKey{p.pid, p.start}
		switch {
		case p.name == simulatorRoot && p.start < t.began:
			t.simsStood[k] = true
		case p.name == simulatorRoot:
			t.simulators[k] = true
			queue = append(queue, p)
		case t.ours[k] != nil, t.steps[p.pid], t.steps[p.pgid]:
			queue = append(queue, p)
		}
	}
	live, livePIDs := make(map[procKey]*member, len(t.ours)), make(map[int]bool, len(t.ours))
	var held int64
	for len(queue) > 0 {
		p := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		k := procKey{p.pid, p.start}
		if live[k] != nil {
			continue
		}
		m := &member{ppid: p.ppid}
		if was := t.ours[k]; was != nil {
			m.cpu = was.cpu
		}
		if u, ok := t.table.use(p); ok {
			m.cpu = max(m.cpu, u.cpu)
			held += u.held
		}
		live[k], livePIDs[p.pid] = m, true
		queue = append(queue, kids[p.pid]...)
	}
	// What has ended since. Its time is in the numbers of the nearest process
	// above it that has not, when that is ours, since each one waited for the
	// next. With none, nobody has it but this.
	ended := make(map[int]*member)
	for k, m := range t.ours {
		if live[k] == nil {
			ended[k.pid] = m
		}
	}
	for pid, m := range ended {
		if !t.steps[pid] && !t.takenOver(m, ended, livePIDs) {
			t.gone += m.cpu
		}
	}
	t.ours = live
	clear(t.over)

	u := executor.Usage{Method: protocol.UsageProcesses, At: time.Now(), CPU: t.gone, CPUs: float64(runtime.NumCPU()),
		Memory: held, HasMemory: t.table.holds(), Simulators: len(t.simulators), SimulatorsLeftOut: len(t.simsStood)}
	for _, m := range live {
		u.CPU += m.cpu
	}
	if u.HasMemory {
		u.MemoryTotal = machineMemory()
	}
	return u, nil
}

// takenOver reports whether the time of m, which has ended, is in the numbers
// of a process of the run's above it, or will be in its shell's.
func (t *tracker) takenOver(m *member, ended map[int]*member, live map[int]bool) bool {
	for range len(ended) + 1 { // so that a pid given out again makes no circle
		if live[m.ppid] || t.steps[m.ppid] || t.over[m.ppid] {
			return true
		}
		if m = ended[m.ppid]; m == nil {
			return false
		}
	}
	return false
}

// Usage reads the run's processes (A134).
func (e *runEnv) Usage(context.Context) (executor.Usage, error) {
	if e.procs == nil {
		return executor.Usage{}, errors.New("native: this system's processes cannot be measured")
	}
	return e.procs.look()
}

// CPUWait is not known: neither system says it of a group of processes, only
// of each one while it is there.
func (e *runEnv) CPUWait(context.Context) (time.Duration, bool) { return 0, false }
