package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// A run whose runner is full waits in the queue (A133). These drive a whole
// agent with the two runners of the machine it went wrong on: one macOS place,
// two Docker ones, and so three workers.

const twoRunners = `
[[runner]]
name        = "macos"
executor    = "native"
labels      = ["macos"]
concurrency = 1

  [runner.native]
  min_free_gb = 0.001

[[runner]]
name        = "docker"
executor    = "docker"
labels      = ["linux"]
concurrency = 2

  [runner.docker]
  default_image = "alpine:3"
  min_free_gb   = 0.001
`

const twoRunnerJobs = `version: 1

jobs:
  apple:
    runs_on: [macos]
    timeout: 2m
    steps:
      - run: xcodebuild
  linux:
    runs_on: [linux]
    timeout: 2m
    steps:
      - run: make
  signed:
    runs_on: [macos]
    timeout: 2m
    concurrency_group: keychain
    steps:
      - run: sign
  signed-linux:
    runs_on: [linux]
    timeout: 2m
    concurrency_group: keychain
    steps:
      - run: sign
  warm:
    runs_on: [macos]
    timeout: 2m
    workspace: warm
    steps:
      - run: xcodebuild
`

// machine is an agent with an executor of its own for each runner.
type machine struct {
	*testAgent
	cfg    *config.Config
	db     *store.DB
	mac    *fakeExecutor
	docker *fakeExecutor
}

func newMachine(t *testing.T, mutate func(*Options)) *machine {
	t.Helper()
	if !hasGit(t) {
		t.Skip("git is not installed; the registry is read from a real checkout (INV-5)")
	}
	repo := shortTempDir(t)
	newRepo(t, repo, twoRunnerJobs)
	m := &machine{cfg: newConfigDir(t, configOptions{repoURL: repo, runners: twoRunners})}
	m.db = openStore(t, m.cfg)
	m.start(t, mutate)
	return m
}

// start makes the agent, with executors nothing has used.
func (m *machine) start(t *testing.T, mutate func(*Options)) {
	t.Helper()
	m.mac, m.docker = newFakeExecutor(t, "native"), newFakeExecutor(t, "docker")
	m.mac.until = make(chan struct{})
	m.testAgent = newTestAgent(t, m.cfg, func(o *Options) {
		o.NewExecutor = func(r *config.Runner, _ config.Paths) (executor.Executor, error) {
			if r.Name == "macos" {
				return m.mac, nil
			}
			return m.docker, nil
		}
		if mutate != nil {
			mutate(o)
		}
	})
}

// queue puts runs in the queue in the order given, whatever their job.
func (m *machine) queue(t *testing.T, job string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := m.db.Create(t.Context(), store.Run{
			ID: id, Repo: "app", Job: job, Ref: "main", State: protocol.StateQueued, OriginKind: "cli", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.db.Enqueue(t.Context(), id, 0); err != nil {
			t.Fatal(err)
		}
	}
	m.ring()
}

func (m *machine) get(t *testing.T, id string) store.Run {
	t.Helper()
	r, err := m.db.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// occupy starts the agent, and a run that keeps macos until m.mac.until closes.
func (m *machine) occupy(t *testing.T, id string) *running {
	t.Helper()
	r := m.run(t)
	m.queue(t, "apple", id)
	waitState(t, m.cfg, id, 30*time.Second, protocol.StateRunning)
	return r
}

// waits blocks until the runs are in the queue for runner.
func (m *machine) waits(t *testing.T, runner string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		waitFor(t, id+" to wait for "+runner, 30*time.Second, func() bool {
			r := m.get(t, id)
			if r.State.IsTerminal() {
				t.Fatalf("%s ended %s (%s): %s", id, r.State, r.ErrorCode, r.ErrorMsg)
			}
			return r.State == protocol.StateQueued && r.Runner == runner
		})
	}
}

func (m *machine) succeeds(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		r := waitState(t, m.cfg, id, 60*time.Second, protocol.TerminalStates()...)
		if r.State != protocol.StateSucceeded {
			t.Fatalf("%s ended %s (%s): %s", id, r.State, r.ErrorCode, r.ErrorMsg)
		}
	}
}

func (f *fakeExecutor) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.prepared)
}

