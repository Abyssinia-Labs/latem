package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/broker/remote"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/selfupdate"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// setAgentKey rewrites one line of [agent] in the config.toml on disk.
func setAgentKey(cfg *config.Config, key, value string) error {
	body, err := os.ReadFile(cfg.Paths.File)
	if err != nil {
		return err
	}
	var kept []string
	for _, l := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(l, key+" ") {
			kept = append(kept, l)
		}
	}
	text := strings.Replace(strings.Join(kept, "\n"), "[agent]\n", fmt.Sprintf("[agent]\n%s = %s\n", key, value), 1)
	return os.WriteFile(cfg.Paths.File, []byte(text), 0o600)
}

// onDisk is an update fixture whose config is a file, as a person's is.
func onDisk(t *testing.T, lines string, mutate func(*Options)) *updateFixture {
	t.Helper()
	cfg := newConfigDir(t, configOptions{agent: lines})
	f := newUpdateFixture(t, false)
	opts := f.a.opts
	opts.Config = cfg
	opts.Logger = testLogger(t)
	opts.SetAutoUpdate = func(on bool) error { return setAgentKey(cfg, "auto_update", fmt.Sprint(on)) }
	if mutate != nil {
		mutate(&opts)
	}
	a, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	f.a = a
	return f
}

func (f *updateFixture) once(asked bool) (soon bool) {
	return f.a.updateOnce(context.Background(), f.src, f.target, asked)
}

func (f *updateFixture) status() protocol.SelfUpdateStatus { return *f.a.updatesAdvert() }

func (f *updateFixture) ask(action protocol.SelfUpdateAction) error {
	return f.a.acceptSelfUpdate(context.Background(), protocol.SelfUpdateRequest{ID: "u_1", Action: action})
}

func (f *updateFixture) untouched(t *testing.T) {
	t.Helper()
	if got := f.installed(t); got != "the old binary" {
		t.Errorf("on disk is %q", got)
	}
	if len(f.execed) != 0 {
		t.Error("it re-execed")
	}
	if f.a.paused.Load() {
		t.Error("the machine still takes no jobs")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.target), ".latem.new")); err == nil {
		t.Error("the download was left staged")
	}
}

func (f *updateFixture) says(t *testing.T, state protocol.SelfUpdateState, to string, why protocol.SelfUpdateWhy) {
	t.Helper()
	if s := f.status(); s.State != state || s.To != to || s.Why != why || (state != "") == s.Since.IsZero() {
		t.Errorf("it says %+v; want %q, %q, %q", s, state, to, why)
	}
}

// Another machine goes first, and until it has this one downloads nothing.
func TestUpdates_HeldUntilAnotherMachineHas(t *testing.T) {
	f := onDisk(t, "auto_update = true", nil)
	var answer error
	held := true
	f.a.mayUpdate = func(_ context.Context, version string) (bool, string, error) {
		if version != "v0.4.0" {
			t.Errorf("asked about %q", version)
		}
		return !held, "mini goes first", answer
	}
	if !f.once(false) {
		t.Error("it does not look again soon")
	}
	f.says(t, protocol.SelfUpdateHeld, "v0.4.0", "")
	f.untouched(t)

	// No answer is not a yes either, and says nothing new.
	answer = errors.New("not connected")
	if !f.once(false) {
		t.Error("it does not ask again soon")
	}
	f.says(t, protocol.SelfUpdateHeld, "v0.4.0", "")
	f.untouched(t)
	if _, fetches := f.src.counts(); fetches != 0 {
		t.Errorf("it downloaded %d times", fetches)
	}

	// A person asked for this one: nobody goes before it.
	if f.once(true) {
		t.Error("it looks again soon after installing")
	}
	if got := f.installed(t); got != "the new binary" {
		t.Errorf("on disk is %q", got)
	}
}

func TestUpdates_WhatEachEndSays(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(*updateFixture)
		asked bool
		state protocol.SelfUpdateState
		to    string
		why   protocol.SelfUpdateWhy
	}{
		"no feed, and a person waits": {func(f *updateFixture) { f.src.checkErr = errors.New("offline") }, true, protocol.SelfUpdateFailed, "", protocol.SelfUpdateWhyFeed},
		"no feed, and nobody waits":   {func(f *updateFixture) { f.src.checkErr = errors.New("offline") }, false, "", "", ""},
		"nothing newer":               {func(f *updateFixture) { f.src.checkErr = selfupdate.ErrUpToDate }, true, "", "", ""},
		"half a download":             {func(f *updateFixture) { f.src.fetchErr = errors.New("unexpected EOF") }, false, protocol.SelfUpdateFailed, "v0.4.0", protocol.SelfUpdateWhyDownload},
		"another's signature": {func(f *updateFixture) { f.src.fetchErr = fmt.Errorf("sums: %w", selfupdate.ErrUnsigned) }, true,
			protocol.SelfUpdateRefused, "v0.4.0", ""},
		"a job that takes longer": {func(f *updateFixture) { f.a.noteActive("r_busy", "app"); f.a.updateIdleWait = 50 * time.Millisecond }, false,
			protocol.SelfUpdateLate, "v0.4.0", ""},
		"a config.toml that does not load": {func(f *updateFixture) { _ = os.WriteFile(f.a.cfg.Paths.File, []byte("not toml"), 0o600) }, true,
			protocol.SelfUpdateFailed, "v0.4.0", protocol.SelfUpdateWhyConfig},
	} {
		t.Run(name, func(t *testing.T) {
			f := onDisk(t, "auto_update = true", nil)
			c.set(f)
			f.once(c.asked)
			f.says(t, c.state, c.to, c.why)
			f.untouched(t)
		})
	}
}

