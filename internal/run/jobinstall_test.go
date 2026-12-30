package run

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

const goWorkflowPath = ".github/workflows/go.yml"

// needsGo is a job that a machine without Go fails at its first step.
const needsGo = `
on: [push, pull_request, pull_request_target, workflow_dispatch]
jobs:
  build:
    runs-on: [linux]
    steps:
      - run: echo "built with $(go version)"; go build ./...
`

// installMachine is a Mac with a native runner whose installer is a fake one:
// it keeps install's contract, one install at a time, and puts a program into
// the folder that stands in for Homebrew's.
type installMachine struct {
	*harness
	brew string
	tc   system.Toolchains

	lock sync.Mutex // the machine's install lock

	mu      sync.Mutex
	asked   []install.Request
	started []string
	probes  int
	off     bool
	// limit refuses what starts, fail makes an install fail with its words,
	// and yours leaves a part for a person.
	limit error
	fail  map[string]string
	yours map[string]string
	busy  bool
	// during runs in the middle of an install.
	during func(ctx context.Context, tool string)
	now    time.Time
}

func newInstallMachine(t *testing.T) *installMachine {
	t.Helper()
	h, brew := aMac(t)
	m := &installMachine{harness: h, brew: brew, fail: map[string]string{}, yours: map[string]string{},
		tc: system.Toolchains{Host: system.Host{OS: "macOS", Arch: "arm64"}, LineTools: true, Tools: map[string]bool{"brew": true}}}
	h.source.refs = map[string]bool{"refs/heads/main": true, "refs/heads/feature": true, "refs/tags/v1": true,
		"refs/pull/7/merge": true, "refs/pull/7/head": true}
	h.cfg.Repos["app"].AllowedRefs = []string{"main", "refs/tags/v*", "refs/pull/*/merge"}
	h.nativeRunner(t, brew)
	h.runners[0].MinFreeGB = 40
	h.opts.Toolchains = func() *system.Toolchains { m.mu.Lock(); defer m.mu.Unlock(); tc := m.tc; return &tc }
	h.opts.Now = func() time.Time {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.now.IsZero() {
			return time.Now()
		}
		return m.now
	}
	h.opts.Setups = &SetupRuns{
		Install: m.install,
		Slot:    func(context.Context, string, string) error { return nil },
		Allowed: func(context.Context) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.off {
				return errors.New("off")
			}
			return nil
		},
		Start: func(_ context.Context, _, tool string) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.limit == nil {
				m.started = append(m.started, tool)
			}
			return m.limit
		},
		Probe: func(context.Context) system.Toolchains { m.mu.Lock(); defer m.mu.Unlock(); m.probes++; return m.tc },
		Done:  func() {},
	}
	return m
}

func (m *installMachine) install(ctx context.Context, r install.Request) ([]protocol.ToolResult, error) {
	m.mu.Lock()
	m.asked = append(m.asked, r)
	m.mu.Unlock()
	var stop error
	one := func(name string) install.Outcome {
		o := install.Outcome{ToolResult: protocol.ToolResult{Name: name, Result: protocol.ToolNotTried}}
		if stop == nil {
			stop = r.Allowed(ctx)
		}
		if stop != nil {
			o.Why = stop.Error()
			return o
		}
		if m.busy {
			o.Busy, o.Why = true, "another install on this machine has not finished in 30 minutes"
			return o
		}
		if !m.lock.TryLock() {
			r.Note("waiting for another install on this machine to finish")
			m.lock.Lock()
		}
		if err := r.Held(ctx, name); errors.Is(err, install.ErrHere) {
			o.Result, o.Version = protocol.ToolPresent, "1.27.5"
			return o
		} else if err != nil {
			o.Why = err.Error()
			return o
		}
		if stop = r.Start(ctx, name); stop != nil {
			o.Why = stop.Error()
			return o
		}
		r.Note("$ brew install %s", name)
		_, _ = fmt.Fprintf(r.Out, "==> Pouring %s\n", name)
		if m.during != nil {
			m.during(ctx, name)
		}
		if ctx.Err() != nil {
			o.Result, o.Why = protocol.ToolFailed, "it was stopped"
			return o
		}
		if why := m.fail[name]; why != "" {
			o.Result, o.Why = protocol.ToolFailed, why
			return o
		}
		if todo := m.yours[name]; todo != "" {
			o.Result, o.Todo = protocol.ToolYours, []string{todo}
			return o
		}
		o.Result, o.Version = protocol.ToolInstalled, "1.27.5"
		c, _ := tools.Parse(name)
		dir := m.brew
		if c.Version != "" {
			dir = filepath.Join(m.cfg.Paths.Tools, name, "bin")
			o.Version = c.Version
		}
		if c.Tool.Command != "" { // a JDK is a folder, which its test makes
			fakeProgram(m.t, dir, c.Tool.Command, o.Version)
		}
		return o
	}
	var out []protocol.ToolResult
	for _, name := range r.Tools {
		r.Begins(name)
		o := one(name)
		r.Ended(o)
		m.lock.TryLock() // whoever had it, it is free now
		m.lock.Unlock()
		out = append(out, o.ToolResult)
	}
	return out, stop
}

