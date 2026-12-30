package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/readiness"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/internal/versions"
	"github.com/Abyssinia-Labs/latem/internal/workflow/ghcmd"
)

// Tools by name (A125): what `latem setup apply go jdk-17` and `latem setup
// --tools go,jdk-17` do for each. What installs a tool is internal/tools'
// list, run as setup runs any fix (A60); this adds what makes it a tool a
// job has: the PATH and JAVA_HOME of the native runner's steps, and a check
// that a step finds it, in a step's shell and environment and not this one's.

// toolState is how one tool came out.
type toolState int

const (
	toolReady  toolState = iota // a job's step has it
	toolPerson                  // the rest is a person's to do
	toolFailed
	toolSkipped // not tried: only an unasked install says so (A124)
)

// toolOutcome is what came of one tool.
type toolOutcome struct {
	choice tools.Choice
	state  toolState
	// ran are the commands latem ran, and wrote the lines it put in
	// config.toml: with neither, a tool that is ready was here already.
	ran, wrote []string
	version    string // as the tool says it, "1.27.5"
	where      string // the program a step finds
	// prepend and env are what a step needs to find it that no runner says,
	// where nothing may be written (A124).
	prepend []string
	env     map[string]string
	why     string // of a failure, or what a person's step waits for
	todo    []tools.Step
	after   string // the tool a person's step is for, when it is another's
	notes   []string
	took    time.Duration
}

func (r *toolOutcome) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

func (r toolOutcome) failed(format string, args ...any) toolOutcome {
	r.state, r.why = toolFailed, fmt.Sprintf(format, args...)
	return r
}

func (r toolOutcome) skipped(format string, args ...any) toolOutcome {
	r.state, r.why = toolSkipped, fmt.Sprintf(format, args...)
	return r
}

func (r toolOutcome) persons(why string, steps ...tools.Step) toolOutcome {
	r.state, r.why, r.todo = toolPerson, why, steps
	return r
}

// toolSetup installs tools, one after another.
type toolSetup struct {
	ctx  context.Context
	deps toolchainDeps
	// out takes what the commands print.
	out io.Writer
	// view has the repositories' files, for the versions they pin; read when
	// one is asked for, and closed by whoever made this.
	view *machineView
	// repos are the repositories an exact version is for, when someone says.
	repos []string
	// starting is told of each tool before it, and finished after.
	starting func(tools.Choice)
	finished func(toolOutcome)
	// unasked is set when nobody at this machine asked (A124).
	unasked *unasked

	done []toolOutcome
}

// files are a repository's.
func (t *toolSetup) files(cfg *config.Config, key string) (*repoFiles, error) {
	if t.view == nil {
		v, err := openMachineView(t.ctx, cfg, t.deps, fromMirrorThenRemote)
		if err != nil {
			return nil, err
		}
		t.view = v
	}
	if f, ok := t.view.files[key]; ok {
		return f, nil
	}
	return nil, errors.New("it could not be read")
}

func (t *toolSetup) close() {
	if t.view != nil {
		t.view.close()
	}
}

// parseTools reads names of tools, each once, in the order the list installs
// them, and refuses one that is for another system. A name that is no tool
// is a *tools.NameError.
func parseTools(names []string, host system.Host) ([]tools.Choice, error) {
	return tools.ParseAll(names, host)
}

// all sets up each of choices. One that fails does not stop those that do
// not need it.
func (t *toolSetup) all(choices []tools.Choice) []toolOutcome {
	for _, c := range choices {
		if t.starting != nil {
			t.starting(c)
		}
		start := time.Now()
		var r toolOutcome
		if c.ForProject() || c.Line() {
			r = t.project(c)
		} else {
			r = t.machine(c)
		}
		if t.unasked != nil {
			r = t.unasked.after(t, r)
		}
		r.took = time.Since(start)
		t.done = append(t.done, r)
		if t.finished != nil {
			t.finished(r)
		}
	}
	return t.done
}

// place is where a job's steps run: the native runner, or nil on a machine
// with none, and the PATH a step of it starts from.
type place struct {
	cfg    *config.Config
	runner *config.Runner
	path   string
}

