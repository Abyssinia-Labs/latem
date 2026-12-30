package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/readiness"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
)

// asked is a machine that a control plane asks for tools: bareMac with a
// Homebrew of the test's own to read, and what the install was told.
type asked struct {
	*fakeMachine
	t      *testing.T
	dir    string
	prefix string // Homebrew's
	d      toolchainDeps

	envs    [][]string
	begun   []string
	log     strings.Builder
	printed bytes.Buffer
	allowed func() error
	start   func(tool string) error
	wait    time.Duration
	// A job's own questions (A128): nil for a setup's.
	held    func(tool string) error
	targets map[string][]string
	told    []string
}

func newAsked(t *testing.T) *asked {
	t.Helper()
	dir, m := bareMac(t, fstest.MapFS{})
	prev := global.configDir
	global.configDir = dir
	t.Cleanup(func() { global.configDir = prev })
	a := &asked{fakeMachine: m, t: t, dir: dir, prefix: t.TempDir(), d: m.deps()}
	fake, look := a.d.install, a.d.lookPath
	a.d.install = func(ctx context.Context, argv, env []string, w io.Writer) error {
		a.envs = append(a.envs, env)
		return fake(ctx, argv, env, w)
	}
	a.d.lookPath = func(name string) (string, error) {
		if name != "brew" {
			return look(name)
		}
		return filepath.Join(a.prefix, "bin", "brew"), nil
	}
	a.d.etc, a.d.home = t.TempDir(), t.TempDir()
	return a
}

// ask asks for tools and returns what came of each as "name result version".
func (a *asked) ask(ctx context.Context, names ...string) ([]string, error) {
	a.t.Helper()
	a.log.Reset()
	before := readConfigFile(a.t, a.dir)
	results, err := unaskedInstaller(a.d)(ctx, install.Request{
		Tools: names,
		Allowed: func(context.Context) error {
			if a.allowed == nil {
				return nil
			}
			return a.allowed()
		},
		Start: func(_ context.Context, tool string) error {
			if a.start != nil {
				if err := a.start(tool); err != nil {
					return err
				}
			}
			a.begun = append(a.begun, tool)
			return nil
		},
		LockWait: a.wait, Out: &a.printed, Targets: a.targets,
		Held: func(_ context.Context, tool string) error {
			a.told = append(a.told, "held "+tool)
			if a.held == nil {
				return nil
			}
			return a.held(tool)
		},
		Begins: func(tool string) { a.told = append(a.told, "begins "+tool) },
		Ended: func(o install.Outcome) {
			a.told = append(a.told, fmt.Sprintf("ended %s %s busy=%v %q %q", o.Name, o.Result, o.Busy, o.Why, o.Todo))
		},
		Note: func(format string, args ...any) { fmt.Fprintf(&a.log, format+"\n", args...) },
	})
	if after := readConfigFile(a.t, a.dir); after != before {
		a.t.Errorf("config.toml changed:\n%s", after)
	}
	var out []string
	for _, r := range results {
		out = append(out, strings.TrimSpace(r.Name+" "+string(r.Result)+" "+r.Version))
	}
	return out, err
}

func (a *asked) want(got []string, err error, want ...string) {
	a.t.Helper()
	if err != nil || !slices.Equal(got, want) {
		a.t.Errorf("results %q (%v), want %q\n%s", got, err, want, a.log.String())
	}
}