func (m *installMachine) installs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.started)
}

func (m *installMachine) requests() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.asked)
}

// push is the job's request for a push to main, as a control plane sends it.
func (m *installMachine) push(id string) protocol.RunRequest {
	req := workflowRequest(m.harness, "build")
	req.ID, req.Workflow, req.Needs = id, goWorkflowPath, nil
	return req
}

// at is push for another ref and event.
func (m *installMachine) at(id, ref, event string) protocol.RunRequest {
	req := m.push(id)
	req.Ref, req.Event.Ref, req.Event.Name = ref, ref, event
	return req
}

func (m *installMachine) execute(o *Orchestrator, req protocol.RunRequest, body string, files map[string]string) Result {
	m.t.Helper()
	r := m.admitAndClaim(o, req)
	m.write(req.ID, body, files)
	res, err := o.Execute(m.t.Context(), r)
	if err != nil {
		m.t.Fatalf("Execute: %v", err)
	}
	return res
}

func (m *installMachine) write(id, body string, files map[string]string) {
	m.t.Helper()
	m.source.mu.Lock()
	m.source.rootFiles = files
	m.source.mu.Unlock()
	m.writeWorkspaceFile(id, goWorkflowPath, body)
	for name, data := range files {
		m.writeWorkspaceFile(id, name, data)
	}
}

func (m *installMachine) is(res Result, want protocol.RunState) {
	m.t.Helper()
	if res.State != want {
		m.t.Fatalf("%s/%s (%s), want %s\n%s", res.State, res.ErrorCode, res.ErrorMsg, want, m.logContents(res.RunID))
	}
}

// told is what the control plane was told of a finished run's installs.
func (m *installMachine) told(id string) []protocol.JobInstall {
	m.t.Helper()
	return terminalUpdate(m.t, m.harness, id).Installs
}

// toldOne is told for the one tool there is, without its times.
func (m *installMachine) toldOne(id string) protocol.JobInstall {
	m.t.Helper()
	got := m.told(id)
	if len(got) != 1 {
		m.t.Fatalf("told %+v, want one tool\n%s", got, m.logContents(id))
	}
	got[0].StartedAt, got[0].FinishedAt = nil, nil
	return got[0]
}

func (m *installMachine) nothingInstalled(id string) {
	m.t.Helper()
	if m.requests() > 0 || len(m.installs()) > 0 {
		m.t.Errorf("the installer was asked %d time(s) and started %q\n%s", m.requests(), m.installs(), m.logContents(id))
	}
}