func (t *toolSetup) place() (place, error) {
	cfg, err := loadConfig()
	if err != nil {
		return place{}, err
	}
	p := place{cfg: cfg, path: t.deps.stepBase()}
	if i := slices.IndexFunc(cfg.Runners, func(r *config.Runner) bool { return r.Executor == config.ExecutorNative }); i >= 0 {
		p.runner = cfg.Runners[i]
		p.path = ghcmd.PrependPath(p.runner.NativePathPrepend(), p.path)
	}
	return p, nil
}

func (p place) env(name string) string {
	if p.runner == nil {
		return ""
	}
	return p.runner.NativeEnv()[name]
}

// toolLook is a tool as one look finds it.
type toolLook struct {
	// here: it is on this machine, and prepend and env are what a step needs
	// to find it that the runner does not say yet.
	here    bool
	prepend []string
	env     map[string]string
	// fix is what latem runs next to bring it here, and todo a person's part.
	fix  [][]string
	todo []tools.Step
	why  string
	// change is a config.toml edit that is no runner's.
	change []readiness.Change
	notes  []string
	// blockedBy is a tool of the list that has to be here first.
	blockedBy string
}

// rounds bounds how many times one tool is looked at again after a command:
// the Android SDK is its tools, then its first package, then a platform.
const rounds = 5

// machine installs a tool for every job of this machine.
func (t *toolSetup) machine(c tools.Choice) toolOutcome {
	r := toolOutcome{choice: c}
	for round := 0; round < rounds; round++ {
		p, err := t.place()
		if err != nil {
			return r.failed("%v", err)
		}
		if p.runner == nil && c.Tool.Name != tools.Docker && len(r.notes) == 0 {
			r.note("this machine has no native runner, so no job here uses it: a docker runner's jobs have what their image has")
		}
		l := t.look(c, p)
		if t.unasked != nil && len(l.change) > 0 {
			return r.persons("it needs a line in config.toml, which only a person here writes",
				tools.Step{Person: true, Argv: []string{"latem", "setup", "apply", c.Name()}})
		}
		if l.here || len(l.prepend)+len(l.env) > 0 {
			if err := t.wire(&r, p, l); err != nil {
				return r.failed("config.toml was left as it was: %v", err)
			}
		}
		for _, n := range l.notes { // each look says them again
			if !slices.Contains(r.notes, n) {
				r.notes = append(r.notes, n)
			}
		}
		switch {
		case l.here:
			return t.check(r)
		case l.blockedBy != "":
			return t.blocked(r, l.blockedBy)
		case len(l.fix) == 0:
			return r.persons(l.why, l.todo...)
		}
		if t.unasked != nil {
			waited, err := t.unasked.hold(t.ctx, p.cfg.Paths)
			if err != nil {
				return r.skipped("%v", err)
			}
			if waited { // it may be here now
				round--
				continue
			}
			if r, done := t.unasked.held(t, &r); done {
				return r
			}
		}
		for _, argv := range l.fix {
			line := needs.CommandLine(argv)
			if slices.Contains(r.ran, line) {
				return r.failed("ran `%s`, and a job's step still does not find %s", line, c.Title())
			}
			if stop, done := t.run(&r, argv, line); done {
				return stop
			}
			r.ran = append(r.ran, line)
		}
	}
	return r.failed("%s is not whole after %s", c.Title(), strings.Join(r.ran, "; "))
}

// run runs one command of the list. It reports what the tool came to when
// the command could not or did not work.
func (t *toolSetup) run(r *toolOutcome, argv []string, line string) (toolOutcome, bool) {
	bin, err := t.deps.lookPath(argv[0])
	if err != nil {
		if argv[0] == "brew" {
			return r.persons("needs Homebrew first", tools.Prerequisites()[0].Steps...), true
		}
		return r.failed("`%s` needs %s, which is not installed", line, argv[0]), true
	}
	if argv[0] == "brew" {
		if owner, mine := t.deps.brewOwner(bin); !mine {
			return r.persons("Homebrew here is "+owner+"'s, and this account cannot install into it",
				tools.Step{Person: true, Argv: argv, Words: "as " + owner}), true
		}
	}
	if t.unasked != nil {
		return t.unasked.runLine(t, r, bin, argv, line)
	}
	printf(t.out, "\n$ %s\n", line)
	if err := t.deps.install(t.ctx, append([]string{bin}, argv[1:]...), nil, t.out); err != nil {
		return r.failed("`%s` failed: %v", line, err), true
	}
	return toolOutcome{}, false
}