// The tools, the commands and the check are `latem setup apply`'s. Nothing is
// written for it, and its installer gets an environment made for it.
func TestUnasked_InstallsByTheSameList(t *testing.T) {
	t.Setenv("LATEM_SECRET_X", "hunter2")
	t.Setenv("ANOTHER_VARIABLE", "hunter2")
	a := newAsked(t)
	got, err := a.ask(t.Context(), "jdk-17", "go")
	a.want(got, err, "go installed 1.27.5", "jdk-17 installed 17.0.15")
	if want := []string{"brew install go", "brew install openjdk@17"}; !slices.Equal(a.installs, want) {
		t.Errorf("ran %q", a.installs)
	}
	if !slices.Equal(a.begun, []string{"go", "jdk-17"}) {
		t.Errorf("leave was asked for %q", a.begun)
	}
	lacks(t, a.log.String(), "$ brew install go", "go: ran brew install go; a job's step finds it, 1.27.5",
		"latem setup apply jdk-17") // the line that puts a keg-only JDK in every job
	for _, env := range a.envs {
		all := strings.Join(env, "\n")
		if strings.Contains(all, "hunter2") {
			t.Errorf("the installer has a variable of the agent's:\n%s", all)
		}
		for _, name := range []string{"HOME=" + a.d.home, "USER=", "PATH=/opt/homebrew/bin:", "LANG=", "NONINTERACTIVE=1", "HOMEBREW_NO_AUTO_UPDATE=1",
			"HOMEBREW_NO_INSTALL_UPGRADE=1", "HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK=1", "HOMEBREW_NO_INSTALL_CLEANUP=1", "HOMEBREW_NO_AUTOREMOVE=1",
			"HOMEBREW_NO_ENV_HINTS=1", "HOMEBREW_NO_SUDO=1", "HOMEBREW_FORBIDDEN_FORMULAE="} {
			if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name) }) {
				t.Errorf("the installer lacks %s", name)
			}
		}
	}

	// Again: they are here, so nothing starts and nothing is counted.
	got, err = a.ask(t.Context(), "go", "jdk-17")
	a.want(got, err, "go present 1.27.5", "jdk-17 present 17.0.15")
	if len(a.installs) != 2 || len(a.begun) != 2 {
		t.Errorf("asked again ran %q for %q", a.installs, a.begun)
	}
}

// What is a person's stays theirs, and what cannot be installed says why.
func TestUnasked_APersonsPartAndFailures(t *testing.T) {
	a := newAsked(t)
	a.notInstalled["docker"], a.docker = true, &readiness.Docker{}
	delete(a.gives, "brew install bun")
	got, err := a.ask(t.Context(), "bun", "xcodegen", "android-sdk", "docker")
	a.want(got, err, "bun failed", "android-sdk failed", "xcodegen installed 2.44.1", "docker yours")
	lacks(t, a.log.String(), "bun: failed: `brew install bun` failed: exit status 1", "latem setup apply docker", "needs JDK 17 first")

	// A name that is no tool is refused as a whole.
	if got, err := a.ask(t.Context(), "xcodegen", "nosuchtool"); err == nil || got != nil {
		t.Errorf("an unknown name: %q, %v", got, err)
	}
	// An engine that is installed and only needs a line in config.toml.
	a.docker = nil
	a.d.docker = func(context.Context, string) readiness.Docker { return readiness.Docker{Found: "unix:///x.sock"} }
	got, err = a.ask(t.Context(), "docker")
	a.want(got, err, "docker yours")
	lacks(t, a.log.String(), "it needs a line in config.toml")
}

// The setting is asked before every tool, and a no ends it there.
func TestUnasked_TurnedOffHalfway(t *testing.T) {
	a := newAsked(t)
	off := errors.New("it was turned off")
	a.allowed = func() error {
		if len(a.installs) > 0 {
			return off
		}
		return nil
	}
	got, err := a.ask(t.Context(), "go", "bun", "xcodegen")
	// In the list's order.
	if !errors.Is(err, off) || len(got) != 3 || len(a.installs) != 1 ||
		strings.Count(strings.Join(got, "\n"), "not_tried") != 2 || !strings.Contains(got[0], "installed") {
		t.Errorf("results %q, %v; ran %q", got, err, a.installs)
	}

	// So does the limit, asked once the tool turns out not to be here.
	b := newAsked(t)
	limit := errors.New("20 have started")
	b.start = func(string) error { return limit }
	b.dirs["bun"] = "/opt/homebrew/bin"
	got, err = b.ask(t.Context(), "bun", "go", "xcodegen")
	if !errors.Is(err, limit) || len(b.installs) != 0 {
		t.Errorf("results %q, %v; ran %q", got, err, b.installs)
	}
	for _, r := range got {
		if r != "bun present 1.4.2" && !strings.HasSuffix(r, "not_tried") {
			t.Errorf("%q: what is here says so, and nothing else is tried", r)
		}
	}
}