// Done when: a push to a repository that needs Go builds on a Mac without Go
// that allows installs, the install is a step of its own, and a second job
// that needs Go does not install it again.
func TestJobInstall_APushGetsWhatItNeeds(t *testing.T) {
	m := newInstallMachine(t)
	o := m.build()
	res := m.execute(o, m.push("run1"), needsGo, nil)
	m.is(res, protocol.StateSucceeded)
	log := m.logContents("run1")
	holds(t, log, "this job needs Go, and this machine has none", "install 1/1: Go\n", "$ brew install go", "==> Pouring go",
		"install 1/1: Go finished in ", "built with 1.27.5")
	if a, b := strings.Index(log, "install 1/1: Go"), strings.Index(log, "step 1/1"); a < 0 || b < a {
		t.Errorf("the install is not before the first step:\n%s", log)
	}
	if got := m.installs(); !slices.Equal(got, []string{"go"}) {
		t.Errorf("started %q", got)
	}
	got := m.told("run1")
	if len(got) != 1 || got[0].StartedAt == nil || got[0].FinishedAt == nil || got[0].FinishedAt.Before(*got[0].StartedAt) {
		t.Fatalf("told %+v", got)
	}
	want := protocol.JobInstall{Name: "go", Result: protocol.ToolInstalled, Version: "1.27.5"}
	if got := m.toldOne("run1"); got != want {
		t.Errorf("told %+v, want %+v", got, want)
	}
	waitFor(t, "the running report to say it too", func() bool {
		return slices.ContainsFunc(m.broker.updates(), func(u reported) bool {
			return u.runID == "run1" && u.update.State == protocol.StateRunning && len(u.update.Installs) == 1
		})
	})
	if r := m.asked[0]; r.LockWait != 30*time.Minute {
		t.Errorf("asked with %+v", r)
	}

	m.is(m.execute(o, m.push("run2"), needsGo, nil), protocol.StateSucceeded)
	if len(m.installs()) != 1 || m.requests() != 1 || len(m.told("run2")) != 0 {
		t.Errorf("the second job installed it again: %q, told %+v", m.installs(), m.told("run2"))
	}
	// A tag in allowed_refs is as good as a branch.
	other := newInstallMachine(t)
	other.is(other.execute(other.build(), other.at("tag", "refs/tags/v1", "push"), needsGo, nil), protocol.StateSucceeded)
	if len(other.installs()) != 1 {
		t.Errorf("a tag's job started %q", other.installs())
	}
}

// The same commit as a pull request installs nothing, whatever the event is
// called, whatever allowed_refs lets in, and after `latem approve` too.
func TestJobInstall_NeverForAPullRequest(t *testing.T) {
	for _, ref := range []string{"refs/pull/7/merge", "refs/pull/7/head"} {
		for _, event := range []string{"push", "pull_request", "workflow_dispatch"} {
			for _, allowed := range []string{"refs/pull/*/merge", "refs/pull/**"} {
				t.Run(ref+" "+event+" "+allowed, func(t *testing.T) {
					m := newInstallMachine(t)
					m.cfg.Repos["app"].AllowedRefs = []string{"main", allowed}
					o := m.build()
					// Held first: nothing is looked at, and nothing installed.
					res := m.execute(o, m.at("run1", ref, event), needsGo, nil)
					m.is(res, protocol.StateAwaitingApproval)
					m.nothingInstalled("run1")
					if _, err := o.Approve(t.Context(), "run1"); err != nil {
						t.Fatal(err)
					}
					m.write("run1", needsGo, nil)
					res = m.rerun(o, "run1")
					m.nothingInstalled("run1")
					// It ran as it did before there was an install, and says
					// why there is no Go.
					m.is(res, protocol.StateFailed)
					for _, w := range []string{"this machine has no Go", "nothing is ever installed for one", "latem setup apply go"} {
						if !strings.Contains(res.ErrorMsg, w) {
							t.Errorf("the error lacks %q: %s", w, res.ErrorMsg)
						}
					}
					want := protocol.JobInstall{Name: "go", Result: protocol.ToolNotTried, Reason: protocol.InstallPullRequest}
					if got := m.toldOne("run1"); got != want {
						t.Errorf("told %+v, want %+v", got, want)
					}
				})
			}
		}
	}
}

// An event for a pull request that builds the base branch, as
// pull_request_target does, installs nothing either.
func TestJobInstall_NeverForAPullRequestsEvent(t *testing.T) {
	for _, event := range []string{"pull_request_target", "pull_request_review", "pull_request"} {
		m := newInstallMachine(t)
		m.execute(m.build(), m.at("run1", "refs/heads/main", event), needsGo, nil)
		m.nothingInstalled("run1")
		if got := m.toldOne("run1"); got.Reason != protocol.InstallPullRequest {
			t.Errorf("%s: told %+v", event, got)
		}
	}
}

// A pull request's commit that the control plane calls refs/heads/main is
// refused before anything is looked at or installed.
func TestJobInstall_APullRequestsCommitSentAsMain(t *testing.T) {
	const theirs = "7777777777777777777777777777777777777777"
	m := newInstallMachine(t)
	m.source.commits = map[string]bool{theirs: false} // in the mirror, on no branch
	req := m.push("run1")
	req.SHA, req.Event.SHA = theirs, theirs
	res := m.execute(m.build(), req, needsGo, nil)
	m.is(res, protocol.StateRejected)
	if res.ErrorCode != protocol.ErrInvalidRef {
		t.Errorf("code %s", res.ErrorCode)
	}
	m.nothingInstalled("run1")
	if m.probes > 0 {
		t.Errorf("the machine was probed %d time(s)", m.probes)
	}
}

