package native

import (
	"math"
	"os/exec"
	"testing"
	"time"
)

// table is a machine whose processes a test sets.
type table struct {
	procs []proc
	uses  map[int]procUse
	clock int64
}

func (t *table) list() ([]proc, error)            { return t.procs, nil }
func (t *table) use(p proc) (procUse, bool)       { u, ok := t.uses[p.pid]; return u, ok }
func (t *table) holds() bool                      { return true }
func (t *table) now() int64                       { return t.clock }
func (t *table) set(ps []proc, u map[int]procUse) { t.procs, t.uses = ps, u }

func sec(cpu float64, held int64) procUse {
	return procUse{cpu: time.Duration(math.Round(cpu * float64(time.Second))), held: held}
}

func looked(t *testing.T, tr *tracker, cpu float64, held int64) {
	t.Helper()
	u, err := tr.look()
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Duration(math.Round(cpu * float64(time.Second))); u.CPU != want || u.Memory != held {
		t.Errorf("used %s and holds %d, want %s and %d", u.CPU, u.Memory, want, held)
	}
}

// The run's processes are its steps', whoever's children they are by now, and
// nobody else's.
func TestTracker_FollowsWhatTheStepsStarted(t *testing.T) {
	tb := &table{clock: 100}
	tr := newTracker(tb)
	tr.started(10)
	other := proc{pid: 90, ppid: 1, pgid: 90, start: 50}
	tb.set([]proc{other, {pid: 10, ppid: 5, pgid: 10, start: 101}, {pid: 11, ppid: 10, pgid: 10, start: 102},
		{pid: 12, ppid: 11, pgid: 12, start: 103}}, map[int]procUse{90: sec(500, 1<<30), 10: sec(1, 10), 11: sec(2, 20), 12: sec(3, 30)})
	looked(t, tr, 6, 60)

	// 11 ends and 10 has waited for it: its time is in 10's now, and is not
	// counted twice. 12 is a daemon that outlives it, and starts a child.
	tb.set([]proc{other, {pid: 10, ppid: 5, pgid: 10, start: 101}, {pid: 12, ppid: 1, pgid: 12, start: 103},
		{pid: 13, ppid: 12, pgid: 13, start: 110}}, map[int]procUse{90: sec(600, 1<<30), 10: sec(1+2.5, 10), 12: sec(4, 30), 13: sec(1, 5)})
	looked(t, tr, 8.5, 45)

	// The daemon ends. launchd waits for it and tells nobody, so what it had
	// used stays. Another process has its pid now.
	tb.set([]proc{other, {pid: 10, ppid: 5, pgid: 10, start: 101}, {pid: 12, ppid: 1, pgid: 12, start: 200}},
		map[int]procUse{90: sec(600, 1<<30), 10: sec(3.5, 10), 12: sec(77, 7)})
	looked(t, tr, 8.5, 10)
}

// A simulator is started by launchd. One that booted since the run began is
// the run's, and one that was up already is said to be left out.
func TestTracker_CountsSimulatorsThatBootedDuringTheRun(t *testing.T) {
	tb := &table{clock: 100}
	tr := newTracker(tb)
	tb.set([]proc{{pid: 20, ppid: 1, start: 40, name: simulatorRoot}, {pid: 21, ppid: 20, start: 41},
		{pid: 30, ppid: 1, start: 140, name: simulatorRoot}, {pid: 31, ppid: 30, start: 141}},
		map[int]procUse{20: sec(9, 900), 21: sec(9, 900), 30: sec(1, 100), 31: sec(2, 200)})
	looked(t, tr, 3, 300)
	if u, _ := tr.look(); u.Simulators != 1 || u.SimulatorsLeftOut != 1 {
		t.Errorf("simulators: %d counted and %d left out", u.Simulators, u.SimulatorsLeftOut)
	}
}

// Of a step that is over, its shell's own account counts, once, for all that
// the shell waited for.
func TestTracker_AStepsShellHasTheLastWord(t *testing.T) {
	tb := &table{}
	tr := newTracker(tb)
	cmd := exec.Command("sh", "-c", "i=0; while [ $i -lt 100000 ]; do i=$((i+1)); done")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	tr.started(pid)
	tb.set([]proc{{pid: pid, ppid: 5, pgid: pid, start: 1}, {pid: pid + 1, ppid: pid, pgid: pid, start: 2}},
		map[int]procUse{pid: sec(0, 1), pid + 1: sec(0.001, 1)})
	looked(t, tr, 0.001, 2)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	tr.ended(cmd)
	tr.ended(cmd)
	tb.set(nil, nil)
	want := (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds()
	looked(t, tr, want, 0)
	looked(t, tr, want, 0)
}
