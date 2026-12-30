package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/user"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Installs nobody at this machine typed (A124): the agent runs them for a
// control plane's `setup`, or before a job's first step (A128). The tools, the commands and the check at the end
// are those of `latem setup apply`. What differs is here: nothing is written
// to config.toml, the installer gets an environment made for it, no version
// its owner has may move, and every install asks for leave first.

const (
	// unaskedToolTime is how long one tool may take.
	unaskedToolTime = time.Hour
	// maxExactVersions is how many exact versions of one tool such an install
	// may bring this machine to: they are the one part of the list with no
	// end.
	maxExactVersions = 5
	// afterwards is how long looking at the machine after an install may
	// take, also when the install was cancelled.
	afterwards = 5 * time.Minute
)

// unasked is what toolSetup needs beside its own for such an install.
type unasked struct {
	req  install.Request
	lock *install.Lock
	// begun: the tool at hand has been given leave.
	begun bool
	// asked: Request.Held has been asked about it.
	asked bool
	// busy: another install never let it have its turn.
	busy bool
	// stop is why no tool after this one is tried.
	stop error
	// before is what a step found of the list before the last install.
	before map[string]foundTool
	// home and env are the installer's.
	home string
	env  []string
}

// foundTool is a tool as a step finds it.
type foundTool struct{ where, version string }

// unaskedInstaller is the agent's way in, and the only one.
func unaskedInstaller(deps toolchainDeps) install.Func {
	return func(ctx context.Context, req install.Request) ([]protocol.ToolResult, error) {
		choices, err := tools.ParseAll(req.Tools, deps.host())
		if err != nil {
			return nil, err
		}
		u := &unasked{req: req, home: deps.homeDir()}
		name := ""
		if me, err := user.Current(); err == nil {
			name = me.Username
		}
		u.env = install.Environ(os.Environ(), u.home, name, deps.stepBase())

		t := &toolSetup{deps: deps, out: req.Out, unasked: u}
		defer t.close()
		var out []protocol.ToolResult
		t.finished = func(r toolOutcome) {
			res := u.result(r)
			out = append(out, res)
			if req.Ended != nil {
				req.Ended(install.Outcome{ToolResult: res, Why: r.why, Todo: todoLines(r.todo), Busy: u.busy})
			}
		}
		for _, c := range choices {
			u.one(ctx, t, c)
		}
		return out, u.stop
	}
}

// one sets up one tool, in its own time, and looks at the others after it.
func (u *unasked) one(ctx context.Context, t *toolSetup, c tools.Choice) {
	if u.req.Begins != nil {
		u.req.Begins(c.Name())
	}
	skip := func(why error) {
		r := toolOutcome{choice: c}.skipped("%v", why)
		t.done = append(t.done, r)
		t.finished(r)
	}
	if u.stop == nil {
		u.stop = ctx.Err()
	}
	if u.stop == nil {
		u.stop = u.req.Allowed(ctx)
	}
	if u.stop != nil {
		skip(u.stop)
		return
	}
	toolCtx, cancel := context.WithTimeout(ctx, unaskedToolTime)
	defer cancel()
	t.ctx, u.begun, u.asked, u.busy = toolCtx, false, false, false
	defer func() {
		u.lock.Release()
		u.lock = nil
	}()
	t.all([]tools.Choice{c})
}

// result says what came of a tool, in the log and for the control plane.
func (u *unasked) result(r toolOutcome) protocol.ToolResult {
	name := r.choice.Name()
	res := protocol.ToolResult{Name: name, Version: r.version}
	switch r.state {
	case toolReady:
		res.Result = protocol.ToolPresent
		if len(r.ran) > 0 {
			res.Result = protocol.ToolInstalled
		}
		u.req.Note("%s: %s", name, strings.Join(append(r.did(), r.found()), "; "))
	case toolPerson:
		res.Result = protocol.ToolYours
		u.req.Note("%s: %s", name, strings.Join(append(r.did(), "the rest is for a person at this machine"+because(r.why)), "; "))
		for _, l := range todoLines(r.todo) {
			u.req.Note("  %s", l)
		}
		u.req.Note("  then: %s", applyLine(applyTarget{id: name}))
	case toolSkipped:
		res.Result, res.Version = protocol.ToolNotTried, ""
		u.req.Note("%s: not tried: %s", name, r.why)
	case toolFailed:
		res.Result, res.Version = protocol.ToolFailed, ""
		u.req.Note("%s: failed: %s", name, r.why)
	}
	for _, n := range r.notes {
		u.req.Note("  %s", n)
	}
	return res
}