// blocked is a tool whose need, another tool, is not here: a person's when
// that one is, since this can only follow it.
func (t *toolSetup) blocked(r toolOutcome, need string) toolOutcome {
	c, _ := tools.Parse(need)
	for _, d := range t.done {
		if d.choice.Tool.Name == c.Tool.Name && d.state != toolReady {
			if d.state == toolPerson {
				r.after = d.choice.Name()
				return r.persons("needs " + c.Title() + " first")
			}
			if t.unasked != nil {
				return r.skipped("needs %s, which was not installed", c.Title())
			}
			return r.failed("needs %s, which failed", c.Title())
		}
	}
	return r.failed("needs %s first: latem setup apply %s %s", c.Title(), need, r.choice.Name())
}

// look finds c on this machine as p's steps would.
func (t *toolSetup) look(c tools.Choice, p place) toolLook {
	switch c.Tool.Name {
	case tools.Docker:
		return t.lookDocker(c, p)
	case tools.JDK, tools.AndroidSDK, tools.AndroidEmulator, tools.IOSSimulator:
		tc := t.deps.probe(t.ctx, p.path)
		tc.Host = t.deps.host()
		if p.env("DEVELOPER_DIR") != "" {
			tc.DeveloperDir = p.env("DEVELOPER_DIR")
		}
		switch c.Tool.Name {
		case tools.JDK:
			return lookJDK(c, p, tc)
		case tools.IOSSimulator:
			return lookSimulator(c, tc)
		}
		return lookAndroid(c, p, tc)
	}
	return t.lookCommand(c, p)
}

// split sorts a tool's steps into latem's and a person's.
func split(c tools.Choice, host system.Host) (fix [][]string, todo []tools.Step) {
	steps, _ := c.Steps(host)
	for _, s := range steps {
		if s.Person {
			todo = append(todo, s)
		} else {
			fix = append(fix, s.Argv)
		}
	}
	return fix, todo
}

// lookCommand finds a tool that is a program: on a step's PATH, or where its
// own installer or Homebrew puts it and no step looks.
func (t *toolSetup) lookCommand(c tools.Choice, p place) toolLook {
	var l toolLook
	if bin := t.deps.find(c.Tool.Command, p.path); bin != "" {
		if t.usable(c, bin) {
			l.here = true
			return l
		}
	}
	for _, dir := range t.deps.elsewhere(c) {
		if bin := t.deps.find(c.Tool.Command, dir); bin != "" && t.usable(c, bin) {
			l.here, l.prepend = true, []string{dir}
			return l
		}
	}
	l.fix, l.todo = split(c, t.deps.host())
	return l
}

// usable reports whether a program that is there is the tool a job wants.
func (t *toolSetup) usable(c tools.Choice, bin string) bool {
	return !c.Tool.StandIn(t.deps.host(), bin, func() bool { return t.deps.lineTools(t.ctx) })
}

func lookJDK(c tools.Choice, p place, tc system.Toolchains) toolLook {
	major, _ := strconv.Atoi(c.Version)
	home := tc.JDKHome(major)
	if home == "" {
		l := toolLook{}
		l.fix, l.todo = split(c, tc.Host)
		return l
	}
	l := toolLook{here: true}
	switch set := p.env("JAVA_HOME"); {
	case set == "" && tc.StepJDK == major:
	case set == "" || set == home:
		l.env = map[string]string{"JAVA_HOME": home}
		if tc.StepJDK != major {
			l.prepend = []string{filepath.Join(home, "bin")}
		}
	default:
		// A60: a name the runner's env sets is its owner's.
		l.notes = []string{fmt.Sprintf("JAVA_HOME stays %s; a job that wants JDK %d sets JAVA_HOME to %s", set, major, home)}
	}
	return l
}

func lookSimulator(c tools.Choice, tc system.Toolchains) toolLook {
	xcode := needs.Gaps(needs.Report{Requires: []needs.Requirement{{Key: needs.Xcode}}}, tc, needs.ExecutorNative)
	switch {
	case len(tc.Xcodes) == 0:
		return toolLook{why: "needs Xcode first", todo: []tools.Step{{Person: true, Words: "install Xcode from the App Store and open it once"}}}
	case len(xcode) > 0:
		l := toolLook{why: "needs Xcode selected first"}
		for _, argv := range xcode[0].Yours {
			l.todo = append(l.todo, tools.Step{Person: true, Argv: argv})
		}
		return l
	case tc.HasIOSRuntime():
		return toolLook{here: true}
	}
	l := toolLook{}
	l.fix, l.todo = split(c, tc.Host)
	return l
}

