package agent

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/broker/remote"
	"github.com/Abyssinia-Labs/latem/internal/selfupdate"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// What a control plane may say of this agent's updates, and what the agent
// says of them back (A136). It may say on, off, now and stop. Which release
// there is, whether it is newer and whose it is are decided by
// [Agent.updateOnce], which is handed none of this.

// updates is the update that is going on, if one is, and what was asked.
type updates struct {
	// now and look each hold one: an update a person asked for, and a look
	// like the daily one, for a machine that has just been turned on.
	now, look chan struct{}

	mu     sync.Mutex
	status protocol.SelfUpdateStatus // State, To, Since, Why and CheckedAt
	// stop ends the update going on, until it installs something. asked is
	// whether a person asked for that one.
	stop  context.CancelFunc
	asked bool
}

var (
	errNoConfigWriter = errors.New("this agent was given no way to write config.toml")
	errNotWritten     = errors.New("config.toml says otherwise after it was written: the setting is there a second time")
)

func newUpdates() *updates {
	return &updates{now: make(chan struct{}, 1), look: make(chan struct{}, 1)}
}

// begin marks an update as going on. over ends it.
func (u *updates) begin(ctx context.Context, asked bool) (_ context.Context, over func()) {
	ctx, cancel := context.WithCancel(ctx)
	u.mu.Lock()
	u.stop, u.asked = cancel, asked
	u.mu.Unlock()
	return ctx, func() {
		u.mu.Lock()
		u.stop = nil
		u.mu.Unlock()
		cancel()
	}
}

// commit is the last moment an update can be stopped: after it, cancelStop
// finds nothing. It reports false if the update was stopped before.
func (u *updates) commit(ctx context.Context) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.stop = nil
	return ctx.Err() == nil
}

// cancelStop stops the update going on, or with automaticOnly only one nobody
// asked for.
func (u *updates) cancelStop(automaticOnly bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stop != nil && (!automaticOnly || !u.asked) {
		u.stop()
	}
	if !automaticOnly {
		select { // one that has not begun
		case <-u.now:
		default:
		}
	}
}

func (u *updates) checked(at time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status.CheckedAt = at.UTC()
}

// sayUpdate records where an update stands and asks for a heartbeat.
func (a *Agent) sayUpdate(state protocol.SelfUpdateState, to string, why protocol.SelfUpdateWhy) {
	a.updates.mu.Lock()
	s := &a.updates.status
	if s.State != state || s.To != to {
		s.Since = a.now().UTC()
	}
	s.State, s.To, s.Why = state, to, why
	if state == "" {
		s.Since = time.Time{}
	}
	a.updates.mu.Unlock()
	a.beatSoon()
}

// stoppedUpdate is an update that ended because somebody said so, or because
// the agent is stopping. It leaves nothing to say.
func (a *Agent) stoppedUpdate(release string) {
	a.log.Info("self-update: stopped before anything was installed", "release", release)
	a.sayUpdate("", "", "")
}

// installer is who replaces this agent's binary.
func (a *Agent) installer() protocol.SelfUpdateInstaller {
	if _, ok := a.homebrew(); ok {
		return protocol.SelfUpdateByHomebrew
	}
	if _, err := a.releases(); err != nil || !selfupdate.Comparable(a.version) {
		return protocol.SelfUpdateByHand
	}
	return protocol.SelfUpdateByLatem
}

// updatesAdvert is what a heartbeat says of updates.
func (a *Agent) updatesAdvert() *protocol.SelfUpdateStatus {
	a.updates.mu.Lock()
	s := a.updates.status
	a.updates.mu.Unlock()
	s.Installer = a.installer()
	// Neither for a file that does not load: nothing is installed while it
	// does not, and the web cannot change it.
	s.Automatic, s.Web, _ = a.current().UpdatesNow()
	if s.State == protocol.SelfUpdateWaiting {
		s.Runs = a.activeRuns()
	}
	return &s
}

// acceptSelfUpdate does what a `self_update` asks, or returns the refusal.
func (a *Agent) acceptSelfUpdate(_ context.Context, req protocol.SelfUpdateRequest) error {
	refuse := func(code protocol.ErrorCode, msg string, err error) error {
		a.log.Info("self_update refused", "id", req.ID, "action", req.Action, "actor", req.Origin.Actor, "code", code, "err", err)
		return &remote.Refusal{Code: code, Msg: msg}
	}
	automatic, web, err := a.current().UpdatesNow()
	switch {
	case err != nil:
		return refuse(protocol.ErrUpdateConfig, "this machine's config.toml does not load; `latem doctor` there says why", err)
	case !web:
		return refuse(protocol.ErrUpdateOff, "this machine's updates are changed on the machine itself: its config.toml says web_updates = false", nil)
	}
	switch a.installer() {
	case protocol.SelfUpdateByLatem:
	case protocol.SelfUpdateByHomebrew:
		return refuse(protocol.ErrUpdateUnavailable, "Homebrew installed this latem, so Homebrew updates it: brew upgrade latem", nil)
	default:
		return refuse(protocol.ErrUpdateUnavailable, "this latem was built by hand, and cannot update itself", nil)
	}

	a.log.Info("self_update", "id", req.ID, "action", req.Action, "actor", req.Origin.Actor)
	switch req.Action {
	case protocol.SelfUpdateOn, protocol.SelfUpdateOff:
		on := req.Action == protocol.SelfUpdateOn
		if on != automatic {
			if err := a.setAutoUpdate(on); err != nil {
				return refuse(protocol.ErrUpdateConfig, "this machine could not change its config.toml; its log says why", err)
			}
		}
		if on {
			if !automatic {
				ring(a.updates.look)
			}
		} else {
			a.updates.cancelStop(true)
			a.forgetHeld()
		}
	case protocol.SelfUpdateNow:
		ring(a.updates.now)
	case protocol.SelfUpdateStop:
		a.updates.cancelStop(false)
	}
	a.beatSoon()
	return nil
}

// setAutoUpdate writes the setting, and reads it back: a file can hold it in a
// place the writer does not see.
func (a *Agent) setAutoUpdate(on bool) error {
	if a.opts.SetAutoUpdate == nil {
		return errNoConfigWriter
	}
	if err := a.opts.SetAutoUpdate(on); err != nil {
		return err
	}
	now, _, err := a.current().UpdatesNow()
	if err == nil && now != on {
		err = errNotWritten
	}
	return err
}

// forgetHeld clears a wait for another machine, which ends with auto_update.
func (a *Agent) forgetHeld() {
	a.updates.mu.Lock()
	held := a.updates.status.State == protocol.SelfUpdateHeld
	a.updates.mu.Unlock()
	if held {
		a.sayUpdate("", "", "")
	}
}

func ring(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