// A branch that allowed_refs does not name builds once it is approved, and has
// nothing installed for it.
func TestJobInstall_ABranchOutsideAllowedRefs(t *testing.T) {
	m := newInstallMachine(t)
	o := m.build()
	m.is(m.execute(o, m.at("run1", "refs/heads/feature", "push"), needsGo, nil), protocol.StateAwaitingApproval)
	if _, err := o.Approve(t.Context(), "run1"); err != nil {
		t.Fatal(err)
	}
	m.write("run1", needsGo, nil)
	m.is(m.rerun(o, "run1"), protocol.StateFailed)
	m.nothingInstalled("run1")
	if got := m.toldOne("run1"); got.Reason != protocol.InstallRef {
		t.Errorf("told %+v", got)
	}
}

func TestJobInstall_NeverForWhatNobodyPushed(t *testing.T) {
	t.Run("latem try", func(t *testing.T) {
		m := newInstallMachine(t)
		m.source.commits = map[string]bool{localSHA: false}
		m.cfg.Repos["app"].AllowedRefs = []string{"refs/heads/**"}
		o := m.build()
		req := localRequest(m.harness, "build")
		req.Workflow, req.Needs = goWorkflowPath, nil
		r := m.queueLocal(req, localSHA)
		m.write(req.ID, needsGo, nil)
		if _, err := o.Execute(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		m.nothingInstalled(req.ID)
		if got := m.toldOne(req.ID); got.Reason != protocol.InstallLocal {
			t.Errorf("told %+v", got)
		}
	})
	t.Run("a changes run", func(t *testing.T) {
		m := newInstallMachine(t)
		m.source.commits = map[string]bool{changesSHA: false}
		m.source.registry = "version: 1\njobs:\n  test:\n    runs_on: [linux]\n    steps:\n      - name: build\n        run: xcodegen --version\n"
		o := m.build()
		r := m.queueChanges("test", changesSHA, m.source.sha, changesSHA)
		if _, err := o.Execute(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		m.nothingInstalled(r.ID)
		if got := m.toldOne(r.ID); got.Name != "xcodegen" || got.Reason != protocol.InstallLocal {
			t.Errorf("told %+v", got)
		}
	})
}

// image is a docker runner that could be asked what a step finds, and says
// nothing is there.
type image struct{ *fakeExecutor }

func (image) AskTools(_ context.Context, _ bool, q []executor.ToolQuery) []executor.ToolAnswer {
	return make([]executor.ToolAnswer, len(q))
}

// A docker job's tools are its image's: nothing is read, said or installed.
func TestJobInstall_NeverForADockerJob(t *testing.T) {
	m := newInstallMachine(t)
	m.exec.name = "docker"
	m.runners = []Runner{{Name: "box", Labels: []string{"linux"}, Executor: image{m.exec}}}
	body := strings.Replace(needsGo, "go build ./...", "xcodegen", 1)
	m.is(m.execute(m.build(), m.push("run1"), body, nil), protocol.StateSucceeded)
	m.nothingInstalled("run1")
	if got := m.told("run1"); len(got) != 0 {
		t.Errorf("told %+v", got)
	}
}

// What the job may not need, or does not say itself, is not installed.
func TestJobInstall_OnlyWhatIsSure(t *testing.T) {
	job := func(steps string) string {
		return "on:\n  workflow_dispatch:\n    inputs: {go: {default: '1.26.1'}}\njobs:\n  build:\n    runs-on: [linux]\n    steps:\n" + steps
	}
	for name, body := range map[string]string{
		"a step that may not run":    job("      - if: github.actor == 'nobody'\n        run: go build ./...\n"),
		"a step that may fail":       job("      - run: go version || true\n"),
		"asked first":                job("      - run: if command -v go; then go version; fi\n"),
		"what a script may do":       job("      - run: ./build.sh || true\n"),
		"an action brings it":        job("      - if: false\n        uses: actions/setup-go@v5\n      - run: go version || true\n"),
		"a toolchain from an input":  job("      - run: go version || true\n        env: {GOTOOLCHAIN: 'go${{ inputs.go }}'}\n"),
		"a toolchain from the event": job("      - run: go version || true\n        env: {GOTOOLCHAIN: '${{ github.event.inputs.go }}'}\n"),
		"another job's output":       job("      - run: go version || true\n        env: {GOTOOLCHAIN: '${{ needs.pick.outputs.go }}'}\n"),
	} {
		t.Run(name, func(t *testing.T) {
			m := newInstallMachine(t)
			m.execute(m.build(), m.push("run1"), body, map[string]string{"go.mod": "module x\n\ngo 1.26\n", "build.sh": "go build\n"})
			m.nothingInstalled("run1")
			if got := m.told("run1"); len(got) != 0 {
				t.Errorf("told %+v", got)
			}
		})
	}
}

// Two jobs that need one tool at the same moment share one install, and the
// second says that it found it there.
func TestJobInstall_TwoJobsShareOneInstall(t *testing.T) {
	m := newInstallMachine(t)
	m.source.files = fstest.MapFS{goWorkflowPath: {Data: []byte(needsGo)}}
	begun, both := make(chan struct{}), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(both) })
	t.Cleanup(goOn)
	m.during = func(context.Context, string) { close(begun); <-both }
	o := m.build()
	results := make(chan Result, 2)
	start := func(id string) {
		r := m.admitAndClaim(o, m.push(id))
		m.write(id, needsGo, nil)
		go func() {
			res, err := o.Execute(context.WithoutCancel(t.Context()), r)
			if err != nil {
				t.Error(err)
			}
			results <- res
		}()
	}
	start("run1")
	select {
	case <-begun:
	case res := <-results:
		t.Fatalf("the first job ended without an install: %s/%s (%s)\n%s", res.State, res.ErrorCode, res.ErrorMsg, m.logContents("run1"))
	case <-time.After(time.Minute):
		t.Fatal("the first job started no install")
	}
	start("run2")
	waitFor(t, "the second job to want it too", func() bool { return m.requests() == 2 })
	goOn()
	for range 2 {
		m.is(<-results, protocol.StateSucceeded)
	}
	if got := m.installs(); !slices.Equal(got, []string{"go"}) {
		t.Errorf("started %q, want one install", got)
	}
	if got := m.toldOne("run2"); got.Result != protocol.ToolPresent {
		t.Errorf("told %+v", got)
	}
	holds(t, m.logContents("run2"), "waiting for another install", "built with 1.27.5")
}

