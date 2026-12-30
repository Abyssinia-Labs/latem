package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// fakeInstaller installs by writing down what it was asked, as internal/
// install's contract says: Allowed before each tool and Start before each
// install. When hold is set each tool waits for it.
type fakeInstaller struct {
	mu   sync.Mutex
	ran  []string
	hold chan struct{}
	fail map[string]bool
}

func (f *fakeInstaller) install(ctx context.Context, r install.Request) ([]protocol.ToolResult, error) {
	var (
		out  []protocol.ToolResult
		stop error
	)
	end := func(res protocol.ToolResult) {
		out = append(out, res)
		if r.Ended != nil {
			r.Ended(install.Outcome{ToolResult: res})
		}
	}
	for _, name := range r.Tools {
		if stop == nil {
			stop = r.Allowed(ctx)
		}
		if stop == nil {
			stop = r.Start(ctx, name)
		}
		if stop != nil {
			end(protocol.ToolResult{Name: name, Result: protocol.ToolNotTried})
			continue
		}
		f.mu.Lock()
		f.ran = append(f.ran, name)
		failed := f.fail[name]
		f.mu.Unlock()
		r.Note("installing %s", name)
		_, _ = r.Out.Write([]byte("installer output for " + name + "\n"))
		if f.hold != nil {
			select {
			case <-f.hold:
			case <-ctx.Done():
				stop = ctx.Err()
				end(protocol.ToolResult{Name: name, Result: protocol.ToolFailed})
				continue
			}
		}
		if failed {
			end(protocol.ToolResult{Name: name, Result: protocol.ToolFailed})
			continue
		}
		end(protocol.ToolResult{Name: name, Result: protocol.ToolInstalled, Version: "1.27.5"})
	}
	return out, stop
}

func (f *fakeInstaller) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ran)
}

// setInstallTools writes the setting into the config.toml on disk, as the
// person's command does, and tells the agent nothing.
func setInstallTools(t *testing.T, cfg *config.Config, line string) {
	t.Helper()
	path := filepath.Join(cfg.Paths.Dir, "config.toml")
	body, err := os.ReadFile(path) //nolint:gosec // the test's own config
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, l := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(l, "install_tools") {
			kept = append(kept, l)
		}
	}
	text := strings.Replace(strings.Join(kept, "\n"), "[agent]\n", "[agent]\n"+line+"\n", 1)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

const allowInstalls = "install_tools = true"

// setupAgent is a running agent that lets a control plane install.
func setupAgent(t *testing.T, opts configOptions, mutate func(*Options)) (*testAgent, *controlPlane, *fakeInstaller) {
	t.Helper()
	cp := newControlPlane(t)
	opts.remoteURL, opts.agent = cp.URL(), allowInstalls
	cfg := newConfigDir(t, opts)
	f := &fakeInstaller{}
	ta := newTestAgent(t, cfg, func(o *Options) {
		o.InstallTools = f.install
		if mutate != nil {
			mutate(o)
		}
	})
	ta.run(t)
	waitFor(t, "the agent to connect", 10*time.Second, func() bool { return ta.remoteBrk.Connected() && cp.Handshakes() > 0 })
	return ta, cp, f
}

func setupOf(id string, tools ...string) protocol.Command {
	return protocol.NewSetupCommand(protocol.SetupRequest{ID: id, Tools: tools, Repo: "me/app",
		Origin: protocol.Origin{Kind: "manual", Actor: "Dana", RequestedAt: time.Now()}})
}

func (ta *testAgent) ended(id string) store.Run {
	ta.t.Helper()
	var r store.Run
	waitFor(ta.t, "run "+id+" to end", 20*time.Second, func() bool {
		var err error
		r, err = ta.db.Get(ta.t.Context(), id)
		return err == nil && r.State.IsTerminal()
	})
	return r
}

