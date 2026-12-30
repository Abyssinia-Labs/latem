package run

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// wallClock is a clock that a test moves while a run goes on.
type wallClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *wallClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *wallClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// newListHarness is a machine on which production needs a release, on every
// ref, with a clock that a test may move.
func newListHarness(t *testing.T) (*releaseHarness, *wallClock) {
	t.Helper()
	h := newReleaseHarness(t, "docker")
	h.cfg.Repos["app"].ReleaseEnvironments = []string{"production"}
	clock := &wallClock{at: h.now}
	h.opts.Now = clock.now
	tick := clockTick
	clockTick = 5 * time.Millisecond
	t.Cleanup(func() { clockTick = tick })
	return h, clock
}

// onMain is the deploy from a branch that this machine trusts.
func (h *releaseHarness) onMain(id string) protocol.RunRequest {
	req := h.deploy(id)
	req.Ref, req.Event.Ref = "refs/heads/main", "refs/heads/main"
	return req
}

// released is the same with the owner's release, one of its own for each id.
func (h *releaseHarness) released(id, file string) protocol.RunRequest {
	req := h.onMain(id)
	req.Release = h.passkey.Release(h.intentFor(file).With("ref", "refs/heads/main").With("approvalId", "release-"+id).Text())
	return req
}

// withList is the config with another list, as a reload would bring it.
func (h *releaseHarness) withList(names ...string) *config.Config {
	next := *h.cfg
	app := *h.cfg.Repos["app"]
	app.ReleaseEnvironments = names
	next.Repos = map[string]*config.Repo{"app": &app}
	return &next
}

func (h *releaseHarness) began(id string) bool {
	h.t.Helper()
	f, err := h.db.Facts(h.t.Context(), id)
	if err != nil || f.Began == nil {
		h.t.Fatalf("the facts of %s: %+v, %v", id, f, err)
	}
	return *f.Began
}

// brokenWrite makes one of the database's writes fail.
func (h *releaseHarness) brokenWrite(trigger string) (mend func()) {
	h.t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(h.dir, "state.db"))
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.ExecContext(h.t.Context(), "CREATE TRIGGER broken BEFORE "+trigger+" BEGIN SELECT RAISE(ABORT, 'the disk is full'); END"); err != nil {
		h.t.Fatal(err)
	}
	return func() {
		if _, err := raw.ExecContext(h.t.Context(), "DROP TRIGGER broken"); err != nil {
			h.t.Fatal(err)
		}
	}
}

func TestReleaseEnvironments_NoJobDeploysToOneWithoutARelease(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		change     func(h *releaseHarness, req *protocol.RunRequest)
	}{
		{"on main", shipWorkflow, func(*releaseHarness, *protocol.RunRequest) {}},
		{"on a ref in release_refs", shipWorkflow, func(_ *releaseHarness, req *protocol.RunRequest) {
			req.Ref, req.Event.Ref = fixRef, fixRef
		}},
		{"of a pull request", shipWorkflow, func(h *releaseHarness, req *protocol.RunRequest) {
			h.source.refs["refs/pull/7/head"] = true
			h.cfg.Repos["app"].AllowedRefs = []string{"main", "refs/pull/*/head"}
			req.Ref, req.Event.Ref, req.Event.Name = "refs/pull/7/head", "refs/pull/7/head", "pull_request"
		}},
		{"from this machine's terminal", shipWorkflow, func(_ *releaseHarness, req *protocol.RunRequest) { req.Origin.Kind = "cli" }},
		{"in another spelling", strings.Replace(shipWorkflow, "environment: production", "environment: PRODUCTION", 1),
			func(*releaseHarness, *protocol.RunRequest) {}},
		{"that asks for no secret", jobWith("environment: production"), func(*releaseHarness, *protocol.RunRequest) {}},
		{"on a native runner", shipWorkflow, func(h *releaseHarness, _ *protocol.RunRequest) { h.exec.name = "native" }},
		{"by another key of the same repository", shipWorkflow, func(h *releaseHarness, req *protocol.RunRequest) {
			second := *h.cfg.Repos["app"]
			second.GitHub, second.ReleaseEnvironments = "ACME/App", nil
			h.cfg.Repos["app-again"] = &second
			req.Repo = "app-again"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newListHarness(t)
			req := h.onMain("run1")
			tc.change(h, &req)
			refused(t, h, h.start(h.build(), req, tc.file), "deploys to")
			if h.began("run1") {
				t.Error("its row says that it began")
			}
		})
	}
}

