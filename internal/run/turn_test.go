package run

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// oneAtATime is an agent whose runners each have one place.
type oneAtATime struct {
	mu   sync.Mutex
	held map[string]string // runner → run
	// asked is called before each answer.
	asked func(runID string)
}

func (s *oneAtATime) Take(_ context.Context, r store.Run, runner string) (string, bool) {
	if s.asked != nil {
		s.asked(r.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if by := s.held[runner]; by != "" && by != r.ID {
		return fmt.Sprintf("runner %q is %s's", runner, by), false
	}
	s.held[runner] = r.ID
	return "", true
}

func (s *oneAtATime) Free(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for runner, by := range s.held {
		if by == runID {
			delete(s.held, runner)
		}
	}
}

func (s *oneAtATime) full() (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for runner := range s.held {
		out = append(out, runner)
	}
	return out
}

// taken is slots on which another run has the only runner.
func taken() *oneAtATime { return &oneAtATime{held: map[string]string{"docker-1": "other"}} }

// again claims the next run as an agent does and drives it.
func (h *harness) again(o *Orchestrator) Result {
	h.t.Helper()
	r, err := h.db.ClaimNext(h.t.Context(), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	res, err := o.Execute(h.t.Context(), r)
	if err != nil {
		h.t.Fatal(err)
	}
	return res
}

func (h *harness) admit(o *Orchestrator, req protocol.RunRequest) {
	h.t.Helper()
	if _, err := o.Admit(h.t.Context(), req, 3); err != nil {
		h.t.Fatal(err)
	}
}

// A run whose runner is full goes back to its place in the queue, with the
// deadline it had, and starts when its turn comes: the wait is none of the
// job's time, on this machine or at a control plane.
func TestTurn_AFullRunnerSendsARunBack(t *testing.T) {
	h := newHarness(t)
	slots := taken()
	h.opts.Slots = slots
	now := time.Now().Truncate(time.Second)
	h.opts.Now = func() time.Time { return now }
	o := h.build()
	h.admit(o, h.request("secretive"))
	arrived := now

	now = now.Add(time.Hour)
	res := h.again(o)
	if !res.Requeued || res.State != protocol.StateQueued || res.Runner != "docker-1" {
		t.Fatalf("res = %+v", res)
	}
	row := mustGet(t, h.db, "run1")
	if row.State != protocol.StateQueued || row.Runner != "docker-1" || row.StartedAt != nil {
		t.Errorf("it waits as %+v", row)
	}
	if ttl := row.ExpiresAt.Sub(arrived); ttl > 24*time.Hour+time.Minute || ttl < 24*time.Hour-time.Minute {
		t.Errorf("it may wait %s from when it came, want the queue's 24h: not longer for each look", ttl)
	}
	if asked := h.secret.lookedUp(); len(asked) > 0 || h.exec.prepared != 0 {
		t.Errorf("a run that waits read %q and prepared %d environments", asked, h.exec.prepared)
	}
	if o.IsLive("run1") {
		t.Error("a run that waits is still executing")
	}
	// Left until its runner has room, and claimed from the place it had.
	if got := o.Waiting(slots.full(), nil); !slices.Equal(got, []string{"run1"}) {
		t.Errorf("waiting: %q", got)
	}
	slots.Free("other")
	if got := o.Waiting(slots.full(), nil); len(got) != 0 {
		t.Errorf("waiting for a runner with room: %q", got)
	}
	if got := o.Waiting(nil, []string{"docker-1"}); len(got) != 1 {
		t.Error("claimed for a runner that is dark")
	}
	r, err := h.db.ClaimNext(t.Context(), nil)
	if err != nil || r.Priority != 3 || r.QueuedAt.After(arrived.Add(time.Minute)) {
		t.Fatalf("claimed %+v, %v", r, err)
	}

	now = now.Add(5 * time.Hour)
	if res, err = o.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	succeeded(t, res)
	if row := mustGet(t, h.db, "run1"); !row.StartedAt.Equal(now) {
		t.Errorf("started at %s, want its turn at %s", row.StartedAt, now)
	}
	if got := slots.full(); len(got) != 0 {
		t.Errorf("%q is still taken", got)
	}

	// A control plane keeps to the first of each state it hears, so the
	// `running` is what tells it when the job started.
	waitFor(t, "every report", func() bool {
		s := h.broker.states("run1")
		return len(s) > 0 && s[len(s)-1] == protocol.StateSucceeded
	})
	want := []protocol.RunState{protocol.StateQueued, protocol.StatePreparing, protocol.StateQueued, protocol.StatePreparing,
		protocol.StateRunning, protocol.StateCollecting, protocol.StateSucceeded}
	if got := h.broker.states("run1"); !slices.Equal(got, want) {
		t.Errorf("reported %v, want %v", got, want)
	}
	for _, r := range h.broker.updates() {
		if r.update.State == protocol.StateRunning && (r.update.StartedAt == nil || !r.update.StartedAt.Equal(now)) {
			t.Errorf("running since %v, want %s", r.update.StartedAt, now)
		}
	}

	// One log, whose lines have one count.
	log := h.logContents("run1")
	if strings.Count(log, "is other's; waiting in the queue") != 1 || !strings.Contains(log, "run succeeded") {
		t.Errorf("the log:\n%s", log)
	}
	for i, f := range h.broker.lines() {
		if f.Seq != uint64(i+1) {
			t.Fatalf("line %d has number %d: %s", i+1, f.Seq, f.Line)
		}
	}
	if n := len(h.broker.lines()); n != strings.Count(log, "\n") {
		t.Errorf("%d lines sent, and the file has %d", n, strings.Count(log, "\n"))
	}
}

// A release is good once, so it is not spent on a run that has yet to wait.
func TestTurn_AWaitingRunHasItsReleaseStill(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	slots := taken()
	h.opts.Slots = slots
	o := h.build()
	req := h.deploy("run1")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).Text())
	if res := h.start(o, req, shipWorkflow); !res.Requeued {
		t.Fatalf("res = %+v", res)
	}
	if f, err := h.db.Facts(t.Context(), "run1"); err != nil || (f.ReleaseUsed != nil && *f.ReleaseUsed) {
		t.Errorf("its release is spent: %+v, %v", f, err)
	}
	if asked := h.secret.lookedUp(); len(asked) > 0 {
		t.Errorf("it read %q", asked)
	}
	slots.Free("other")
	h.writeWorkspaceFile("run1", deployPath, shipWorkflow)
	succeeded(t, h.again(o))
}

// A cancel that lands while a run is on its way back to the queue stops it,
// at whichever moment it comes.
func TestTurn_ACancelOnTheWayBackIsNotLost(t *testing.T) {
	stop := func(o *Orchestrator) {
		if err := o.Cancel(context.Background(), protocol.CancelRequest{ID: "run1", Reason: "not now"}); err != nil {
			t.Error(err)
		}
	}
	for name, at := range map[string]func(h *harness, o **Orchestrator){
		"as it asks for its place": func(h *harness, o **Orchestrator) {
			h.opts.Slots.(*oneAtATime).asked = func(string) { stop(*o) }
		},
		"as it is put back": func(h *harness, o **Orchestrator) {
			h.opts.Store = &hookStore{Store: h.db, requeue: func() { stop(*o) }}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.opts.Slots = taken()
			var o *Orchestrator
			at(h, &o)
			o = h.build()
			h.admit(o, h.request("test"))
			res := h.again(o)
			row := mustGet(t, h.db, "run1")
			if res.Requeued || row.State != protocol.StateCancelled || !strings.Contains(row.CancelReason, "not now") {
				t.Errorf("%+v, and stored %s (%q)", res, row.State, row.CancelReason)
			}
			if _, err := h.db.ClaimNext(t.Context(), nil); err == nil {
				t.Error("it can be claimed again")
			}
			if got := o.Waiting([]string{"docker-1"}, nil); len(got) != 0 {
				t.Errorf("%q is remembered as waiting", got)
			}
		})
	}
}

