package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
)

func testRunnerState(name string, concurrency int) *runnerState {
	r := newRunnerState(&config.Runner{
		Name:        name,
		Executor:    config.ExecutorDocker,
		Concurrency: concurrency,
	}, nil, nil)
	r.setAvailable(true, "")
	return r
}

// quiet is slots that tell nobody when a place is freed.
func quiet(runners ...*runnerState) *slots { return newSlots(runners, func() {}) }

// A slot limit that is not enforced is not a limit, and on a Tart runner it is
// Apple's licence ceiling rather than a tuning parameter: two guest VMs per
// host, full stop (§13.2). This pins that a third has to wait.
func TestSlotsEnforceTheRunnerConcurrencyLimit(t *testing.T) {
	s := quiet(testRunnerState("tart", 2), testRunnerState("docker", 1))
	for _, id := range []string{"r_a", "r_b"} {
		if !s.take("tart", id, 0) {
			t.Fatalf("no place for %s", id)
		}
	}
	if s.take("tart", "r_c", 0) {
		t.Fatal("a third run took a slot on a runner with concurrency 2")
	}
	if got := s.full(); !slices.Equal(got, []string{"tart"}) {
		t.Errorf("full: %q", got)
	}
	s.release("r_a")
	if s.take("tart", "r_c", 1) {
		t.Error("a run took the place that is left for one that came first")
	}
	if !s.take("tart", "r_c", 0) {
		t.Error("the slot was not returned")
	}
	if s.take("nope", "r_x", 0) {
		t.Error("a run has a place on a runner that does not exist")
	}
}

// Taking is idempotent per run, because the pool releases by run id as well as
// the run's own teardown. Double accounting would leak the slot on every run.
// Each place given back is told once, and moving to another runner gives one
// back.
func TestSlotsAreIdempotentPerRun(t *testing.T) {
	freed := 0
	s := newSlots([]*runnerState{testRunnerState("one", 1), testRunnerState("two", 1)}, func() { freed++ })
	for range 3 {
		if !s.take("one", "r_same", 0) {
			t.Fatal("re-acquiring for the same run should be free")
		}
	}
	if !s.take("two", "r_same", 0) || !s.take("one", "r_next", 0) {
		t.Error("a run that moved kept both places")
	}
	s.release("r_same")
	s.release("r_same") // the pool's belt to the teardown's braces
	if freed != 2 {
		t.Errorf("told of %d places freed, want 2", freed)
	}
	if got := s.holders("two"); len(got) != 0 {
		t.Errorf("%q has the place still", got)
	}
}

// §20: never accept a run onto a runner that cannot execute it.
//
// The refusal has to happen at Prepare rather than at the claim, because a
// worker cannot know which runner a queued run needs until gate 13 has read
// jobs.yaml off the checkout (amendment A12). Prepare is the last place the
// answer exists and the first place it is known.
func TestGatedExecutorRefusesAnUnavailableRunner(t *testing.T) {
	fx := newFakeExecutor(t, "docker")
	state := testRunnerState("docker-1", 1)
	state.ex = fx
	g := &gatedExecutor{inner: fx, state: state, slots: quiet(state)}

	state.setAvailable(false, "docker daemon unreachable")
	_, err := g.Prepare(context.Background(), executor.Spec{RunID: "r_x"})
	if !errors.Is(err, ErrRunnerUnavailable) {
		t.Fatalf("Prepare on an unavailable runner = %v, want ErrRunnerUnavailable", err)
	}
	if !strings.Contains(err.Error(), "docker daemon unreachable") {
		t.Errorf("the refusal must carry the preflight reason: %v", err)
	}

	// Recovery is automatic; §20 is explicit that a runner comes back on its
	// own when the next check passes.
	state.setAvailable(true, "")
	env, err := g.Prepare(context.Background(), executor.Spec{RunID: "r_x"})
	if err != nil {
		t.Fatalf("Prepare after recovery: %v", err)
	}
	if err := env.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// asking is a fake executor whose steps find one tool.
type asking struct{ *fakeExecutor }

func (asking) AskTools(_ context.Context, login bool, q []executor.ToolQuery) []executor.ToolAnswer {
	return []executor.ToolAnswer{{Path: "/bin/" + q[0].Program, Said: fmt.Sprint(login)}}
}

// A job's versions are chosen, and its missing tools found, by asking the
// runner. The wrapper every runner of an agent has passes that on, and says
// nothing is known of one that cannot be asked.
func TestGatedExecutorAsksForTools(t *testing.T) {
	q := []executor.ToolQuery{{Program: "go"}}
	g := &gatedExecutor{inner: asking{newFakeExecutor(t, "native")}}
	if got := g.AskTools(t.Context(), true, q); len(got) != 1 || got[0] != (executor.ToolAnswer{Path: "/bin/go", Said: "true"}) {
		t.Errorf("answered %+v", got)
	}
	g.inner = newFakeExecutor(t, "docker")
	if got := g.AskTools(t.Context(), true, q); len(got) != 1 || got[0] != (executor.ToolAnswer{Unsure: true}) {
		t.Errorf("one that cannot be asked answered %+v", got)
	}
}

// Whatever way a run came to a full runner, no environment is made for it.
func TestGatedExecutorRefusesARunWithoutAPlace(t *testing.T) {
	fx := newFakeExecutor(t, "docker")
	state := testRunnerState("docker-1", 1)
	state.ex = fx
	s := quiet(state)
	g := &gatedExecutor{inner: fx, state: state, slots: s}
	if !s.take("docker-1", "r_has", 0) {
		t.Fatal("no place on an empty runner")
	}
	if _, err := g.Prepare(t.Context(), executor.Spec{RunID: "r_has"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Prepare(t.Context(), executor.Spec{RunID: "r_not"}); err == nil {
		t.Error("a second environment on a runner for one")
	}
	if got := fx.order(); !slices.Equal(got, []string{"r_has"}) {
		t.Errorf("prepared %q", got)
	}
}

// Reap and Preflight are deliberately not gated: reconciliation and recovery
// both have to work precisely when the runner is unavailable, which is the one
// state where a gate would be tempting and wrong.
func TestGatedExecutorDoesNotGateReapOrPreflight(t *testing.T) {
	fx := newFakeExecutor(t, "docker")
	state := testRunnerState("docker-1", 1)
	state.ex = fx
	state.setAvailable(false, "down")
	g := &gatedExecutor{inner: fx, state: state, slots: quiet(state)}

	if err := g.Preflight(context.Background()); err != nil {
		t.Errorf("Preflight on an unavailable runner should still run: %v", err)
	}
	fx.leak(t, "r_orphan")
	reaped, err := g.Reap(context.Background(), func(string) bool { return false })
	if err != nil {
		t.Fatalf("Reap on an unavailable runner: %v", err)
	}
	if len(reaped) != 1 {
		t.Errorf("Reap returned %d, want the orphan; a dark runner still has litter", len(reaped))
	}
	if g.Name() != "docker" {
		t.Errorf("Name = %q, want the inner executor's", g.Name())
	}
}