// After a failure no job tries again for 24 hours, one that waited for the
// failed install included. The job runs, and its error names the tool, why,
// and the command.
func TestJobInstall_AFailureIsNotRepeated(t *testing.T) {
	m := newInstallMachine(t)
	m.now = time.Date(2027, 1, 2, 3, 4, 0, 0, time.UTC)
	m.fail["go"] = "brew install go: exit status 1"
	o := m.build()
	res := m.execute(o, m.push("run1"), needsGo, nil)
	m.is(res, protocol.StateFailed)
	if res.ErrorCode != protocol.ErrStep {
		t.Errorf("code %s: a step failed, and the install is why", res.ErrorCode)
	}
	for _, w := range []string{"this machine has no Go", "brew install go: exit status 1", "latem setup apply go"} {
		if !strings.Contains(res.ErrorMsg, w) {
			t.Errorf("the error lacks %q: %s", w, res.ErrorMsg)
		}
	}
	if got := m.toldOne("run1"); got.Result != protocol.ToolFailed || got.Reason != protocol.InstallFailed {
		t.Errorf("told %+v", got)
	}
	holds(t, m.logContents("run1"), "install 1/1: Go failed after")

	m.mu.Lock()
	m.now = m.now.Add(24*time.Hour - time.Minute)
	m.mu.Unlock()
	res = m.execute(o, m.push("run2"), needsGo, nil)
	if got := m.installs(); len(got) != 1 || m.requests() != 1 {
		t.Errorf("tried again: %q", got)
	}
	if !strings.Contains(res.ErrorMsg, "it failed at 2027-01-02 03:04 UTC, for run run1, and no job tries again before 2027-01-03 03:04 UTC") {
		t.Errorf("error: %s", res.ErrorMsg)
	}
	if got := m.toldOne("run2"); got.Result != protocol.ToolNotTried || got.Reason != protocol.InstallFailedBefore {
		t.Errorf("told %+v", got)
	}

	m.mu.Lock()
	m.now = m.now.Add(time.Minute)
	m.mu.Unlock()
	delete(m.fail, "go")
	m.is(m.execute(o, m.push("run3"), needsGo, nil), protocol.StateSucceeded)
	if _, failed, err := m.db.InstallFailed(t.Context(), "go"); failed || err != nil {
		t.Errorf("the failure is still remembered: %v %v", failed, err)
	}
}