// last is the last update the control plane was sent for a run.
func (cp *controlPlane) last(t *testing.T, id string) protocol.Update {
	t.Helper()
	var u protocol.Update
	waitFor(t, "the end of "+id+" to be reported", 20*time.Second, func() bool {
		for _, x := range cp.Updates() {
			if x.RunID == id {
				u = x.Update
			}
		}
		return u.State.IsTerminal()
	})
	return u
}

// A setup is a run: queued, with a log, an end, and what came of each tool.
func TestSetup_IsARun(t *testing.T) {
	ta, cp, f := setupAgent(t, configOptions{}, nil)
	cp.push(t, setupOf("s_good", "go", "jdk-17"))
	r := ta.ended("s_good")
	if r.State != protocol.StateSucceeded || r.Job != store.SetupJob || r.Repo != "" || r.Runner != "test" || !slices.Equal(f.names(), []string{"go", "jdk-17"}) {
		t.Errorf("ended %+v, having installed %q", r, f.names())
	}
	u := cp.last(t, "s_good")
	want := []protocol.ToolResult{{Name: "go", Result: protocol.ToolInstalled, Version: "1.27.5"}, {Name: "jdk-17", Result: protocol.ToolInstalled, Version: "1.27.5"}}
	if u.State != protocol.StateSucceeded || !slices.Equal(u.Tools, want) {
		t.Errorf("reported %+v", u)
	}
	log, err := os.ReadFile(filepath.Join(ta.cfg.Paths.Logs, "s_good.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"set up go, jdk-17", "Dana asked for it", "it is for me/app", "installer output for go"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
	// The same id again installs nothing.
	cp.push(t, setupOf("s_good", "go", "jdk-17"))
	cp.push(t, setupOf("s_after", "bun"))
	ta.ended("s_after")
	if !slices.Equal(f.names(), []string{"go", "jdk-17", "bun"}) {
		t.Errorf("installed %q", f.names())
	}
}

// The setting is what config.toml says now, and not what the agent read.
func TestSetup_OffOnDiskIsOff(t *testing.T) {
	ta, cp, f := setupAgent(t, configOptions{}, nil)
	if !ta.current().Agent.InstallTools {
		t.Fatal("it is not on in memory, and this test would show nothing")
	}
	for i, line := range []string{"install_tools = false", "", "install_tools = \"yes\"", "install_tools = true\ninstall_tools_too = 1"} {
		setInstallTools(t, ta.cfg, line)
		id := fmt.Sprintf("s_off_%d", i)
		cp.push(t, setupOf(id, "go"))
		r := ta.ended(id)
		if r.State != protocol.StateRejected || r.ErrorCode != protocol.ErrSetupOff || !strings.Contains(r.ErrorMsg, "latem setup apply install-tools") {
			t.Errorf("%q: %s %s: %s", line, r.State, r.ErrorCode, r.ErrorMsg)
		}
	}
	if len(f.names()) != 0 {
		t.Errorf("installed %q", f.names())
	}
	for i := range 4 { // each is reported within a second or so of its refusal
		if u := cp.last(t, fmt.Sprintf("s_off_%d", i)); u.State != protocol.StateRejected || u.ErrorCode != protocol.ErrSetupOff || len(u.Tools) != 0 {
			t.Errorf("reported %+v", u)
		}
	}
	// And on again is on, with no reload.
	setInstallTools(t, ta.cfg, allowInstalls)
	cp.push(t, setupOf("s_on", "go"))
	if r := ta.ended("s_on"); r.State != protocol.StateSucceeded {
		t.Errorf("on again: %s %s", r.State, r.ErrorMsg)
	}
}

// Turned off while it runs, the next tool does not start.
func TestSetup_TurnedOffWhileItRuns(t *testing.T) {
	ta, cp, f := setupAgent(t, configOptions{}, nil)
	f.hold = make(chan struct{})
	cp.push(t, setupOf("s_half", "go", "bun"))
	waitFor(t, "the first tool to start", 10*time.Second, func() bool { return len(f.names()) == 1 })
	setInstallTools(t, ta.cfg, "")
	close(f.hold)
	r := ta.ended("s_half")
	if r.State != protocol.StateFailed || r.ErrorCode != protocol.ErrInstall || !strings.Contains(r.ErrorMsg, "turned off") || len(f.names()) != 1 {
		t.Errorf("ended %s %s: %s, having started %q", r.State, r.ErrorCode, r.ErrorMsg, f.names())
	}
	if u := cp.last(t, "s_half"); len(u.Tools) != 2 || u.Tools[0].Result != protocol.ToolInstalled || u.Tools[1].Result != protocol.ToolNotTried {
		t.Errorf("reported %+v", u.Tools)
	}
}

// The checks in A124's order, and one setup at a time.
func TestSetup_Refusals(t *testing.T) {
	ta, cp, f := setupAgent(t, configOptions{}, nil)
	f.hold = make(chan struct{})
	refused := func(id string, code protocol.ErrorCode, says string, tools ...string) {
		t.Helper()
		cp.push(t, setupOf(id, tools...))
		if r := ta.ended(id); r.State != protocol.StateRejected || r.ErrorCode != code || !strings.Contains(r.ErrorMsg, says) {
			t.Errorf("%s: %s %s: %s, want %s", id, r.State, r.ErrorCode, r.ErrorMsg, code)
		}
	}
	refused("s_unknown", protocol.ErrSetupUnknownTool, "nosuchtool", "go", "nosuchtool")

	cp.push(t, setupOf("s_long", "go", "bun"))
	waitFor(t, "it to start", 10*time.Second, func() bool { return len(f.names()) == 1 })
	refused("s_second", protocol.ErrSetupBusy, "s_long", "node")
	// An unknown name is said before that another runs.
	refused("s_both", protocol.ErrSetupUnknownTool, "nosuchtool", "nosuchtool")
	if len(f.names()) != 1 {
		t.Errorf("a refused setup installed something: %q", f.names())
	}

	// Cancelled in the middle: the one it was on failed, the rest untried.
	cp.push(t, protocol.NewCancelCommand(protocol.CancelRequest{ID: "s_long", Reason: "never mind"}))
	if r := ta.ended("s_long"); r.State != protocol.StateCancelled {
		t.Errorf("cancelled: %s %s", r.State, r.ErrorMsg)
	}
	u := cp.last(t, "s_long")
	if len(u.Tools) != 2 || u.Tools[0].Result != protocol.ToolFailed || u.Tools[1].Result != protocol.ToolNotTried {
		t.Errorf("reported %+v", u.Tools)
	}
	// Then there is room again.
	close(f.hold)
	cp.push(t, setupOf("s_next", "node"))
	if r := ta.ended("s_next"); r.State != protocol.StateSucceeded {
		t.Errorf("after it: %s %s", r.State, r.ErrorMsg)
	}
}

// The tools are for a native runner's jobs.
func TestSetup_NoNativeRunner(t *testing.T) {
	ta, cp, f := setupAgent(t, configOptions{runners: `
[[runner]]
name        = "linux"
executor    = "docker"
labels      = ["linux"]
concurrency = 1

  [runner.docker]
  min_free_gb = 0.001
`}, nil)
	cp.push(t, setupOf("s_docker", "go"))
	if r := ta.ended("s_docker"); r.ErrorCode != protocol.ErrNoRunner || len(f.names()) != 0 {
		t.Errorf("%s %s: %s", r.State, r.ErrorCode, r.ErrorMsg)
	}
}

// Twenty installs in a day, counted on disk: an agent that restarts, or a
// machine that does, has not forgotten.
func TestSetup_TwentyADay(t *testing.T) {
	cp := newControlPlane(t)
	cfg := newConfigDir(t, configOptions{remoteURL: cp.URL(), agent: allowInstalls})

	// What the last agent left: 18 today, and more from the day before.
	db := openStore(t, cfg)
	now := time.Now()
	for i := range 30 {
		at := now.Add(-time.Duration(i) * time.Minute)
		if i >= 18 {
			at = now.Add(-25 * time.Hour)
		}
		if err := db.RecordInstall(t.Context(), "s_before", "go", at); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	f := &fakeInstaller{}
	ta := newTestAgent(t, cfg, func(o *Options) { o.InstallTools = f.install })
	ta.run(t)
	waitFor(t, "the agent to connect", 10*time.Second, func() bool { return ta.remoteBrk.Connected() && cp.Handshakes() > 0 })

	// The 19th and the 20th start, and the 21st does not.
	cp.push(t, setupOf("s_three", "go", "bun", "node"))
	r := ta.ended("s_three")
	if r.State != protocol.StateFailed || r.ErrorCode != protocol.ErrInstall || !strings.Contains(r.ErrorMsg, "in 24 hours") || len(f.names()) != 2 {
		t.Errorf("ended %s %s: %s, having installed %q", r.State, r.ErrorCode, r.ErrorMsg, f.names())
	}
	cp.push(t, setupOf("s_more", "ruby"))
	r = ta.ended("s_more")
	if r.State != protocol.StateRejected || r.ErrorCode != protocol.ErrSetupLimit || !strings.Contains(r.ErrorMsg, "The next may start at") {
		t.Errorf("the next: %s %s: %s", r.State, r.ErrorCode, r.ErrorMsg)
	}
	if len(f.names()) != 2 {
		t.Errorf("installed %q", f.names())
	}
}

// A heartbeat says what the setting is, read from disk each time.
func TestSetup_HeartbeatSaysTheSetting(t *testing.T) {
	ta, cp, _ := setupAgent(t, configOptions{}, nil)
	says := func(want bool) {
		t.Helper()
		waitFor(t, fmt.Sprintf("a heartbeat with install_tools %v", want), 10*time.Second, func() bool {
			cp.mu.Lock()
			defer cp.mu.Unlock()
			return cp.lastHealth.InstallTools != nil && *cp.lastHealth.InstallTools == want
		})
	}
	says(true)
	setInstallTools(t, ta.cfg, "")
	says(false)
}

// An agent that stopped in the middle does not install it again.
func TestSetup_InterruptedIsNotRepeated(t *testing.T) {
	cp := newControlPlane(t)
	cfg := newConfigDir(t, configOptions{remoteURL: cp.URL(), agent: allowInstalls})
	db := openStore(t, cfg)
	if err := db.Create(t.Context(), store.Run{ID: "s_died", Job: store.SetupJob, State: protocol.StateQueued, OriginKind: "manual",
		Runner: "test", Setup: &store.SetupRun{Tools: []string{"go"}}}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []protocol.RunState{protocol.StateClaimed, protocol.StatePreparing, protocol.StateRunning} {
		if err := db.Transition(t.Context(), "s_died", s, protocol.Update{State: s}); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	f := &fakeInstaller{}
	ta := newTestAgent(t, cfg, func(o *Options) { o.InstallTools = f.install })
	ta.run(t)
	if r := ta.ended("s_died"); r.State != protocol.StateInterrupted || len(f.names()) != 0 {
		t.Errorf("ended %s, having installed %q", r.State, f.names())
	}
}

// What a setup could not install no job tries for a day, and what it did
// install ends that (A128).
func TestSetup_IsWhatTheNextJobGoesBy(t *testing.T) {
	ta, cp, f := setupAgent(t, configOptions{}, nil)
	f.mu.Lock()
	f.fail = map[string]bool{"go": true}
	f.mu.Unlock()
	cp.push(t, setupOf("s_one", "go"))
	ta.ended("s_one")
	if got, failed, err := ta.db.InstallFailed(t.Context(), "go"); err != nil || !failed || got.RunID != "s_one" {
		t.Errorf("after a failure: %+v %v %v", got, failed, err)
	}
	f.mu.Lock()
	f.fail = nil
	f.mu.Unlock()
	cp.push(t, setupOf("s_two", "go"))
	ta.ended("s_two")
	if _, failed, err := ta.db.InstallFailed(t.Context(), "go"); err != nil || failed {
		t.Errorf("after it was installed: %v %v", failed, err)
	}
}