// lookAndroid is the SDK, one step at a time as needs.Gaps has them, and the
// emulator, a package of it.
func lookAndroid(c tools.Choice, p place, tc system.Toolchains) toolLook {
	var l toolLook
	if tc.AndroidSDK != "" && p.env("ANDROID_HOME") == "" {
		l.env = map[string]string{"ANDROID_HOME": tc.AndroidSDK}
	}
	if set := p.env("ANDROID_HOME"); set != "" && tc.AndroidSDK != "" && set != tc.AndroidSDK {
		l.notes = append(l.notes, fmt.Sprintf("ANDROID_HOME stays %s, and the SDK found is at %s", set, tc.AndroidSDK))
	}
	jdk := tc.JDKAtLeast(needs.AndroidJDK)
	if c.Tool.Name == tools.AndroidEmulator {
		switch {
		case tc.AndroidEmulator:
			l.here = true
		case tc.AndroidSDK == "" || tc.SDKManager == "" || !tc.AndroidLicensed:
			l.blockedBy = tools.AndroidSDK
		case jdk == "":
			l.blockedBy = jdkForSDK
		default:
			l.fix = [][]string{{"env", "JAVA_HOME=" + jdk, tc.SDKManager, "emulator"}}
		}
		return l
	}
	if jdk == "" {
		l.blockedBy = jdkForSDK
		return l
	}
	gaps := needs.Gaps(needs.Report{Requires: []needs.Requirement{{Key: needs.AndroidSDK, Version: c.Version}}}, tc, needs.ExecutorNative)
	if len(gaps) == 0 {
		l.here = true
		return l
	}
	l.fix = gaps[0].Fix
	for _, argv := range gaps[0].Yours {
		l.why = "its first package asks you to accept Google's licence"
		l.todo = append(l.todo, tools.Step{Person: true, Argv: argv})
	}
	if len(l.fix) == 0 {
		for _, w := range gaps[0].Manual {
			l.todo = append(l.todo, tools.Step{Person: true, Words: w})
		}
	}
	return l
}

var jdkForSDK = tools.JDK + "-" + strconv.Itoa(needs.AndroidJDK)

// lookDocker is a daemon that answers where the agent asks it.
func (t *toolSetup) lookDocker(c tools.Choice, p place) toolLook {
	d := t.deps.docker(t.ctx, p.cfg.Docker.Host)
	switch {
	case d.Answers:
		return toolLook{here: true}
	case d.Found != "":
		return toolLook{here: true, change: []readiness.Change{readiness.DockerHostChange(d.Found)}}
	}
	l := toolLook{}
	_, l.todo = split(c, t.deps.host())
	if _, err := t.deps.lookPath("docker"); err == nil {
		l.why = "it is installed, and no daemon answers"
		if t.deps.host().Linux() {
			l.todo = l.todo[1:]
		} else {
			l.todo = []tools.Step{{Person: true, Words: "start Docker Desktop, OrbStack or Colima"}}
		}
	}
	return l
}

// wire tells the native runner's steps where a tool is.
func (t *toolSetup) wire(r *toolOutcome, p place, l toolLook) error {
	if len(l.change) > 0 {
		if err := applyChanges(l.change); err != nil {
			return err
		}
		r.wrote = append(r.wrote, changeLines(l.change)...)
	}
	if len(l.prepend)+len(l.env) == 0 {
		return nil
	}
	if p.runner == nil {
		return nil // machine said there is none
	}
	if t.unasked != nil {
		// Only a person's `latem setup apply` writes it, for every job (A124).
		r.prepend, r.env = l.prepend, l.env
		r.note("no job's PATH or environment says where it is yet: %s puts it there for every job here",
			applyLine(applyTarget{id: r.choice.Name()}))
		return nil
	}
	lines, _, err := wireRunner(p.cfg, p.runner, l.prepend, l.env)
	r.wrote = append(r.wrote, lines...)
	return err
}