// One that waited while the install failed does not start another.
func TestJobInstall_AFailureWhileWaiting(t *testing.T) {
	m := newInstallMachine(t)
	m.fail["go"] = "no network"
	o := m.build()
	r := m.admitAndClaim(o, m.push("run1"))
	m.write("run1", needsGo, nil)
	m.lock.Lock()
	done := make(chan Result, 1)
	go func() { res, _ := o.Execute(context.WithoutCancel(t.Context()), r); done <- res }()
	waitFor(t, "the job to ask", func() bool { return m.requests() == 1 })
	if err := m.db.RecordInstallFailure(t.Context(), "other", "go", time.Now()); err != nil {
		t.Fatal(err)
	}
	m.lock.Unlock()
	res := <-done
	if len(m.installs()) != 0 || !strings.Contains(res.ErrorMsg, "for run other") {
		t.Errorf("started %q: %s", m.installs(), res.ErrorMsg)
	}
}

// Every other way it is not installed: the job runs all the same, and is told
// which, with the command.
func TestJobInstall_WhyNot(t *testing.T) {
	for name, c := range map[string]struct {
		set    func(m *installMachine)
		result protocol.ToolOutcome
		reason protocol.InstallReason
		says   string
	}{
		"off":    {func(m *installMachine) { m.off = true }, protocol.ToolNotTried, protocol.InstallOff, "latem setup apply install-tools"},
		"no way": {func(m *installMachine) { m.opts.Setups = nil }, protocol.ToolNotTried, protocol.InstallOff, "latem setup apply go"},
		"limit":  {func(m *installMachine) { m.limit = errors.New("20 installs, the most") }, protocol.ToolNotTried, protocol.InstallLimit, "20 installs"},
		"disk": {func(m *installMachine) {
			// It fills up after gate 17 looked.
			m.opts.Setups.Allowed = func(context.Context) error { m.caches.free = 1; return nil }
		}, protocol.ToolNotTried, protocol.InstallDisk, "free"},
		"busy": {func(m *installMachine) { m.busy = true }, protocol.ToolNotTried, protocol.InstallBusy, "has not finished in 30 minutes"},
		"no room": {func(m *installMachine) {
			m.opts.Setups.Slot = func(context.Context, string, string) error { return errors.New("waited 10m for a slot") }
		}, protocol.ToolNotTried, protocol.InstallBusy, "waited 10m"},
		"a person": {func(m *installMachine) { m.yours["go"] = "sudo true" }, protocol.ToolYours, protocol.InstallPerson, "sudo true"},
		"on Linux it is a person's": {func(m *installMachine) { m.tc.Host = system.Host{OS: "Linux", Family: "debian", Arch: "amd64"} },
			protocol.ToolYours, protocol.InstallPerson, "sudo apt"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newInstallMachine(t)
			c.set(m)
			res := m.execute(m.build(), m.push("run1"), needsGo, nil)
			got := m.toldOne("run1")
			if got.Result != c.result || got.Reason != c.reason {
				t.Errorf("told %+v\n%s", got, m.logContents("run1"))
			}
			m.is(res, protocol.StateFailed)
			for _, w := range []string{"this machine has no Go", c.says, "latem setup apply go"} {
				if !strings.Contains(res.ErrorMsg, w) {
					t.Errorf("the error lacks %q: %s", w, res.ErrorMsg)
				}
			}
			if code := map[bool]protocol.ErrorCode{true: protocol.ErrDisk, false: protocol.ErrStep}[c.reason == protocol.InstallDisk]; res.ErrorCode != code {
				t.Errorf("code %s, want %s", res.ErrorCode, code)
			}
			if _, failed, _ := m.db.InstallFailed(t.Context(), "go"); failed {
				t.Error("it is remembered as a failed install")
			}
		})
	}
}

// Turned off while the job waited: it is read again before anything starts.
func TestJobInstall_TurnedOffMeanwhile(t *testing.T) {
	m := newInstallMachine(t)
	body := strings.Replace(needsGo, "go build ./...", "xcodegen --version", 1)
	m.during = func(context.Context, string) { m.mu.Lock(); m.off = true; m.mu.Unlock() }
	m.execute(m.build(), m.push("run1"), body, nil)
	if got := m.installs(); len(got) != 1 {
		t.Errorf("started %q after it was turned off", got)
	}
	got := m.told("run1")
	if len(got) != 2 || got[0].Result != protocol.ToolInstalled || got[1].Reason != protocol.InstallOff {
		t.Errorf("told %+v", got)
	}
}