func TestReleaseEnvironments_TheRefusalNamesTheWayOut(t *testing.T) {
	h, _ := newListHarness(t)
	h.cfg.Repos["app"].ReleaseEnvironments = []string{"Prod EU"}
	h.cfg.ReleaseKey = config.ReleaseKey{}
	res := h.start(h.build(), h.onMain("run1"), jobWith("environment: prod eu"))
	refused(t, h, res, "latem repo release-environments acme/app --off 'prod eu'")
	if !strings.Contains(res.ErrorMsg, "latem release-key set") {
		t.Errorf("it does not say that no passkey is pinned: %s", res.ErrorMsg)
	}
}

func TestReleaseEnvironments_LeaveOtherJobsAlone(t *testing.T) {
	h, _ := newListHarness(t)
	o := h.build()
	succeeded(t, h.start(o, h.onMain("run1"), strings.Replace(shipWorkflow, "environment: production", "environment: staging", 1)))
	succeeded(t, h.start(o, h.onMain("run2"), jobWith()))
	if !h.began("run1") || !h.began("run2") {
		t.Error("a job that ran has no word of it on disk")
	}
}

// `latem approve` is no way past the list.
func TestReleaseEnvironments_AnApprovedJobIsRefusedToo(t *testing.T) {
	h, _ := newListHarness(t)
	h.cfg.Repos["app"].ReleaseRefs = nil
	o := h.build()
	held(t, h.harness, h.start(o, h.deploy("run1"), shipWorkflow), "is outside allowed_refs")
	if _, err := o.Approve(t.Context(), "run1"); err != nil {
		t.Fatal(err)
	}
	h.writeWorkspaceFile("run1", deployPath, shipWorkflow)
	refused(t, h, h.rerun(o, "run1"), "deploys to")
}

func TestReleaseEnvironments_AReleasedJobRuns(t *testing.T) {
	h, _ := newListHarness(t)
	h.env.exec = func(context.Context, executor.Step, io.Writer, io.Writer) (int, error) {
		if !h.began("run1") {
			t.Error("the first step started before it was on disk that the run begins")
		}
		return 0, nil
	}
	succeeded(t, h.start(h.build(), h.released("run1", shipWorkflow), shipWorkflow))
	if f, err := h.db.Facts(t.Context(), "run1"); err != nil || !*f.ReleaseUsed || !*f.Began {
		t.Errorf("its facts are %+v, %v", f, err)
	}
}

// Each change comes while the job's environment is made, after its secrets
// were read, and the job's first step is not started.
func TestReleaseEnvironments_TheLastLookIsRightBeforeTheFirstStep(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		released   bool
		change     func(h *releaseHarness, o *Orchestrator, clock *wallClock)
	}{
		{"the environment went on the list", "deploys to", false, func(h *releaseHarness, o *Orchestrator, _ *wallClock) {
			o.SetConfig(h.withList("production"))
		}},
		{"the repository was given a name with a list", "deploys to", false, func(h *releaseHarness, o *Orchestrator, _ *wallClock) {
			next := h.withList("production")
			next.Repos["app"].GitHub = "acme/renamed"
			o.SetConfig(next)
		}},
		{"another passkey was pinned", "not signed by the passkey pinned", true, func(h *releaseHarness, o *Orchestrator, _ *wallClock) {
			next := h.withList("production")
			next.ReleaseKey.PublicKey = releasetest.New(t).PublicKey()
			o.SetConfig(next)
		}},
		{"its repository was given another name", "it was signed for repository", true, func(h *releaseHarness, o *Orchestrator, _ *wallClock) {
			next := h.withList("production")
			next.Repos["app"].GitHub = "acme/renamed"
			o.SetConfig(next)
		}},
		{"the last minute of its hour began", "nothing begins in its last minute", true, func(_ *releaseHarness, _ *Orchestrator, clock *wallClock) {
			clock.pass(59 * time.Minute)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, clock := newListHarness(t)
			h.cfg = h.withList()
			o := h.build()
			h.exec.onPrepare = func(context.Context) { tc.change(h, o, clock) }
			req := h.onMain("run1")
			if tc.released {
				req = h.released("run1", shipWorkflow)
			}
			res := h.start(o, req, shipWorkflow)
			if res.State != protocol.StateFailed || res.ErrorCode != protocol.ErrRelease || !strings.Contains(res.ErrorMsg, tc.want) {
				t.Errorf("%s/%s (%s), want failed with E_RELEASE and %q", res.State, res.ErrorCode, res.ErrorMsg, tc.want)
			}
			if len(h.env.executed()) != 0 || h.began("run1") {
				t.Errorf("it ran %d steps, and its row says began: %v", len(h.env.executed()), h.began("run1"))
			}
			if f, err := h.db.Facts(t.Context(), "run1"); err != nil || *f.ReleaseUsed != tc.released {
				t.Errorf("its release is used: %v, %v", *f.ReleaseUsed, err)
			}
		})
	}
}