// Homebrew's own files win over the environment it is given.
func TestUnasked_ABrewEnvInTheWay(t *testing.T) {
	for name, at := range map[string]func(*asked) string{
		"the machine's": func(a *asked) string { return filepath.Join(a.d.etc, "homebrew") },
		"the prefix's":  func(a *asked) string { return filepath.Join(a.prefix, "etc", "homebrew") },
		"the user's":    func(a *asked) string { return filepath.Join(a.d.home, ".homebrew") },
	} {
		t.Run(name, func(t *testing.T) {
			a := newAsked(t)
			dir := at(a)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "brew.env"), []byte("HOMEBREW_FORBIDDEN_FORMULAE=\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := a.ask(t.Context(), "go")
			a.want(got, err, "go failed")
			lacks(t, a.log.String(), filepath.Join(dir, "brew.env"), "HOMEBREW_FORBIDDEN_FORMULAE")
			if len(a.installs) != 0 || len(a.begun) != 0 {
				t.Errorf("ran %q", a.installs)
			}
		})
	}
}

// keg puts a package in the test's Homebrew.
func (a *asked) keg(name, version string, onRequest bool) {
	a.t.Helper()
	dir := filepath.Join(a.prefix, "Cellar", name, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		a.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "INSTALL_RECEIPT.json"), fmt.Appendf(nil, `{"installed_on_request":%v}`, onRequest), 0o600); err != nil {
		a.t.Fatal(err)
	}
	opt := filepath.Join(a.prefix, "opt")
	_ = os.MkdirAll(opt, 0o755)
	_ = os.Remove(filepath.Join(opt, name))
	if err := os.Symlink(filepath.Join("..", "Cellar", name, version), filepath.Join(opt, name)); err != nil {
		a.t.Fatal(err)
	}
}

// What its owner relies on is on the list Homebrew refuses by, and the
// refusal says what would have moved. A library that did move is named.
func TestUnasked_VersionsThatStay(t *testing.T) {
	a := newAsked(t)
	a.keg("postgresql@17", "17.2", true)
	a.keg("node", "24.8.0", false)
	a.keg("pcre2", "10.45", false)
	refuse := a.d.install
	a.d.install = func(ctx context.Context, argv, env []string, w io.Writer) error {
		if err := refuse(ctx, argv, env, w); err != nil {
			return err
		}
		if slices.Contains(argv, "go") {
			printf(w, "Error: The installation of go has a dependency node\nbut the node formula was forbidden by you in `HOMEBREW_FORBIDDEN_FORMULAE`.\n")
			delete(a.dirs, "go")
			return errors.New("exit status 1")
		}
		a.keg("pcre2", "10.46", false)
		return nil
	}
	got, err := a.ask(t.Context(), "bun", "go")
	slices.Sort(got)
	a.want(got, err, "bun installed 1.4.2", "go failed")
	if env := a.envs[0]; env[len(env)-1] != "HOMEBREW_FORBIDDEN_FORMULAE=node postgresql@17" {
		t.Errorf("protected: %s", env[len(env)-1])
	}
	lacks(t, a.log.String(), "it would have moved node from 24.8.0 to", "brew upgrade node, and ask for go again",
		"Homebrew also moved pcre2 10.45 → 10.46")
}

// After an install every tool a step found is still where it was, at its
// version, or the install failed.
func TestUnasked_ChangedAnotherTool(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*asked)
		says   string
	}{
		"its version":     {func(a *asked) { a.versions["node"] = "26.0.0" }, "node was 24.9.0 at /opt/homebrew/bin/node and is now 26.0.0"},
		"its place":       {func(a *asked) { a.dirs["node"] = "/usr/local/bin" }, "is now 24.9.0 at /usr/local/bin/node"},
		"it runs no more": {func(a *asked) { a.broken["node"] = true }, "node 24.9.0 at /opt/homebrew/bin/node no longer runs"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAsked(t)
			if a.broken == nil {
				a.broken = map[string]bool{}
			}
			a.dirs["node"] = "/opt/homebrew/bin"
			a.then["brew install go"] = func() { c.change(a) }
			got, err := a.ask(t.Context(), "go")
			a.want(got, err, "go failed")
			lacks(t, a.log.String(), "it changed another tool that jobs here use", c.says)
		})
	}
	// Nothing but the tool itself changed: that is what an install is.
	a := newAsked(t)
	a.dirs["node"] = "/opt/homebrew/bin"
	got, err := a.ask(t.Context(), "go")
	a.want(got, err, "go installed 1.27.5")
}