func (m *machine) log(t *testing.T, id string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(m.cfg.Paths.Logs, id+".log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Three macOS jobs and a Linux one, on a machine with one macOS place, two
// Docker ones and three workers. The Linux job has nothing to wait for.
func TestAJobForAFreeRunnerDoesNotWaitForAFullOne(t *testing.T) {
	m := newMachine(t, nil)
	m.queue(t, "apple", "r_mac1", "r_mac2", "r_mac3")
	m.queue(t, "linux", "r_linux")
	m.run(t)

	m.succeeds(t, "r_linux") // while a macOS one is still building
	macs := []string{"r_mac1", "r_mac2", "r_mac3"}
	waitFor(t, "one of three to build and two to wait", 30*time.Second, func() bool {
		building, waiting := 0, 0
		for _, id := range macs {
			switch r := m.get(t, id); {
			case r.State == protocol.StateRunning:
				building++
			case r.State == protocol.StateQueued && r.Runner == "macos":
				waiting++
				if r.StartedAt != nil {
					t.Errorf("%s waits, and says that it started at %s", id, r.StartedAt)
				}
			}
		}
		return building == 1 && waiting == 2
	})
	close(m.mac.until)
	m.succeeds(t, macs...)
	if m.mac.peak != 1 {
		t.Errorf("%d macOS jobs at once on a runner for one", m.mac.peak)
	}
}

// However long the runner is busy, the run that waits for it is neither failed
// for it nor charged for it: the job's own two minutes begin with its turn.
func TestAWaitForARunnerIsNoTimeOfTheJobs(t *testing.T) {
	var ahead atomic.Int64
	m := newMachine(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	m.occupy(t, "r_long")
	m.queue(t, "apple", "r_next")
	m.waits(t, "macos", "r_next")

	const busy = 3 * time.Hour
	ahead.Store(int64(busy))
	time.Sleep(200 * time.Millisecond) // ten looks at the queue
	m.waits(t, "macos", "r_next")

	close(m.mac.until)
	m.succeeds(t, "r_long", "r_next")
	r := m.get(t, "r_next")
	if r.StartedAt == nil || r.StartedAt.Before(r.CreatedAt.Add(busy)) {
		t.Errorf("started at %v, want after the %s it waited", r.StartedAt, busy)
	}
	// Its log says what it waited for, once, however often the queue was
	// looked at, and goes on where it stopped.
	log := m.log(t, "r_next")
	if n := strings.Count(log, `runner "macos" runs 1 at a time, and r_long has it`); n != 1 {
		t.Errorf("the log says %d times what it waited for, want once:\n%s", n, log)
	}
	if !strings.Contains(log, "run succeeded") {
		t.Errorf("the log ends with the wait:\n%s", log)
	}
}

// A place goes to who came first: neither being sent back nor a job that
// arrives as the place becomes free costs a run its turn.
func TestRunsForOneRunnerTakeTurnsInTheOrderTheyCame(t *testing.T) {
	m := newMachine(t, nil)
	m.run(t)
	var want []string
	for i := range 6 {
		id := fmt.Sprintf("r_%d", i)
		want = append(want, id)
		m.queue(t, "apple", id)
		switch {
		case i == 0:
			waitState(t, m.cfg, id, 30*time.Second, protocol.StateRunning)
		case i < 4:
			m.waits(t, "macos", id)
		case i == 4:
			close(m.mac.until) // the last two come as places are freed
		}
	}
	m.succeeds(t, want...)
	if got := m.mac.order(); !slices.Equal(got, want) {
		t.Errorf("built in the order %q, want %q", got, want)
	}
}

func TestARunThatWaitsForItsRunnerCanBeCancelled(t *testing.T) {
	m := newMachine(t, nil)
	m.occupy(t, "r_first")
	m.queue(t, "apple", "r_stopped", "r_last")
	m.waits(t, "macos", "r_stopped", "r_last")
	if err := m.orch.Cancel(t.Context(), protocol.CancelRequest{ID: "r_stopped", Actor: "tester"}); err != nil {
		t.Fatal(err)
	}
	if r := m.get(t, "r_stopped"); r.State != protocol.StateCancelled {
		t.Fatalf("it is %s", r.State)
	}
	close(m.mac.until)
	m.succeeds(t, "r_first", "r_last")
	if slices.Contains(m.mac.order(), "r_stopped") {
		t.Error("it was built all the same")
	}
}

// Nothing of a waiting run is in the agent alone: the next one has it, in its
// place, and does not take it for one the agent died in.
func TestARunThatWaitsForItsRunnerOutlivesTheAgent(t *testing.T) {
	m := newMachine(t, nil)
	r := m.occupy(t, "r_first")
	m.queue(t, "apple", "r_second", "r_third")
	m.waits(t, "macos", "r_second", "r_third")
	r.stop()
	waitFor(t, "the agent to drain", 10*time.Second, m.draining.Load)
	close(m.mac.until)
	if err := r.wait(t, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	m.succeeds(t, "r_first")
	m.waits(t, "macos", "r_second", "r_third")

	m.start(t, nil)
	close(m.mac.until)
	m.run(t)
	m.succeeds(t, "r_second", "r_third")
	if want := []string{"r_second", "r_third"}; !slices.Equal(m.mac.order(), want) {
		t.Errorf("built in the order %q, want %q", m.mac.order(), want)
	}
}

// Self-update waits for a machine with nothing to do, and a job that waits is
// something to do for the next agent as well as for this one.
func TestARunThatWaitsForItsRunnerIsNoWorkInHand(t *testing.T) {
	m := newMachine(t, nil)
	m.occupy(t, "r_first")
	m.queue(t, "apple", "r_second")
	m.waits(t, "macos", "r_second")
	waitFor(t, "one run in hand", 10*time.Second, func() bool { return m.activeRuns() == 1 })
	close(m.mac.until)
	m.succeeds(t, "r_first", "r_second")
}

// Many jobs for both runners, coming and going. The limits are Apple's as well
// as the machine's.
func TestNoRunnerEverHasMoreThanItsLimit(t *testing.T) {
	m := newMachine(t, func(o *Options) { o.ClaimInterval = 5 * time.Millisecond })
	close(m.mac.until)
	m.mac.hold, m.docker.hold = 5*time.Millisecond, 5*time.Millisecond
	m.run(t)
	var ids []string
	for i := range 12 {
		a, b := fmt.Sprintf("r_mac%d", i), fmt.Sprintf("r_linux%d", i)
		m.queue(t, "apple", a)
		m.queue(t, "linux", b)
		ids = append(ids, a, b)
	}
	m.succeeds(t, ids...)
	if m.mac.peak != 1 || m.docker.peak > 2 {
		t.Errorf("%d and %d at once on runners for 1 and 2", m.mac.peak, m.docker.peak)
	}
	if n := len(m.mac.order()) + len(m.docker.order()); n != len(ids) {
		t.Errorf("%d builds of %d runs", n, len(ids))
	}
}

// What a run waits for is only when to look at it again. A reload may send its
// labels to another runner, so none is remembered past one.
func TestAReloadForgetsWhichRunnerARunWaitsFor(t *testing.T) {
	m := newMachine(t, nil)
	m.occupy(t, "r_first")
	m.queue(t, "apple", "r_second")
	m.waits(t, "macos", "r_second")
	before := len(m.log(t, "r_second"))
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	// Looked at once more, and it waits for the same one again.
	waitFor(t, "the run to be looked at again", 30*time.Second, func() bool { return len(m.log(t, "r_second")) > before })
	m.waits(t, "macos", "r_second")
	close(m.mac.until)
	m.succeeds(t, "r_first", "r_second")
}

// A run that waits for its runner holds no concurrency group, no warm
// workspace and no place, so no two can wait for each other.
func TestARunThatWaitsForItsRunnerHoldsNothingAnotherNeeds(t *testing.T) {
	m := newMachine(t, nil)
	m.occupy(t, "r_first")
	m.queue(t, "signed", "r_signed")
	m.queue(t, "warm", "r_warm1", "r_warm2")
	m.waits(t, "macos", "r_signed", "r_warm1", "r_warm2")
	m.queue(t, "signed-linux", "r_group")
	m.succeeds(t, "r_group")
	close(m.mac.until)
	m.succeeds(t, "r_first", "r_signed", "r_warm1", "r_warm2")
}

// A runner that went dark keeps the runs that wait for it, and they start when
// it is back.
func TestARunWaitsForARunnerThatWentDark(t *testing.T) {
	m := newMachine(t, nil)
	m.occupy(t, "r_first")
	m.queue(t, "apple", "r_second")
	m.waits(t, "macos", "r_second")
	m.mac.setPreflight(errBoom)
	waitFor(t, "the runner to be unavailable", 10*time.Second, func() bool { return !m.runners[0].isAvailable() })
	close(m.mac.until)
	m.succeeds(t, "r_first")
	time.Sleep(200 * time.Millisecond)
	m.waits(t, "macos", "r_second")
	m.mac.setPreflight(nil)
	m.succeeds(t, "r_second")
}

// The doorbell alone gets a freed place taken at once: the ticker here never
// fires.
func TestAFreedPlaceIsTakenAtOnce(t *testing.T) {
	m := newMachine(t, func(o *Options) { o.ClaimInterval, o.PreflightInterval = time.Hour, time.Hour })
	m.occupy(t, "r_first")
	m.queue(t, "apple", "r_second", "r_third")
	m.queue(t, "linux", "r_linux")
	m.succeeds(t, "r_linux")
	m.waits(t, "macos", "r_second", "r_third")
	close(m.mac.until)
	m.succeeds(t, "r_first", "r_second", "r_third")
}

// byHand is a started agent whose pool has no workers, so that a test takes
// their steps itself and decides what comes between two of them.
func (m *machine) byHand(t *testing.T) {
	t.Helper()
	close(m.mac.until)
	if err := m.Agent.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.stop(context.Background()) })
	m.startPool(t.Context())
}

func newMachineByHand(t *testing.T) *machine {
	t.Helper()
	m := newMachine(t, func(o *Options) { o.Once = true }) // no workers
	m.byHand(t)
	return m
}

// held is what stops an agent from taking work on.
var held = map[string]func(*machine){
	"draining": func(m *machine) { m.beginDrain() },
	"a pause":  func(m *machine) { m.pauseClaims() },
}

// A worker looks whether it may claim, and then claims. An agent that begins to
// stop between the two is an agent that has stopped.
func TestAWorkerThatWasAboutToClaimLeavesTheRun(t *testing.T) {
	for name, hold := range held {
		t.Run(name, func(t *testing.T) {
			m := newMachineByHand(t)
			m.queue(t, "apple", "r_next")
			if !m.pool.accepts() {
				t.Fatal("control: the pool takes no work")
			}
			hold(m)
			if r, err := m.claimOne(t.Context()); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("claimed %q, %v", r.ID, err)
			}
			if r := m.get(t, "r_next"); r.State != protocol.StateQueued {
				t.Errorf("it is %s", r.State)
			}
		})
	}
}

// A run that was claimed before, and has not had its turn, has not begun. It is
// left for the agent that comes next, in the place it had, also when its runner
// was kept for it from the claim on.
func TestARunWithoutItsTurnGoesBackWhenTheAgentStops(t *testing.T) {
	for name, hold := range held {
		for _, job := range []string{"apple", "warm", "signed"} {
			t.Run(name+"/"+job, func(t *testing.T) {
				m := newMachineByHand(t)
				m.queue(t, job, "r_first")
				m.queue(t, "apple", "r_second")
				if err := m.db.SetRunner(t.Context(), "r_first", "macos"); err != nil { // it waited before
					t.Fatal(err)
				}
				r, err := m.claimOne(t.Context())
				if err != nil || r.ID != "r_first" {
					t.Fatalf("claimed %q, %v", r.ID, err)
				}
				hold(m)
				m.pool.execute(t.Context(), r)

				if got := m.mac.order(); len(got) != 0 {
					t.Errorf("an agent that stops began %q", got)
				}
				if got := m.get(t, "r_first"); got.State != protocol.StateQueued {
					t.Fatalf("it is %s (%s)", got.State, got.ErrorMsg)
				}
				if on := m.slots.holders("macos"); len(on) != 0 {
					t.Errorf("%q still has the runner", on)
				}
				if log := m.log(t, "r_first"); !strings.Contains(log, "waiting in the queue") {
					t.Errorf("its log does not say that it waits:\n%s", log)
				}

				// Whoever takes work next has it first.
				m.draining.Store(false)
				m.resumeClaims()
				if r, err = m.claimOne(t.Context()); err != nil || r.ID != "r_first" {
					t.Fatalf("next is %q, %v", r.ID, err)
				}
				m.pool.execute(t.Context(), r)
				m.succeeds(t, "r_first")
			})
		}
	}
}

// A run that has begun is not one of those: shutdown_grace is for it.
func TestARunThatHadItsTurnIsFinishedByAnAgentThatStops(t *testing.T) {
	m := newMachineByHand(t)
	m.queue(t, "apple", "r_first")
	r, err := m.claimOne(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m.mac.emit = func(io.Writer) { m.beginDrain() }
	m.pool.execute(t.Context(), r)
	m.succeeds(t, "r_first")
	if !m.Draining() {
		t.Error("control: it did not begin to stop during the run")
	}
}