// probes are what a step runs to show it has a tool. The first line each
// prints is the program found, and the next its version.
var toolProbes = map[string]string{
	tools.Node:      `command -v node; node --version`,
	tools.Bun:       `command -v bun; bun --version`,
	tools.Python:    `command -v python3; python3 --version`,
	tools.Go:        `command -v go; go version`,
	tools.Rust:      `command -v cargo; cargo --version`,
	tools.Ruby:      `command -v ruby; ruby --version`,
	tools.CocoaPods: `command -v pod; pod --version`,
	// It prints where it is installed first.
	tools.Fastlane:   `command -v fastlane; v="$(fastlane --version)"; printf '%s\n' "$v" | tail -n 1`,
	tools.XcodeGen:   `command -v xcodegen; xcodegen --version`,
	tools.JDK:        `echo "$JAVA_HOME/bin/javac"; "$JAVA_HOME/bin/javac" -version 2>&1`,
	tools.AndroidSDK: `echo "$ANDROID_HOME"; "$ANDROID_HOME/platform-tools/adb" version`,
}

// check runs r's tool as a step would. That is the last word: a tool that
// only this shell finds is not one a job has.
func (t *toolSetup) check(r toolOutcome) toolOutcome {
	p, err := t.place()
	if err != nil {
		return r.failed("%v", err)
	}
	script, ok := toolProbes[r.choice.Tool.Name]
	if !ok {
		return r // the probe that found it is all there is to ask
	}
	env := map[string]string{}
	maps.Copy(env, r.env)
	switch r.choice.Tool.Name {
	case tools.JDK:
		major, _ := strconv.Atoi(r.choice.Version)
		env["JAVA_HOME"] = t.deps.probe(t.ctx, p.path).JDKHome(major)
	case tools.AndroidSDK:
		env["ANDROID_HOME"] = t.deps.probe(t.ctx, p.path).AndroidSDK
	}
	return t.inStep(r, p, ghcmd.PrependPath(r.prepend, p.path), env, script)
}

var versionIn = regexp.MustCompile(`[0-9]+(\.[0-9]+)+`)

// inStep runs script in GitHub's shell with a step's environment, and reads
// what it says into r.
func (t *toolSetup) inStep(r toolOutcome, p place, path string, extra map[string]string, script string) toolOutcome {
	env := t.stepEnv(p, path, extra)
	out, err := t.deps.step(t.ctx, false, env, script)
	where, rest, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if err != nil {
		said := displayText(firstOf(rest, where))
		if said != "" {
			said = ": " + said
		}
		return r.failed("a job's step cannot run it (%v)%s", err, said)
	}
	r.where, r.version = where, versionIn.FindString(rest)
	if cmd := r.choice.Tool.Command; cmd != "" && !r.choice.ForProject() && !r.choice.Line() {
		// §9's shell is a login shell, and what a profile puts first is its
		// owner's to say. GitHub's shells, every workflow's, read none.
		// It may also print, before the answer.
		said, err := t.deps.step(t.ctx, true, env, "command -v "+cmd)
		lines := strings.Split(strings.TrimSpace(said), "\n")
		if other := lines[len(lines)-1]; err != nil || !sameFile(other, where) {
			found := "finds none"
			if err == nil && other != "" {
				found = "finds " + displayText(other)
			}
			r.note("a jobs.yaml step runs in a login shell, and with this account's profile it %s", found)
		}
	}
	return r
}

// stepEnv is a step's environment, with extra over the runner's.
func (t *toolSetup) stepEnv(p place, path string, extra map[string]string) map[string]string {
	env := map[string]string{"LANG": "en_US.UTF-8", "HOME": t.deps.homeDir(), "GOTOOLCHAIN": "local", "FASTLANE_SKIP_UPDATE_CHECK": "1"}
	if p.runner != nil {
		maps.Copy(env, p.runner.NativeEnv())
	}
	maps.Copy(env, extra)
	env["PATH"] = path
	return env
}

func firstOf(words ...string) string {
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" {
			first, _, _ := strings.Cut(w, "\n")
			return first
		}
	}
	return ""
}