// A job that runs today goes on running: one whose tool cannot be installed is
// not stopped, and it passes if it did not need it after all.
func TestJobInstall_StopsNoJob(t *testing.T) {
	m := newInstallMachine(t)
	m.off = true
	body := strings.Replace(needsGo, "go build ./...", "true", 1)
	res := m.execute(m.build(), m.push("run1"), body, nil)
	m.is(res, protocol.StateSucceeded)
	if res.ErrorMsg != "" {
		t.Errorf("a job that passed has an error: %s", res.ErrorMsg)
	}
}

// A job that lacks nothing asks for nothing.
func TestJobInstall_WhatIsHereIsLeftAlone(t *testing.T) {
	m := newInstallMachine(t)
	fakeProgram(t, m.brew, "go", "1.20.1")
	m.is(m.execute(m.build(), m.push("run1"), needsGo, nil), protocol.StateSucceeded)
	m.nothingInstalled("run1")
	if len(m.told("run1")) != 0 {
		t.Errorf("told %+v", m.told("run1"))
	}
}

// A version that the commit asks for is fetched beside the machine's own, and
// the job gets it (A127). When that fails the job runs with the one there is.
func TestJobInstall_AVersionTheCommitAsksFor(t *testing.T) {
	const usesBun = "on: [push]\njobs:\n  build:\n    runs-on: [linux]\n    steps:\n      - run: echo \"built with $(bun --version)\"\n"
	pin := map[string]string{".bun-version": "1.3.3\n"}
	m := newInstallMachine(t)
	fakeProgram(t, m.brew, "bun", "1.4.5")
	o := m.build()
	m.is(m.execute(o, m.push("run1"), usesBun, pin), protocol.StateSucceeded)
	holds(t, m.logContents("run1"), "this job needs Bun 1.3.3, which .bun-version asks for, and this machine has 1.4.5", "built with 1.3.3")
	if got, want := m.toldOne("run1"), (protocol.JobInstall{Name: "bun-1.3.3", Result: protocol.ToolInstalled, Version: "1.3.3", Other: true}); got != want {
		t.Errorf("told %+v, want %+v", got, want)
	}

	m = newInstallMachine(t)
	fakeProgram(t, m.brew, "bun", "1.4.5")
	m.fail["bun-1.3.3"] = "404"
	m.is(m.execute(m.build(), m.push("run1"), usesBun, pin), protocol.StateSucceeded)
	holds(t, m.logContents("run1"), "built with 1.4.5", "installing it failed: 404", "latem setup apply bun-1.3.3")
	if got := m.toldOne("run1"); !got.Other || got.Reason != protocol.InstallFailed {
		t.Errorf("told %+v", got)
	}
	// A failed step then has the step's own reason: the version did not stop it.
	fails := strings.Replace(usesBun, "echo", "false; exit 3 #", 1)
	res := m.execute(m.build(), m.push("run2"), fails, pin)
	if res.State != protocol.StateFailed || strings.Contains(res.ErrorMsg, "this machine has no") {
		t.Errorf("%s: %s", res.State, res.ErrorMsg)
	}
}

// Text in the repository never becomes a name.
func TestJobInstall_AVersionThatIsNoVersion(t *testing.T) {
	const usesBun = "on: [push]\njobs:\n  build:\n    runs-on: [linux]\n    steps:\n      - run: bun --version\n"
	for _, pin := range []string{"1.3.3; touch /tmp/owned", "../../etc", "$(id)", "latest", "1.3.3\n--force"} {
		m := newInstallMachine(t)
		fakeProgram(t, m.brew, "bun", "1.4.5")
		m.execute(m.build(), m.push("run1"), usesBun, map[string]string{".bun-version": pin})
		for _, r := range m.asked {
			if !slices.Equal(r.Tools, []string{"bun-1.3.3"}) {
				t.Errorf("%q asked for %q", pin, r.Tools)
			}
		}
	}
}

// The commit decides, and not what an earlier job left in the workspace.
func TestJobInstall_ReadsTheCommitNotTheWorkspace(t *testing.T) {
	m := newInstallMachine(t)
	m.source.files = fstest.MapFS{goWorkflowPath: {Data: []byte("on: [push]\njobs:\n  build:\n    runs-on: [linux]\n    steps:\n      - run: 'true'\n")}}
	m.execute(m.build(), m.push("run1"), needsGo, nil)
	m.nothingInstalled("run1")
}