// An update that waits for a job can be ended: by stop, and by off if it began
// by itself. Off is no answer to the person who asked for one.
func TestUpdates_EndedWhileItWaits(t *testing.T) {
	for _, c := range []struct {
		asked  bool
		action protocol.SelfUpdateAction
		ends   bool
	}{{false, protocol.SelfUpdateOff, true}, {false, protocol.SelfUpdateStop, true}, {true, protocol.SelfUpdateStop, true}, {true, protocol.SelfUpdateOff, false}} {
		t.Run(fmt.Sprintf("asked %v, %s", c.asked, c.action), func(t *testing.T) {
			f := onDisk(t, "auto_update = true", func(o *Options) { o.UpdateIdleWait = 30 * time.Second })
			f.a.noteActive("r_busy", "app")
			done := make(chan struct{})
			go func() { defer close(done); f.once(c.asked) }()
			waitFor(t, "the update to wait", 10*time.Second, func() bool { return f.status().State == protocol.SelfUpdateWaiting })
			if s := f.status(); s.Runs != 1 || s.To != "v0.4.0" {
				t.Errorf("it waits for %+v", s)
			}
			if err := f.ask(c.action); err != nil {
				t.Fatal(err)
			}
			if !c.ends {
				select {
				case <-done:
					t.Error("it ended")
				case <-time.After(150 * time.Millisecond):
				}
				f.a.forgetActive("r_busy")
				<-done
				if got := f.installed(t); got != "the new binary" {
					t.Errorf("on disk is %q", got)
				}
				return
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("it still waits")
			}
			f.says(t, "", "", "")
			f.untouched(t)
		})
	}
}

// Turned off on disk while it waited: no frame said so, and it still counts.
func TestUpdates_TurnedOffOnTheMachineWhileItWaits(t *testing.T) {
	f := onDisk(t, "auto_update = true", func(o *Options) { o.UpdateIdleWait = 30 * time.Second })
	f.a.noteActive("r_busy", "app")
	done := make(chan struct{})
	go func() { defer close(done); f.once(false) }()
	waitFor(t, "the update to wait", 10*time.Second, func() bool { return f.status().State == protocol.SelfUpdateWaiting })
	if err := setAgentKey(f.a.cfg, "auto_update", "false"); err != nil {
		t.Fatal(err)
	}
	f.a.forgetActive("r_busy")
	<-done
	f.says(t, "", "", "")
	f.untouched(t)
}

func TestUpdates_OnAndOffWriteTheFile(t *testing.T) {
	f := onDisk(t, "", nil)
	if s := f.status(); s.Automatic || !s.Web || s.Installer != protocol.SelfUpdateByLatem {
		t.Errorf("it begins with %+v", s)
	}
	if err := f.ask(protocol.SelfUpdateOn); err != nil {
		t.Fatal(err)
	}
	if !f.status().Automatic || len(f.a.updates.look) != 1 {
		t.Error("on did not turn it on and look")
	}
	// Said again, it is on already, and there is nothing to look for again.
	<-f.a.updates.look
	if err := f.ask(protocol.SelfUpdateOn); err != nil || len(f.a.updates.look) != 0 {
		t.Errorf("on twice: %v, %d", err, len(f.a.updates.look))
	}
	f.a.sayUpdate(protocol.SelfUpdateHeld, "v0.4.0", "")
	if err := f.ask(protocol.SelfUpdateOff); err != nil {
		t.Fatal(err)
	}
	if f.status().Automatic {
		t.Error("off left it on")
	}
	f.says(t, "", "", "") // it waits for no other machine now
}