// sameFile: Homebrew's bin holds links, and two PATHs can reach one program
// by either end.
func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// project puts an exact version, or the newest of a line, here for the
// repositories that ask for it. The machine's own version of the tool is not
// looked at.
func (t *toolSetup) project(c tools.Choice) toolOutcome {
	r := toolOutcome{choice: c}
	p, err := t.place()
	if err != nil {
		return r.failed("%v", err)
	}
	if p.runner == nil {
		return r.failed("this machine has no native runner, and only its jobs use a tool of the machine's: a docker runner's have what their image has")
	}
	if t.unasked != nil {
		return t.unasked.exact(t, r, p)
	}
	keys, extra, err := t.askedBy(c, p.cfg)
	if err != nil {
		return r.failed("%v", err)
	}
	store := t.deps.store(p.cfg.Paths)
	lock, err := install.Acquire(t.ctx, p.cfg.Paths.InstallLock, sayWaiting(t.out))
	if err != nil {
		return r.failed("%v", err)
	}
	defer lock.Release()
	fetched, err := store.Install(t.ctx, t.out, c, extra)
	if err != nil {
		return r.failed("%v", err)
	}
	if fetched {
		r.ran = append(r.ran, "downloaded it from "+c.Tool.Version.From)
	}
	exact, _ := store.Copy(c)
	if r = t.exactInStep(r, p, store, exact); r.state != toolReady {
		return r
	}
	if c.Line() {
		// Which jobs get it is in their commits, and nothing is written.
		if len(keys) == 0 {
			r.note("no repository on this machine asks for it yet: a job gets it when its commit does")
		} else {
			r.note("the jobs of %s get it, and of any other repository that asks", strings.Join(keys, ", "))
		}
		return r
	}
	for _, key := range keys {
		line, err := giveRepoTool(p.cfg, key, c)
		if err != nil {
			return r.failed("config.toml was left as it was: %v", err)
		}
		if line != "" {
			r.wrote = append(r.wrote, line)
		}
	}
	r.note("only the jobs of %s find it", strings.Join(keys, ", "))
	return r
}

// exactInStep checks that a step with exact's folder first runs exact.
func (t *toolSetup) exactInStep(r toolOutcome, p place, store toolstore.Store, exact tools.Choice) toolOutcome {
	bin, _ := store.Bin(exact)
	if r = t.inStep(r, p, ghcmd.PrependPath([]string{bin}, p.path), nil, toolProbes[exact.Tool.Name]); r.state != toolReady {
		return r
	}
	if !sameFile(r.where, filepath.Join(bin, exact.Tool.Command)) {
		return r.failed("a job's step finds %s before it", displayText(r.where))
	}
	if r.version != exact.Version {
		return r.failed("a job's step runs %s, and not %s", firstOf(r.version, "one that does not say its version"), exact.Version)
	}
	return r
}

// askedBy is the repositories c is for: those said, or those whose files ask
// for it. An exact version that none asks for is refused, and a line is not:
// it is in no job's way.
func (t *toolSetup) askedBy(c tools.Choice, cfg *config.Config) ([]string, toolstore.Extra, error) {
	keys := t.repos
	said := len(keys) > 0
	if !said {
		keys = sortedStrings(cfg.Repos)
	}
	var out, others []string
	var extra toolstore.Extra
	for _, key := range keys {
		files, err := t.files(cfg, key)
		if err != nil {
			if said {
				out = append(out, key) // its word is enough
				continue
			}
			others = append(others, fmt.Sprintf("%s was not read: %v", key, err))
			continue
		}
		match := false
		for _, ask := range versions.Read(files.fsys, c.Tool) {
			if asksFor(ask, c) {
				match = true
				extra.Targets = append(extra.Targets, ask.Targets...)
				break
			}
			wants := ask.Text()
			if ask.Unread {
				wants = "a version latem cannot read"
			}
			others = append(others, fmt.Sprintf("%s has %s in %s", key, wants, ask.Where()))
		}
		if match || said {
			out = append(out, key)
		}
	}
	if len(out) > 0 || c.Line() {
		return out, extra, nil
	}
	why := "no repository on this machine pins " + c.Title()
	if len(others) > 0 {
		why += " (" + joinSome(others, 3) + ")"
	}
	return nil, extra, fmt.Errorf("%s. Its files say so in %s; or name the repository: latem setup apply %s --repo <key>",
		why, strings.Join(c.Tool.Version.Pins, ", "), c.Name())
}

// asksFor reports whether an ask is for c: the version it pins or, for one
// that names a least version, that version itself, and for a line the name
// that would meet it.
func asksFor(a versions.Ask, c tools.Choice) bool {
	if want, ok := a.Choice(); ok && want.Name() == c.Name() {
		return true
	}
	return c.ForProject() && !a.Unread && a.Pin == "" && a.Min.String() == c.Version
}