// Cancelled during its install, a job is cancelled and nothing is remembered
// against the tool.
func TestJobInstall_Cancelled(t *testing.T) {
	m := newInstallMachine(t)
	o := m.build()
	m.during = func(ctx context.Context, _ string) {
		if err := o.Cancel(context.WithoutCancel(ctx), protocol.CancelRequest{ID: "run1", Actor: "phone", Reason: "no"}); err != nil {
			t.Error(err)
		}
		<-ctx.Done()
	}
	res := m.execute(o, m.push("run1"), needsGo, nil)
	m.is(res, protocol.StateCancelled)
	if strings.Contains(m.logContents("run1"), "step 1/1") {
		t.Error("a step ran after the cancel")
	}
	if _, failed, _ := m.db.InstallFailed(t.Context(), "go"); failed {
		t.Error("a cancelled install counts as a failed one")
	}
	if got := m.toldOne("run1"); got.Reason != protocol.InstallCancelled {
		t.Errorf("told %+v", got)
	}
}

// The time an install takes is not the job's own.
func TestJobInstall_IsNotOnTheJobsClock(t *testing.T) {
	m := newInstallMachine(t)
	m.now = time.Now()
	m.during = func(context.Context, string) {
		m.mu.Lock()
		m.now = m.now.Add(50 * time.Minute)
		m.mu.Unlock()
	}
	body := strings.Replace(needsGo, "runs-on: [linux]", "runs-on: [linux]\n    timeout-minutes: 5", 1)
	m.is(m.execute(m.build(), m.push("run1"), body, nil), protocol.StateSucceeded)
	if got := m.told("run1")[0]; got.FinishedAt.Sub(*got.StartedAt) != 50*time.Minute {
		t.Errorf("told %+v", got)
	}
}

// Homebrew's JDK is on nobody's PATH, so the job is given it once it is here,
// and the next job too.
func TestJobInstall_AJDKIsGivenToTheJob(t *testing.T) {
	const usesJava = "on: [push]\njobs:\n  build:\n    runs-on: [linux]\n    steps:\n      - run: echo \"home $JAVA_HOME\"; javac -version\n"
	m := newInstallMachine(t)
	home := filepath.Join(m.dir, "jdk")
	m.during = func(context.Context, string) {
		fakeProgram(t, filepath.Join(home, "bin"), "javac", "17.0.15")
		m.mu.Lock()
		m.tc.JDKs, m.tc.JDKHomes = []int{17}, []system.JDKInstall{{Major: 17, Home: home}}
		m.mu.Unlock()
	}
	o := m.build()
	for _, id := range []string{"run1", "run2"} {
		m.is(m.execute(o, m.push(id), usesJava, nil), protocol.StateSucceeded)
		holds(t, m.logContents(id), "home "+home, "17.0.15")
	}
	if got := m.installs(); !slices.Equal(got, []string{"jdk-17"}) {
		t.Errorf("started %q", got)
	}
}

// The computer that runs the tests has no say in what a step finds, whichever
// shell it runs in: every test above that expects a tool to be missing, or to
// be the one it made, rests on it.
func TestInstallMachine_HasNothingOfTheComputers(t *testing.T) {
	m := newInstallMachine(t)
	asker, ok := m.runners[0].Executor.(executor.ToolAsker)
	if !ok {
		t.Fatal("the runner cannot be asked")
	}
	var queries []executor.ToolQuery
	for _, name := range []string{"go", "gofmt", "node", "npm", "npx", "corepack", "pnpm", "yarn", "bun", "bunx", "java", "javac", "python3", "pip3",
		"ruby", "gem", "bundle", "cargo", "rustc", "rustup", "docker", "xcodegen", "pod", "fastlane", "xcrun", "adb", "sdkmanager", "brew", "git", "ls"} {
		queries = append(queries, executor.ToolQuery{Program: name, Args: []string{"--version"}})
	}
	for _, login := range []bool{false, true} {
		for i, a := range asker.AskTools(t.Context(), login, queries) {
			if a.Path != "" || a.Unsure {
				t.Errorf("login %v: %s: %+v", login, queries[i].Program, a)
			}
		}
	}
	fakeProgram(t, m.brew, "go", "1.27.5")
	for _, login := range []bool{false, true} {
		if a := asker.AskTools(t.Context(), login, queries[:1]); a[0].Path != filepath.Join(m.brew, "go") || a[0].Said != "1.27.5" {
			t.Errorf("login %v: %+v", login, a)
		}
	}
}