// hold takes the machine's install lock for the tool at hand. It reports
// whether another install had it, after which the tool may be here.
func (u *unasked) hold(ctx context.Context, paths config.Paths) (waited bool, err error) {
	if u.lock != nil {
		return false, nil
	}
	all := ctx
	if u.req.LockWait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, u.req.LockWait)
		defer cancel()
	}
	u.lock, err = install.Acquire(ctx, paths.InstallLock, func() {
		waited = true
		u.req.Note("waiting for another install on this machine to finish")
	})
	if errors.Is(err, install.ErrBusy) && all.Err() == nil {
		u.busy, err = true, fmt.Errorf("another install on this machine has not finished in %d minutes", int(u.req.LockWait.Minutes()))
	}
	return waited, err
}

// held asks whoever wants the tool to look once more, now that nobody else
// installs anything. It reports what the tool came to when that settles it.
func (u *unasked) held(t *toolSetup, r *toolOutcome) (toolOutcome, bool) {
	if u.req.Held == nil || u.asked {
		return toolOutcome{}, false
	}
	u.asked = true
	switch err := u.req.Held(t.ctx, r.choice.Name()); {
	case err == nil:
		return toolOutcome{}, false
	case errors.Is(err, install.ErrHere):
		r.state = toolReady
		return *r, true
	default:
		return r.skipped("%v", err), true
	}
}

// begin asks for leave to start the tool at hand, once, and remembers what
// the machine has before anything runs.
func (u *unasked) begin(t *toolSetup, c tools.Choice) error {
	if u.begun {
		return nil
	}
	if u.before == nil {
		u.before = t.found()
	}
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if err := u.req.Start(t.ctx, c.Name()); err != nil {
		return err
	}
	u.begun = true
	return nil
}

// brew runs one of the list's `brew install` lines under A124's rules.
func (u *unasked) brew(t *toolSetup, r *toolOutcome, bin string, argv []string) error {
	b := install.Brew{Bin: bin, Home: u.home, Listed: tools.Formulae(), Etc: t.deps.etc}
	settings, err := b.Environ()
	if err != nil {
		return err
	}
	env := append(slices.Clone(u.env), settings...)
	was := b.Versions()
	said := &tail{max: 64 << 10}
	err = t.deps.install(t.ctx, append([]string{bin}, argv[1:]...), env, io.MultiWriter(t.out, said))
	for _, m := range install.Moved(was, b.Versions()) {
		r.note("Homebrew also moved %s, a library it needs. The old version is still on disk", m)
	}
	if err == nil {
		return nil
	}
	name := install.Refused(string(said.b))
	if name == "" {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.ctx), time.Minute)
	defer cancel()
	return fmt.Errorf("it would have moved %s from %s to %s, a version this machine's owner relies on, so nothing was installed. "+
		"To accept that, type at this machine: brew upgrade %s, and ask for %s again",
		name, orDash(was[name]), firstOf(b.Newest(ctx, name, env), "a newer one"), name, r.choice.Name())
}

// tail keeps the end of what is written to it.
type tail struct {
	b   []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = slices.Clone(t.b[len(t.b)-t.max:])
	}
	return len(p), nil
}

// after looks at the machine once an install has ended, however it did: each
// tool of the list a step found before has to be where it was, at its
// version, and still run. What is not makes this install a failure. latem
// does not put it back.
func (u *unasked) after(t *toolSetup, r toolOutcome) toolOutcome {
	if !u.begun {
		return r
	}
	// A cancelled install may have been stopped half-way, so it is looked at
	// all the same.
	was := t.ctx
	ctx, cancel := context.WithTimeout(context.WithoutCancel(was), afterwards)
	defer cancel()
	t.ctx = ctx
	now := t.found()
	t.ctx = was
	var changed []string
	for _, name := range slices.Sorted(maps.Keys(u.before)) {
		b, a := u.before[name], now[name]
		switch {
		case a == b || name == r.choice.Tool.Name && r.choice.Tool.Command != "":
		case a.where == "":
			changed = append(changed, fmt.Sprintf("%s %s at %s no longer runs", name, b.version, displayText(b.where)))
		default:
			changed = append(changed, fmt.Sprintf("%s was %s at %s and is now %s at %s",
				name, b.version, displayText(b.where), a.version, displayText(a.where)))
		}
	}
	u.before = now
	if len(changed) == 0 {
		return r
	}
	why := "it changed another tool that jobs here use: " + strings.Join(changed, "; ")
	if r.state == toolFailed {
		why = r.why + ". And " + why
	}
	return r.failed("%s", why)
}