// giveRepoTool writes c into [repos.<key>] tools, in place of another version
// of the same tool, and returns the line it wrote.
func giveRepoTool(cfg *config.Config, key string, c tools.Choice) (string, error) {
	line := ""
	_, err := editConfigNow(cfg.Paths, func(body string, now *config.Config) (string, error) {
		repo := now.Repos[key]
		if !sameRepo(repo, cfg.Repos[key]) {
			return "", fmt.Errorf("repos.%s was given to another repository or removed meanwhile", key)
		}
		var list []string
		for _, have := range repo.Tools {
			h, err := tools.Parse(have)
			if err == nil && h.Tool.Name == c.Tool.Name {
				continue
			}
			list = append(list, have)
		}
		list = append(list, c.Name())
		slices.Sort(list)
		if slices.Equal(list, slices.Sorted(slices.Values(repo.Tools))) {
			return body, nil
		}
		line = "[repos." + key + "] tools = " + tomlStringList(list)
		return setTableKey(body, []string{"repos", key}, []string{"repos"}, "tools", tomlStringList(list))
	})
	if err != nil {
		return "", err
	}
	return line, nil
}

// The real machine, behind toolchainDeps' seams.

// stepBase is the PATH a step starts from before its runner's path_prepend.
func (d toolchainDeps) stepBase() string {
	if d.base != "" {
		return d.base
	}
	return servicePath(system.New(system.Options{}))
}

func (d toolchainDeps) homeDir() string {
	if d.home != "" {
		return d.home
	}
	home, _ := os.UserHomeDir()
	return home
}

// elsewhere are the directories a tool's own installer, or a keg-only
// formula, puts it in that are on no PATH the agent has.
func (d toolchainDeps) elsewhere(c tools.Choice) []string {
	var dirs []string
	home := d.homeDir()
	switch c.Tool.Name {
	case tools.Bun:
		dirs = append(dirs, filepath.Join(home, ".bun", "bin"))
	case tools.Rust:
		dirs = append(dirs, filepath.Join(home, ".cargo", "bin"))
	case tools.Ruby:
		if brew, err := d.lookPath("brew"); err == nil {
			dirs = append(dirs, filepath.Join(filepath.Dir(filepath.Dir(brew)), "opt", "ruby", "bin"))
		}
	}
	return dirs
}