// An exact version goes on disk, on no job's PATH, and at most five of a tool.
func TestUnasked_ExactVersions(t *testing.T) {
	a := newAsked(t)
	a.dirs["go"], a.versions["go"], a.store = "/opt/homebrew/bin", "1.26.3", goRelease(t, "1.26.3")
	got, err := a.ask(t.Context(), "go-1.26.3")
	a.want(got, err, "go-1.26.3 installed 1.26.3")
	at := filepath.Join(a.dir, "tools", "go-1.26.3")
	if _, err := os.Stat(filepath.Join(at, "bin", "go")); err != nil {
		t.Error(err)
	}
	lacks(t, a.log.String(), "a job gets it when its commit asks for it")
	// Asked for again it is used, which keeps it.
	old := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(at, old, old); err != nil {
		t.Fatal(err)
	}
	got, err = a.ask(t.Context(), "go-1.26.3")
	a.want(got, err, "go-1.26.3 present 1.26.3")
	if c, err := tools.Parse("go-1.26.3"); err != nil || time.Since((toolstore.Store{Dir: filepath.Join(a.dir, "tools")}).LastUsed(c)) > time.Hour {
		t.Errorf("not marked as used: %v", err)
	}
	if !slices.Equal(a.begun, []string{"go-1.26.3"}) {
		t.Errorf("counted %q", a.begun)
	}

	for i := range maxExactVersions - 1 {
		bin := filepath.Join(a.dir, "tools", "go-1.25."+strconv.Itoa(i), "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "go"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got, err = a.ask(t.Context(), "go-1.27.1")
	a.want(got, err, "go-1.27.1 failed")
	lacks(t, a.log.String(), "5 exact versions of Go is the most", "latem setup apply go-1.27.1 installs it all the same")
	if len(a.begun) != 1 {
		t.Errorf("a sixth was started: %q", a.begun)
	}
}

// A line is an exact version its maker chose (A127): it counts as one of the
// five, and asking again moves it only when there is a newer one and room.
func TestUnasked_ALine(t *testing.T) {
	a := newAsked(t)
	a.dirs["go"], a.versions["go"], a.store = "/opt/homebrew/bin", "1.26.3", goRelease(t, "1.26.3")
	got, err := a.ask(t.Context(), "go-1.26")
	a.want(got, err, "go-1.26 installed 1.26.3")
	got, err = a.ask(t.Context(), "go-1.26")
	a.want(got, err, "go-1.26 present 1.26.3")
	if !slices.Equal(a.begun, []string{"go-1.26"}) {
		t.Errorf("counted %q", a.begun)
	}

	for i := range maxExactVersions - 1 {
		bin := filepath.Join(a.dir, "tools", "go-1.25."+strconv.Itoa(i), "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "go"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	a.versions["go"], a.store = "1.26.4", goRelease(t, "1.26.4")
	got, err = a.ask(t.Context(), "go-1.26")
	a.want(got, err, "go-1.26 failed")
	lacks(t, a.log.String(), "5 exact versions of Go is the most")
	if name, err := os.Readlink(filepath.Join(a.dir, "tools", "go-1.26")); err != nil || name != "go-1.26.3" {
		t.Errorf("the line names %q now (%v)", name, err)
	}
	// With room again, it moves.
	if err := os.RemoveAll(filepath.Join(a.dir, "tools", "go-1.25.0")); err != nil {
		t.Fatal(err)
	}
	got, err = a.ask(t.Context(), "go-1.26")
	a.want(got, err, "go-1.26 installed 1.26.4")
}

// Another install on this machine is waited for, and what it brought is not
// installed again.
func TestUnasked_WaitsForAnotherInstall(t *testing.T) {
	a := newAsked(t)
	path := config.DerivePaths(a.dir).InstallLock
	held, err := install.Acquire(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		held.Release()
	}()
	first := a.d.lookPath
	a.d.lookPath = func(name string) (string, error) { return first(name) }
	got, err := a.ask(t.Context(), "go")
	a.want(got, err, "go installed 1.27.5")
	lacks(t, a.log.String(), "waiting for another install on this machine to finish")

	// One that does not end in the time given: nothing was tried.
	if held, err = install.Acquire(t.Context(), path, nil); err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	a.wait = 50 * time.Millisecond
	got, err = a.ask(t.Context(), "bun")
	a.want(got, err, "bun not_tried")
	if len(a.installs) != 1 {
		t.Errorf("ran %q", a.installs)
	}
}

// Whoever wants a tool for a job looks once more with the lock held, and is
// told of each tool before and after it (A128).
func TestUnasked_AsksOnceTheLockIsHeld(t *testing.T) {
	a := newAsked(t)
	path := config.DerivePaths(a.dir).InstallLock
	a.held = func(tool string) error {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if l, err := install.Acquire(ctx, path, nil); err == nil {
			l.Release()
			t.Errorf("asked about %s without the lock", tool)
		}
		return map[string]error{"bun": errors.New("it failed an hour ago"), "node": install.ErrHere}[tool]
	}
	got, err := a.ask(t.Context(), "go", "bun", "node", "xcodegen")
	a.want(got, err, "node present", "bun not_tried", "go installed 1.27.5", "xcodegen installed 2.44.1")
	if len(a.installs) != 2 || slices.Contains(a.begun, "bun") || slices.Contains(a.begun, "node") {
		t.Errorf("started %q and ran %q", a.begun, a.installs)
	}
	for _, want := range []string{`ended bun not_tried busy=false "it failed an hour ago" []`, `ended node present busy=false "" []`, `ended go installed busy=false "" []`} {
		if !slices.Contains(a.told, want) {
			t.Errorf("told %q, not %q", a.told, want)
		}
	}
	for _, tool := range []string{"go", "bun", "node", "xcodegen"} {
		i := slices.Index(a.told, "begins "+tool)
		if i < 0 || i+1 >= len(a.told) || a.told[i+1] != "held "+tool || !strings.HasPrefix(a.told[i+2], "ended "+tool) {
			t.Errorf("%s: told %q", tool, a.told)
		}
	}

	// An exact version is asked about the same way.
	a = newAsked(t)
	a.held = func(string) error { return errors.New("no") }
	got, err = a.ask(t.Context(), "go-1.26.3")
	a.want(got, err, "go-1.26.3 not_tried")

	// An install that never ends is said as one that is busy.
	a = newAsked(t)
	lock, err := install.Acquire(t.Context(), config.DerivePaths(a.dir).InstallLock, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	a.wait = 50 * time.Millisecond
	got, err = a.ask(t.Context(), "go")
	a.want(got, err, "go not_tried")
	if len(a.told) != 2 || !strings.HasPrefix(a.told[1], "ended go not_tried busy=true") {
		t.Errorf("told %q", a.told)
	}
}

// Stopping it stops the installer and all it started, and says so tool by
// tool. The install is a real process here.
func TestUnasked_Cancelled(t *testing.T) {
	a := newAsked(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	bin := filepath.Join(a.prefix, "bin", "brew")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nsleep 300 &\necho $! > '" + pidFile + "'\nwait\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	a.d.install = realToolchainDeps().install
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	child := make(chan int, 1)
	go func() {
		defer cancel()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			b, _ := os.ReadFile(pidFile) //nolint:gosec // the test's own file
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				child <- pid
				return
			}
		}
		child <- 0
	}()
	got, err := a.ask(ctx, "go", "xcodegen")
	if !errors.Is(err, context.Canceled) || !slices.Equal(got, []string{"go failed", "xcodegen not_tried"}) {
		t.Errorf("results %q, %v\n%s", got, err, a.log.String())
	}
	pid := <-child
	if pid == 0 {
		t.Fatal("the installer's child never ran")
	}
	for end := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the installer's child is still running")
		}
	}
}

// Every command an unasked install can come to run, for every tool of the
// list on each system: one of the list's own argvs, to a package manager, with
// nothing of the request in it but a version its rule took.
func TestUnasked_EveryArgvIsTheLists(t *testing.T) {
	word := regexp.MustCompile(`^(--cask|--no-document|[a-z][a-z0-9+.-]*(@[0-9.]+)?|platforms;android-[0-9]+|-downloadPlatform|iOS)$`)
	never := []string{"sudo", "curl", "wget", "sh", "bash", "zsh", "su", "doas", "eval", "--licenses"}
	checked := 0
	for _, host := range []system.Host{{OS: "macOS", Arch: "arm64"}, {OS: "Ubuntu", Arch: "amd64"}} {
		for _, tool := range tools.List() {
			name := tool.Name
			if tool.Version.Example != "" && !slices.Contains(tools.Names(), name) {
				name += "-" + tool.Version.Example
			}
			c, err := tools.Parse(name)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			fix, _ := split(c, host)
			for _, argv := range fix {
				checked++
				if slices.Contains(never, argv[0]) {
					t.Errorf("%s runs %q", name, argv)
				}
				for _, arg := range argv[1:] {
					if slices.Contains(never, arg) || !word.MatchString(arg) {
						t.Errorf("%s runs %q: %q is no package or option of the list", name, argv, arg)
					}
				}
			}
		}
	}
	if checked < 8 {
		t.Fatalf("looked at %d commands; the list has more", checked)
	}
}

// ---------------------------------------------------------------------------
// the setting

const installToolsAsked = "Write this to config.toml? [y/N]"

func TestInstallTools_OnlyAPersonTurnsItOn(t *testing.T) {
	dir, _ := bareMac(t, fstest.MapFS{})
	before := readConfigFile(t, dir)

	// Not a terminal: refused, with the line for the person, and exit 4.
	_, stderr, err := applyIn(t, dir, "install-tools")
	if exitCode(err) != ExitNoTerminal || readConfigFile(t, dir) != before {
		t.Fatalf("exit %d (%v), or it wrote", exitCode(err), err)
	}
	lacks(t, stderr, "only a person at a terminal", "latem setup apply install-tools")

	// It goes alone, and is not a kind's or a flag's.
	for _, args := range [][]string{{"install-tools", "go"}, {"install-tools", "--kind", "node"}, {"install-tools", "--json"}, {"go", "--off"}, {"--off"}} {
		if _, _, err := applyIn(t, dir, args...); exitCode(err) != ExitUsage {
			t.Errorf("%q: exit %d (%v), want usage", args, exitCode(err), err)
		}
	}

	// At a terminal: Enter is no, and so is what was typed before the question.
	for name, s := range map[string]terminalSession{
		"enter":      {prompt: installToolsAsked, answer: ""},
		"n":          {prompt: installToolsAsked, answer: "n"},
		"type-ahead": {typeAhead: "y", prompt: installToolsAsked, answer: ""},
	} {
		screen, _, err := atTerminal(t, s, "setup", "apply", "install-tools", "--config-dir", dir)
		if exitCode(err) != ExitFailure || readConfigFile(t, dir) != before {
			t.Errorf("%s: exit %d (%v), or it wrote", name, exitCode(err), err)
		}
		lacks(t, screen, "May latem.dev install tools on this machine?", "at most 20 a day", "never runs sudo", "[agent] install_tools = true")
	}

	if _, stderr, err := atTerminal(t, terminalSession{prompt: installToolsAsked, answer: "y"}, "setup", "apply", "install-tools", "--config-dir", dir); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	cfg := loadConfigIn(t, dir)
	if !cfg.Agent.InstallTools {
		t.Fatalf("yes left it off:\n%s", readConfigFile(t, dir))
	}
	// Asked again it asks nobody.
	if _, stderr, err := applyIn(t, dir, "install-tools"); err != nil || !strings.Contains(stderr, "on already") {
		t.Errorf("again: %v\n%s", err, stderr)
	}

	// Off needs no terminal, and takes the line out: an older latem refuses it.
	_, stderr, err = applyIn(t, dir, "install-tools", "--off")
	if err != nil || strings.Contains(readConfigFile(t, dir), "install_tools") || loadConfigIn(t, dir).Agent.InstallTools {
		t.Fatalf("--off: %v\n%s\n%s", err, stderr, readConfigFile(t, dir))
	}
	if _, stderr, err := applyIn(t, dir, "install-tools", "--off"); err != nil || !strings.Contains(stderr, "off already") {
		t.Errorf("--off twice: %v\n%s", err, stderr)
	}
}

// Nothing but the person's yes turns it on.
func TestInstallTools_NothingElseTurnsItOn(t *testing.T) {
	dir, _ := bareMac(t, fstest.MapFS{})
	for _, args := range [][]string{{"go"}, {"--kind", "node"}, {"jdk-17", "xcodegen"}, {"docker"}} {
		_, _, _ = applyIn(t, dir, args...)
		if strings.Contains(readConfigFile(t, dir), "install_tools") {
			t.Fatalf("latem setup apply %q wrote it", args)
		}
	}
	for _, tool := range mcpTools() {
		if strings.Contains(strings.ToLower(tool.name), "install") {
			t.Errorf("latem mcp has a tool %s", tool.name)
		}
	}
}

// Another machine's yes is not this one's.
func TestInstallTools_LikeLeavesItOut(t *testing.T) {
	fakeSetup(t, true)
	fakeStores(t, false)
	noAgentRunning(t)
	dir := filepath.Join(privateTempDir(t), "fresh")
	like := filepath.Join(t.TempDir(), "studio.toml")
	if err := os.WriteFile(like, []byte("[agent]\ninstall_tools = true\n\n[actions]\nrequire_pinned = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := latemIn(t, dir, "", "setup", "--no-register", "--no-service", "--like", like)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lacks(t, out, "[agent] install_tools: left out", "latem setup apply install-tools")
	if strings.Contains(readConfigFile(t, dir), "install_tools") {
		t.Error("--like copied install_tools")
	}
}

// The first setup asks once, and off a terminal says how instead.
func TestInstallTools_TheFirstSetupAsks(t *testing.T) {
	rec := fakeSetup(t, true)
	rec.goos = "darwin" // for a native runner, whatever this test runs on
	fakeStores(t, false)
	noAgentRunning(t)
	fakeRepoFiles(t, fstest.MapFS{})
	fakeLsRemote(t, readable("main"))
	args := func(dir string) []string {
		return []string{"setup", "--plain", "--no-register", "--no-service", "--repo", "me/app", "--config-dir", dir}
	}
	prev := global.configDir
	t.Cleanup(func() { global.configDir = prev })
	for answer, want := range map[string]bool{"y": true, "": false} {
		dir := filepath.Join(privateTempDir(t), "fresh")
		screen, stderr, err := atTerminal(t, terminalSession{prompt: installToolsAsked, answer: answer}, args(dir)...)
		if err != nil {
			t.Fatalf("%v\n%s\n%s", err, screen, stderr)
		}
		if got := loadConfigIn(t, dir).Agent.InstallTools; got != want {
			t.Errorf("answered %q: install_tools = %v", answer, got)
		}
		if n := strings.Count(screen, "May latem.dev install tools"); n != 1 {
			t.Errorf("asked %d times", n)
		}
		// Not a second time.
		screen, stderr, err = atTerminal(t, terminalSession{}, "setup", "--plain", "--no-register", "--no-service", "--config-dir", dir)
		if err != nil || strings.Contains(screen, "May latem.dev install tools") {
			t.Errorf("setup run again: %v\n%s\n%s", err, screen, stderr)
		}
	}

	dir := filepath.Join(privateTempDir(t), "fresh")
	out, err := latemIn(t, dir, "", "setup", "--no-register", "--no-service")
	if err != nil {
		t.Fatal(err)
	}
	lacks(t, out, "A person at a terminal can allow it: latem setup apply install-tools")
	if loadConfigIn(t, dir).Agent.InstallTools {
		t.Error("on without a person")
	}

	// With docker runners alone the yes would allow nothing, so setup says
	// so and asks nobody. A person who goes and turns it on is told too.
	rec.goos = "linux"
	dir = filepath.Join(privateTempDir(t), "fresh")
	screen, stderr, err := atTerminal(t, terminalSession{}, args(dir)...)
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, screen, stderr)
	}
	lacks(t, screen, "latem.dev cannot install tools here: that takes a native runner")
	if strings.Contains(screen, "May latem.dev install tools") || loadConfigIn(t, dir).Agent.InstallTools {
		t.Errorf("asked, or turned on, with no native runner:\n%s", screen)
	}
	screen, stderr, err = atTerminal(t, terminalSession{prompt: installToolsAsked, answer: "y"}, "setup", "apply", "install-tools", "--config-dir", dir)
	if err != nil || !loadConfigIn(t, dir).Agent.InstallTools {
		t.Fatalf("%v\n%s\n%s", err, screen, stderr)
	}
	lacks(t, screen, "This machine has no native runner")
}