// Every kind of step is behind the same look.
func TestReleaseEnvironments_ACheckoutStepIsBehindTheLastLookToo(t *testing.T) {
	file := strings.Replace(jobWith("environment: production"), "[{run: ./deploy.sh}]", "[{uses: actions/checkout@v4}, {run: ./deploy.sh}]", 1)
	h, _ := newListHarness(t)
	h.cfg = h.withList()
	o := h.build()
	h.exec.onPrepare = func(context.Context) { o.SetConfig(h.withList("production")) }
	res := h.start(o, h.onMain("run1"), file)
	if res.ErrorCode != protocol.ErrRelease || len(h.env.executed()) != 0 {
		t.Errorf("%s/%s (%s), with %d steps", res.State, res.ErrorCode, res.ErrorMsg, len(h.env.executed()))
	}
}

// continue-on-error and if: always() are a job's own words, and it has none
// to say here.
func TestReleaseEnvironments_ARefusedFirstStepIsNotForgiven(t *testing.T) {
	file := strings.Replace(jobWith("environment: production"), "[{run: ./deploy.sh}]",
		"[{run: ./deploy.sh, continue-on-error: true}, {run: ./after.sh, if: always()}]", 1)
	h, _ := newListHarness(t)
	h.cfg = h.withList()
	o := h.build()
	h.exec.onPrepare = func(context.Context) { o.SetConfig(h.withList("production")) }
	res := h.start(o, h.onMain("run1"), file)
	if res.ErrorCode != protocol.ErrRelease || len(h.env.executed()) != 0 {
		t.Errorf("%s/%s (%s), with %d steps", res.State, res.ErrorCode, res.ErrorMsg, len(h.env.executed()))
	}
}

func TestBegin_NoStepRunsWhenItCannotBeWrittenDown(t *testing.T) {
	h, _ := newListHarness(t)
	h.brokenWrite("UPDATE OF began ON runs WHEN NEW.began = 1")
	res := h.start(h.build(), h.onMain("run1"), jobWith())
	if res.State != protocol.StateFailed || res.ErrorCode != protocol.ErrExecutor || len(h.env.executed()) != 0 {
		t.Errorf("%s/%s (%s), with %d steps", res.State, res.ErrorCode, res.ErrorMsg, len(h.env.executed()))
	}
}

// The hour is over while an image loads: the run ends by itself.
func TestRelease_EndsByItselfWithItsHour(t *testing.T) {
	h, clock := newListHarness(t)
	h.exec.onPrepare = func(ctx context.Context) {
		clock.pass(time.Hour)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Error("the job went on past its release's hour")
		}
	}
	h.exec.prepareErr = context.DeadlineExceeded
	res := h.start(h.build(), h.released("run1", shipWorkflow), shipWorkflow)
	if res.ErrorCode != protocol.ErrRelease || !strings.Contains(res.ErrorMsg, "no step of the job had begun") ||
		!strings.Contains(res.ErrorMsg, "this job's release is used") || h.began("run1") {
		t.Errorf("%s/%s (%s)", res.State, res.ErrorCode, res.ErrorMsg)
	}
}

// Once it has begun it has its own time, which goes by the wall clock: a
// machine that slept doesn't give it more.
func TestRelease_AfterItsFirstStepTheJobHasItsOwnTime(t *testing.T) {
	h, clock := newListHarness(t)
	file := jobWith("environment: production", "timeout-minutes: 120")
	h.env.exec = func(ctx context.Context, _ executor.Step, _, _ io.Writer) (int, error) {
		clock.pass(90 * time.Minute)
		select {
		case <-ctx.Done():
			t.Error("it was ended with its release's hour")
		case <-time.After(100 * time.Millisecond):
		}
		clock.pass(time.Hour)
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(5 * time.Second):
			t.Error("it went on past its own two hours")
		}
		return 0, nil
	}
	res := h.start(h.build(), h.released("run1", file), file)
	if res.State != protocol.StateTimedOut || res.ErrorCode != protocol.ErrTimeout {
		t.Errorf("%s/%s (%s), want timed_out", res.State, res.ErrorCode, res.ErrorMsg)
	}
}