// findIn finds a program in a PATH list.
func findIn(name, list string) string {
	for _, dir := range filepath.SplitList(list) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		// #nosec G703 -- dir is the agent's PATH or a fixed place, and name a
		// program of latem's own list.
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// haveLineTools reports whether a Mac has a developer directory, without
// which /usr/bin/python3 is a window that offers one.
func haveLineTools(ctx context.Context) bool {
	return exec.CommandContext(ctx, "/usr/bin/xcode-select", "-p").Run() == nil
}

// stepTimeout is how long one check may take: CocoaPods and fastlane load a
// good part of Ruby to say their version.
const stepTimeout = 2 * time.Minute

// runStep runs one of toolProbes as a step runs: GitHub's shell, or §9's
// login shell, with env and nothing else, away from any project's files.
func runStep(ctx context.Context, login bool, env map[string]string, script string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "latem-step-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	args := []string{"-e", "-c", script}
	if login {
		args = []string{"-lc", script}
	}
	c := exec.CommandContext(ctx, "/bin/bash", args...) //nolint:gosec // a constant of toolProbes
	c.Dir = dir
	c.WaitDelay = 5 * time.Second
	for k, v := range env {
		c.Env = append(c.Env, k+"="+v)
	}
	var out, errOut strings.Builder
	c.Stdout, c.Stderr = &out, &errOut
	err = c.Run()
	if ctx.Err() != nil {
		err = errors.New("it did not answer")
	}
	if err != nil && strings.TrimSpace(errOut.String()) != "" {
		return out.String() + "\n" + errOut.String(), err
	}
	return out.String(), err
}

// did is what latem did for a tool, in words.
func (r toolOutcome) did() []string {
	var out []string
	for _, line := range r.ran {
		if !strings.HasPrefix(line, "downloaded ") {
			line = "ran " + line
		}
		out = append(out, line)
	}
	if len(r.wrote) > 0 {
		out = append(out, "wrote "+strings.Join(r.wrote, "; "))
	}
	return out
}

// found is what a job's step has now.
func (r toolOutcome) found() string {
	s := "a job's step finds it"
	if len(r.ran)+len(r.wrote) == 0 {
		s = "already here, and " + s
	}
	if r.version != "" {
		s += ", " + r.version
	}
	if r.where != "" {
		s += " at " + displayText(r.where)
	}
	return s
}

func because(why string) string {
	if why == "" {
		return ""
	}
	return ": " + why
}

// todoLines are a person's steps, a command on a line of its own.
func todoLines(steps []tools.Step) []string {
	var out []string
	for _, s := range steps {
		switch text := s.Text(); {
		case text != "" && s.Words != "":
			out = append(out, text+"   ("+s.Words+")")
		case text != "":
			out = append(out, text)
		default:
			out = append(out, s.Words)
		}
	}
	return out
}

// setupTools is setup's step for --tools: a line for each, and what is left
// for a person said by the caller, after doctor, where it is the last thing
// read. What a command prints is shown only when it fails.
func setupTools(ctx context.Context, out io.Writer, deps toolchainDeps, choices []tools.Choice) []toolOutcome {
	st := newStyler(out)
	width := 0
	for _, c := range choices {
		width = max(width, len(c.Title()))
	}
	var log bytes.Buffer
	t := &toolSetup{ctx: ctx, deps: deps, out: &log}
	defer t.close()
	t.starting = func(c tools.Choice) {
		log.Reset()
		if st.color { // a terminal: the line is replaced by what came of it
			printf(out, "  %s %s  %s", st.accent("·"), st.column(c.Title(), width), st.dim("installing, if it is not here…"))
		}
	}
	t.finished = func(r toolOutcome) {
		if st.color {
			printf(out, "\r\x1b[K")
		}
		mark, said := st.ok("✓"), ""
		switch {
		case r.state == toolPerson:
			mark, said = st.warn("!"), firstOf(r.why, "a command that is a person's")+"  "+st.warn("yours")
		case r.state == toolFailed:
			mark, said = st.bad("✗"), r.why
		case len(r.ran) > 0:
			said = strings.Join(r.ran, "; ") + "  " + st.dim(r.took.Round(time.Second).String())
		default:
			said = "already here" + prefixed(", ", r.version)
		}
		printf(out, "  %s %s  %s\n", mark, st.column(r.choice.Title(), width), said)
		for _, l := range r.wrote {
			printf(out, "      in config.toml: %s\n", l)
		}
		for _, n := range r.notes {
			printf(out, "      %s\n", n)
		}
		if r.state == toolFailed {
			for _, l := range printedLast(log.String(), 12) {
				printf(out, "      %s\n", st.dim(l))
			}
		}
	}
	return t.all(choices)
}

func prefixed(before, s string) string {
	if s == "" {
		return ""
	}
	return before + s
}

// printedLast is the end of what a command printed, as safe to show.
func printedLast(text string, n int) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l = displayText(strings.TrimRight(l, " \r")); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out[max(0, len(out)-n):]
}

// printYours is what setup leaves to a person, numbered: what to do, and the
// one command that goes on from there with every tool that waited for it.
func printYours(out io.Writer, results []toolOutcome) {
	type todo struct {
		title string
		steps []string
		names []string
	}
	var list []*todo
	for _, r := range results {
		if r.state != toolPerson {
			continue
		}
		steps := todoLines(r.todo)
		i := slices.IndexFunc(list, func(t *todo) bool {
			return slices.Contains(t.names, r.after) || r.after == "" && slices.Equal(t.steps, steps)
		})
		if i < 0 {
			list = append(list, &todo{title: r.choice.Title(), steps: steps, names: []string{r.choice.Name()}})
			continue
		}
		list[i].title += ", " + r.choice.Title()
		list[i].names = append(list[i].names, r.choice.Name())
	}
	if len(list) == 0 {
		return
	}
	st := newStyler(out)
	printf(out, "\n%s\n", st.heading("yours to do"))
	for i, t := range list {
		printf(out, "  %d  %s\n", i+1, t.title)
		for _, l := range t.steps {
			printf(out, "       %s\n", l)
		}
		printf(out, "     then run:  %s\n", st.accent("latem setup apply "+strings.Join(t.names, " ")+configDirFlag()))
	}
}

// failedTools names the tools that failed, for setup's exit.
func failedTools(results []toolOutcome) error {
	var names []string
	for _, r := range results {
		if r.state == toolFailed {
			names = append(names, r.choice.Name())
		}
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("not installed: %s; once what is said above is put right: latem setup apply %s%s",
		strings.Join(names, ", "), strings.Join(names, " "), configDirFlag())
}