// afterProbes are toolProbes for the look afterwards, of what a step finds
// with nothing named to it. A JDK is the one JAVA_HOME or the PATH gives.
var afterProbes = func() map[string]string {
	m := maps.Clone(toolProbes)
	m[tools.JDK] = `if [ -n "$JAVA_HOME" ]; then echo "$JAVA_HOME/bin/javac"; "$JAVA_HOME/bin/javac" -version 2>&1; else command -v javac; javac -version 2>&1; fi`
	return m
}()

// found is every tool of the list a job's step finds and can run.
func (t *toolSetup) found() map[string]foundTool {
	out := map[string]foundTool{}
	p, err := t.place()
	if err != nil {
		return out
	}
	sdk := p.env("ANDROID_HOME")
	if sdk == "" {
		sdk = t.deps.probe(t.ctx, p.path).AndroidSDK
	}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for name, script := range afterProbes {
		if name == tools.AndroidSDK && sdk == "" {
			continue
		}
		env := t.stepEnv(p, p.path, nil)
		if name == tools.AndroidSDK {
			env["ANDROID_HOME"] = sdk
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			said, err := t.deps.step(t.ctx, false, env, script)
			where, rest, _ := strings.Cut(strings.TrimSpace(said), "\n")
			if err != nil || where == "" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			out[name] = foundTool{where: where, version: versionIn.FindString(rest)}
		}()
	}
	wg.Wait()
	return out
}

// exact puts an exact version, or the newest of a line, on disk. Nothing is
// written of it: which job gets it is in the job's own commit (A127).
func (u *unasked) exact(t *toolSetup, r toolOutcome, p place) toolOutcome {
	c := r.choice
	store := t.deps.store(p.cfg.Paths)
	// A line may have moved on, which only its maker can say.
	exact, here := store.Copy(c)
	if !here || c.Line() || !store.HasTargets(exact, u.req.Targets[c.Tool.Name]) {
		if _, err := u.hold(t.ctx, p.cfg.Paths); err != nil {
			return r.skipped("%v", err)
		}
		if r, done := u.held(t, &r); done {
			return r
		}
		exact, here = store.Copy(c)
	}
	targets := u.req.Targets[c.Tool.Name]
	if c.Line() {
		var err error
		if exact, here, err = store.Due(t.ctx, c); err != nil {
			return r.failed("%v", err)
		}
	}
	if whole := here && store.HasTargets(exact, targets); !whole {
		if have := store.Versions(c.Tool); len(have) >= maxExactVersions && !slices.ContainsFunc(have, func(h tools.Choice) bool { return h.Version == exact.Version }) {
			var names []string
			for _, h := range have {
				names = append(names, h.Name())
			}
			return r.failed("this machine has %s already, and %d exact versions of %s is the most latem installs unasked. "+
				"One no job has used for 30 days is removed by itself. At this machine, latem setup apply %s installs it all the same",
				strings.Join(names, ", "), maxExactVersions, c.Tool.Title, c.Name())
		}
		if err := u.begin(t, c); err != nil {
			u.stop = err
			return r.skipped("%v", err)
		}
		fetched, err := store.Install(t.ctx, t.out, c, toolstore.Extra{Targets: targets})
		if err != nil {
			return r.failed("%v", err)
		}
		if fetched {
			r.ran = append(r.ran, "downloaded it from "+c.Tool.Version.From)
		}
		exact, _ = store.Copy(c)
	}
	// Being asked for starts its 30 days again.
	if release, err := store.Use(exact); err == nil {
		release()
	}
	if r = t.exactInStep(r, p, store, exact); r.state == toolReady {
		r.note("it is on this machine's disk, and a job gets it when its commit asks for it")
	}
	return r
}

// runLine is one of the list's commands, run unasked.
func (u *unasked) runLine(t *toolSetup, r *toolOutcome, bin string, argv []string, line string) (toolOutcome, bool) {
	if argv[0] == "brew" {
		b := install.Brew{Bin: bin, Home: u.home, Etc: t.deps.etc}
		if err := b.CheckFiles(); err != nil {
			return r.failed("%v", err), true
		}
	}
	if err := u.begin(t, r.choice); err != nil {
		u.stop = err
		return r.skipped("%v", err), true
	}
	u.req.Note("$ %s", line)
	var err error
	if argv[0] == "brew" {
		err = u.brew(t, r, bin, argv)
	} else {
		err = t.deps.install(t.ctx, append([]string{bin}, argv[1:]...), u.env, t.out)
	}
	if err != nil {
		if errors.Is(t.ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("it was stopped after %d minutes", int(unaskedToolTime.Minutes()))
		}
		return r.failed("`%s` failed: %v", line, err), true
	}
	return toolOutcome{}, false
}