// The config may give its key to another repository while it goes on.
func TestBegin_KeepsTheRepositoryTheRunWasStartedFor(t *testing.T) {
	h, _ := newListHarness(t)
	want := strings.ToLower(gitHubName(h.cfg, "app"))
	h.env.exec = func(context.Context, executor.Step, io.Writer, io.Writer) (int, error) {
		if got := mustGet(t, h.db, "run1"); want == "" || got.GitHub != want || got.Began == nil || !*got.Began {
			t.Errorf("as its first step runs: %q, began %v; want %q", got.GitHub, got.Began, want)
		}
		return 0, nil
	}
	succeeded(t, h.start(h.build(), h.released("run1", shipWorkflow), shipWorkflow))
}

func TestEndLateReleases_EndsWhatWaitsWithOne(t *testing.T) {
	h, clock := newListHarness(t)
	o := h.build()
	waiting := []protocol.RunRequest{h.released("run1", shipWorkflow), h.onMain("run2")}
	for i := range store.DefaultListLimit { // however many a list of runs has before it
		waiting = append(waiting, h.onMain(fmt.Sprintf("until%d", i)))
	}
	for _, req := range waiting {
		if _, err := o.Admit(t.Context(), req, 0); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id string) protocol.RunState { return mustGet(t, h.db, id).State }
	clock.pass(time.Hour - time.Second)
	if err := o.EndLateReleases(t.Context()); err != nil || state("run1") != protocol.StateQueued {
		t.Fatalf("within its hour: %s, %v", state("run1"), err)
	}
	clock.pass(time.Second)
	if err := o.EndLateReleases(t.Context()); err != nil {
		t.Fatal(err)
	}
	r := mustGet(t, h.db, "run1")
	if r.State != protocol.StateRejected || r.ErrorCode != protocol.ErrRelease || h.began("run1") {
		t.Errorf("%s/%s (%s)", r.State, r.ErrorCode, r.ErrorMsg)
	}
	if got := state("run2"); got != protocol.StateQueued {
		t.Errorf("a run without a release is %s", got)
	}
	waitFor(t, "the report", func() bool { s := h.broker.states("run1"); return len(s) > 0 && s[len(s)-1] == protocol.StateRejected })
}

// What a config says of the list is on disk before a run goes by it, and a
// config that couldn't be written down is not applied.
func TestApply_KeepsTheConfigThatWasNotWrittenDown(t *testing.T) {
	h, _ := newListHarness(t)
	h.cfg = h.withList()
	o := h.build()
	full := errors.New("the disk is full")
	if err := o.Apply(h.withList("production"), func() error { return full }); !errors.Is(err, full) {
		t.Errorf("Apply: %v", err)
	}
	succeeded(t, h.start(o, h.onMain("run1"), shipWorkflow))
}

func openCleanups(t *testing.T, h *releaseHarness) []store.OpenCleanup {
	t.Helper()
	open, err := h.db.OpenCleanups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return open
}

func TestRun_RecordsWhatItMayHaveLeftRunning(t *testing.T) {
	stuck := func(h *releaseHarness) {
		h.opts.CancelGrace = 10 * time.Millisecond
		block := make(chan struct{})
		h.t.Cleanup(func() { close(block) })
		h.env.exec = func(context.Context, executor.Step, io.Writer, io.Writer) (int, error) { <-block; return 0, nil }
	}
	for _, tc := range []struct {
		name, want string
		set        func(h *releaseHarness)
	}{
		{"a step that doesn't stop", `step "step 1" did not stop`, stuck},
		{"an environment that can't be cleared", "the daemon is gone", func(h *releaseHarness) { h.env.closeErr = errors.New("the daemon is gone") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newListHarness(t)
			tc.set(h)
			file := strings.Replace(jobWith(), "{run: ./deploy.sh}", "{run: ./deploy.sh, timeout-minutes: 0.001}", 1)
			res := h.start(h.build(), h.onMain("run1"), file)
			open := openCleanups(t, h)
			if len(open) != 1 || open[0].RunID != "run1" || open[0].GitHub != "acme/app" || open[0].Runner != "docker-1" || !strings.Contains(open[0].What, tc.want) {
				t.Errorf("after %s/%s, open: %+v", res.State, res.ErrorCode, open)
			}
			if !mustGet(t, h.db, "run1").State.IsTerminal() {
				t.Error("the run is not over")
			}
		})
	}
}

// Were it over, nothing would look for what it left.
func TestRun_IsNotOverBeforeWhatItLeftIsOnDisk(t *testing.T) {
	h, _ := newListHarness(t)
	h.env.closeErr = errors.New("the daemon is gone")
	h.brokenWrite("INSERT ON open_cleanups")
	res := h.start(h.build(), h.onMain("run1"), jobWith())
	if got := mustGet(t, h.db, "run1").State; got != protocol.StateCollecting || res.State != got {
		t.Errorf("the run is %s, and said %s", got, res.State)
	}
}