// Who may not be asked, and what each says.
func TestUpdates_Refusals(t *testing.T) {
	every := []protocol.SelfUpdateAction{protocol.SelfUpdateOn, protocol.SelfUpdateOff, protocol.SelfUpdateNow, protocol.SelfUpdateStop}
	for name, c := range map[string]struct {
		lines   string
		mutate  func(*Options)
		break_  bool
		actions []protocol.SelfUpdateAction
		code    protocol.ErrorCode
	}{
		"kept to the machine": {lines: "web_updates = false", actions: every, code: protocol.ErrUpdateOff},
		"Homebrew's": {mutate: func(o *Options) { o.Homebrew = func() (string, bool) { return "/opt/homebrew/bin/latem", true } },
			actions: every, code: protocol.ErrUpdateUnavailable},
		"built by hand":         {mutate: func(o *Options) { o.Version = "dev" }, actions: every, code: protocol.ErrUpdateUnavailable},
		"a file that is broken": {break_: true, actions: every, code: protocol.ErrUpdateConfig},
		"a file it cannot write": {mutate: func(o *Options) { o.SetAutoUpdate = func(bool) error { return errors.New("read-only") } },
			actions: every[:1], code: protocol.ErrUpdateConfig},
		"a file that says it twice": {mutate: func(o *Options) { o.SetAutoUpdate = func(bool) error { return nil } },
			actions: every[:1], code: protocol.ErrUpdateConfig},
		"nobody to write it": {mutate: func(o *Options) { o.SetAutoUpdate = nil }, actions: every[:1], code: protocol.ErrUpdateConfig},
	} {
		t.Run(name, func(t *testing.T) {
			f := onDisk(t, c.lines, c.mutate)
			if c.break_ {
				if err := os.WriteFile(f.a.cfg.Paths.File, []byte("not toml"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(f.a.cfg.Paths.File)
			for _, action := range c.actions {
				var r *remote.Refusal
				if err := f.ask(action); !errors.As(err, &r) || r.Code != c.code {
					t.Errorf("%s: %v, want %s", action, err, c.code)
				}
			}
			if after, _ := os.ReadFile(f.a.cfg.Paths.File); string(after) != string(before) {
				t.Errorf("config.toml changed to\n%s", after)
			}
			if len(f.a.updates.now)+len(f.a.updates.look) != 0 {
				t.Error("a refused one left something to do")
			}
		})
	}
}

// The loop: off it asks the feed nothing until a person does, on it looks at
// once, and held it asks again sooner than tomorrow.
func TestUpdates_TheLoop(t *testing.T) {
	f := onDisk(t, "", func(o *Options) { o.UpdateInterval, o.UpdateRetry = time.Hour, 20*time.Millisecond })
	// Nothing here may be installed: the loop's target is this test's binary.
	f.src.fetchErr = errors.New("never fetched whole")
	asked := make(chan struct{}, 100)
	f.a.mayUpdate = func(context.Context, string) (bool, string, error) { asked <- struct{}{}; return false, "", nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.a.updateLoop(ctx) }()
	defer func() { cancel(); <-done }()

	time.Sleep(50 * time.Millisecond)
	if checks, _ := f.src.counts(); checks != 0 {
		t.Errorf("off, it checked %d times", checks)
	}
	if err := f.ask(protocol.SelfUpdateNow); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the one a person asked for", 10*time.Second, func() bool { return f.status().State == protocol.SelfUpdateFailed })
	if len(asked) != 0 {
		t.Error("it asked whether it may do what a person asked for")
	}
	if err := f.ask(protocol.SelfUpdateOn); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "it to ask again", 10*time.Second, func() bool { return len(asked) > 2 })
	if s := f.status(); s.State != protocol.SelfUpdateHeld {
		t.Errorf("it says %+v", s)
	}
}

// All of it over a connection, and what the heartbeat then says.
func TestUpdates_OverTheWire(t *testing.T) {
	cp := newControlPlane(t)
	cfg := newConfigDir(t, configOptions{remoteURL: cp.URL()})
	ta := newTestAgent(t, cfg, func(o *Options) {
		o.Version, o.Homebrew = "v0.3.0", notHomebrews
		o.Releases = &fakeReleases{checkErr: selfupdate.ErrUpToDate}
		o.SetAutoUpdate = func(on bool) error { return setAgentKey(cfg, "auto_update", fmt.Sprint(on)) }
	})
	ta.run(t)
	waitFor(t, "the agent to connect", 10*time.Second, func() bool { return ta.remoteBrk.Connected() && cp.Handshakes() > 0 })
	said := func() *protocol.SelfUpdateStatus {
		cp.mu.Lock()
		defer cp.mu.Unlock()
		return cp.lastHealth.SelfUpdate
	}
	waitFor(t, "a heartbeat that says off", 10*time.Second, func() bool { s := said(); return s != nil && !s.Automatic && s.Web })
	cp.push(t, protocol.NewSelfUpdateCommand(protocol.SelfUpdateRequest{ID: "u_on", Action: protocol.SelfUpdateOn, Origin: protocol.Origin{Kind: "manual"}}))
	waitFor(t, "a heartbeat that says on, and that it looked", 10*time.Second, func() bool {
		s := said()
		return s != nil && s.Automatic && !s.CheckedAt.IsZero() && s.State == ""
	})
}