type hookStore struct {
	Store
	requeue func()
}

func (s *hookStore) Requeue(ctx context.Context, r store.Run, u protocol.Update) error {
	s.requeue()
	return s.Store.Requeue(ctx, r, u)
}

// A run that waits for a group is left until the group is free, and then has
// it before a run that came later, however far that one is.
func TestTurn_AGroupGoesToTheRunThatWaitedForIt(t *testing.T) {
	h := newHarness(t)
	o := h.build()
	if !o.groups.acquire("ios", "other") {
		t.Fatal("the group is not free")
	}
	h.admit(o, h.request("grouped"))
	if res := h.again(o); !res.Requeued {
		t.Fatalf("res = %+v", res)
	}
	if got := o.Waiting(nil, nil); !slices.Equal(got, []string{"run1"}) {
		t.Errorf("waiting: %q", got)
	}
	o.groups.release("ios", "other")
	if got := o.Waiting(nil, nil); len(got) != 0 {
		t.Errorf("waiting for a group that is free: %q", got)
	}
	h.exec.onPrepare = func(context.Context) {
		if by, _ := o.groups.holder("ios"); by != "run1" {
			t.Errorf("the group is %q's while the run that waited for it is prepared", by)
		}
	}
	r, err := h.db.ClaimNext(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := o.Execute(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	succeeded(t, res)
	if by, held := o.groups.holder("ios"); held {
		t.Errorf("%s has the group still", by)
	}
}

// What a run waits for was worked out by a config. The next one may have
// another answer, so the run is looked at again, also one that was on its way
// back as the config was applied.
func TestTurn_ANewConfigLooksAtEveryWaitingRunAgain(t *testing.T) {
	h := newHarness(t)
	slots := taken()
	h.opts.Slots = slots
	o := h.build()
	h.admit(o, h.request("test"))
	reload := func() { next := *h.cfg; o.SetConfig(&next) }
	h.again(o)
	reload()
	if got := o.Waiting(slots.full(), nil); len(got) != 0 {
		t.Errorf("%q waits by a config that is gone", got)
	}
	slots.asked = func(string) { reload() }
	h.again(o)
	if got := o.Waiting(slots.full(), nil); len(got) != 0 {
		t.Errorf("%q waits by the config before", got)
	}
}

// Two runs of a warm job: the one that lacks a place does not stand in line
// for the workspace, which the one with the place may need.
func TestTurn_AWarmJobHasItsPlaceBeforeItsWorkspace(t *testing.T) {
	h := warmHarness(t)
	h.opts.Slots = taken()
	o := h.build()
	h.admit(o, h.request("test"))
	if res := h.again(o); !res.Requeued || len(h.source.warm.keys) != 0 {
		t.Errorf("res = %+v, with %d warm workspaces taken", res, len(h.source.warm.keys))
	}
}

// A run that installs tools takes turns with the jobs, and waits like one.
func TestTurn_ASetupWaitsToo(t *testing.T) {
	m := newInstallMachine(t)
	slots := &oneAtATime{held: map[string]string{m.runners[0].Name: "other"}}
	m.opts.Slots = slots
	installs := 0
	m.opts.Setups.Install = func(context.Context, install.Request) ([]protocol.ToolResult, error) {
		installs++
		return []protocol.ToolResult{{Name: "go", Result: protocol.ToolInstalled}}, nil
	}
	o := m.build()
	if err := m.db.Create(t.Context(), store.Run{ID: "s1", Job: store.SetupJob, State: protocol.StateQueued, OriginKind: "manual",
		Runner: m.runners[0].Name, Setup: &store.SetupRun{Tools: []string{"go"}}}); err != nil {
		t.Fatal(err)
	}
	if err := m.db.Enqueue(t.Context(), "s1", 0); err != nil {
		t.Fatal(err)
	}
	if res := m.again(o); !res.Requeued || installs != 0 {
		t.Fatalf("res = %+v, with %d installs", res, installs)
	}
	if got := o.Waiting(slots.full(), nil); len(got) != 1 {
		t.Errorf("waiting: %q", got)
	}
	// What makes a runner dark is nothing to an install.
	if got := o.Waiting(nil, []string{m.runners[0].Name}); len(got) != 0 {
		t.Errorf("%q waits for a dark runner", got)
	}
	slots.Free("other")
	succeeded(t, m.again(o))
}
