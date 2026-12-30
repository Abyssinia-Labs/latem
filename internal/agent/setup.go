package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/broker/remote"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/run"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Tools a control plane asks for by name (A124). The transport has read the
// shape and that the id is new; what follows here is whether this machine
// obeys, which is its config.toml's to say, its list's and its own count's.

const (
	// installLimit is how many installs nobody at the machine asked for may
	// start in installWindow.
	installLimit  = 20
	installWindow = 24 * time.Hour
	// toolRetention is how long an exact version no run used stays on disk.
	toolRetention = 30 * 24 * time.Hour
)

// installToolsNow reads config.toml again: what the agent holds in memory may
// be older than the person who turned it off.
func (a *Agent) installToolsNow() bool {
	return a.opts.InstallTools != nil && a.current().InstallToolsNow()
}

const setupOff = "this machine does not let latem.dev install tools. The person who runs it turns that on at its terminal: latem setup apply install-tools"

// acceptSetup answers a `setup` whose id this machine has not seen. It either
// queues the run on the first native runner, or records it as rejected and
// returns the refusal; the checks are in A124's order and the first that
// fails is the answer.
func (a *Agent) acceptSetup(ctx context.Context, req protocol.SetupRequest) error {
	r := store.Run{
		ID: req.ID, Job: store.SetupJob, State: protocol.StateQueued,
		OriginKind: orString(req.Origin.Kind, "manual"), OriginActor: req.Origin.Actor,
		Setup: &store.SetupRun{Tools: req.Tools, Repo: req.Repo},
	}
	runner, refusal := a.admitSetup(ctx, req)
	if refusal != nil {
		if err := a.db.Create(ctx, r); err != nil {
			return err
		}
		now := a.now()
		if err := a.db.Transition(ctx, r.ID, protocol.StateRejected, protocol.Update{
			State: protocol.StateRejected, ErrorCode: refusal.Code, ErrorMsg: refusal.Msg, FinishedAt: &now,
		}); err != nil {
			return err
		}
		a.log.Info("setup refused", "run_id", req.ID, "code", refusal.Code)
		return refusal
	}
	r.Runner = runner
	if err := a.db.Create(ctx, r); err != nil {
		return err
	}
	if ttl := a.queueTTL(); ttl > 0 {
		if err := a.db.SetExpiry(ctx, r.ID, a.now().Add(ttl)); err != nil {
			return err
		}
	}
	return a.db.Enqueue(ctx, r.ID, 0)
}

func (a *Agent) admitSetup(ctx context.Context, req protocol.SetupRequest) (runner string, _ *remote.Refusal) {
	refuse := func(code protocol.ErrorCode, format string, args ...any) (string, *remote.Refusal) {
		return "", &remote.Refusal{Code: code, Msg: fmt.Sprintf(format, args...)}
	}
	if !a.installToolsNow() {
		return refuse(protocol.ErrSetupOff, setupOff)
	}
	if _, err := tools.ParseAll(req.Tools, system.New(system.Options{}).Host()); err != nil {
		return refuse(protocol.ErrSetupUnknownTool, "%v", err)
	}
	i := slices.IndexFunc(a.cfg.Runners, func(r *config.Runner) bool { return r.Executor == config.ExecutorNative })
	if i < 0 {
		return refuse(protocol.ErrNoRunner, "this machine has no native runner, and the tools are for the jobs of one: a docker runner's have what their image has")
	}
	rows, err := a.db.NonTerminal(ctx)
	if err != nil {
		return refuse(protocol.ErrSetupBusy, "this machine could not read what it is doing: %v", err)
	}
	for _, r := range rows {
		if r.Setup != nil {
			return refuse(protocol.ErrSetupBusy, "this machine is already setting up %s (run %s)", strings.Join(r.Setup.Tools, ", "), r.ID)
		}
	}
	if err := a.installsLeft(ctx); err != nil {
		return refuse(protocol.ErrSetupLimit, "%v", err)
	}
	return a.cfg.Runners[i].Name, nil
}

// installsLeft is an error, saying when the next may start, once
// [installLimit] installs have started in [installWindow].
func (a *Agent) installsLeft(ctx context.Context) error {
	now := a.now()
	started, err := a.db.InstallsSince(ctx, now.Add(-installWindow))
	if err != nil {
		return err // not counted is not allowed
	}
	if len(started) < installLimit {
		return nil
	}
	next := started[len(started)-installLimit].Add(installWindow)
	return fmt.Errorf("%d installs that nobody at this machine asked for have started here in 24 hours, the most latem allows. The next may start at %s",
		len(started), next.UTC().Format("2006-01-02 15:04 MST"))
}

// setupRuns is what the orchestrator needs to carry a setup out.
func (a *Agent) setupRuns() *run.SetupRuns {
	if a.opts.InstallTools == nil {
		return nil
	}
	var probe func(context.Context) system.Toolchains
	if a.opts.ProbeToolchains != nil {
		probe = func(ctx context.Context) system.Toolchains {
			return a.opts.ProbeToolchains(ctx, stepPath(a.current(), os.Getenv("PATH")))
		}
	}
	return &run.SetupRuns{
		Install: a.opts.InstallTools,
		Slot:    a.slots.acquire,
		Allowed: func(context.Context) error {
			if !a.installToolsNow() {
				return errors.New("this machine no longer lets latem.dev install tools: it was turned off")
			}
			return nil
		},
		Start: func(ctx context.Context, runID, tool string) error {
			if err := a.installsLeft(ctx); err != nil {
				return err
			}
			return a.db.RecordInstall(ctx, runID, tool, a.now())
		},
		Probe: probe,
		// The next heartbeat says what is here now.
		Done: a.reprobeToolchains,
	}
}

// toolLock is the install lock if nobody has it: what removes something of
// ~/.latem/tools leaves it alone while anything is being installed.
func (a *Agent) toolLock() (*install.Lock, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lock, err := install.Acquire(ctx, a.cfg.Paths.InstallLock, nil)
	return lock, err == nil
}

// sweepTools removes what an install the last agent died in left unpacked.
func (a *Agent) sweepTools() {
	if lock, ok := a.toolLock(); ok {
		defer lock.Release()
		toolstore.Store{Dir: a.cfg.Paths.Tools}.SweepAll()
	}
}

// maintainTools removes the exact versions no run has used for
// [toolRetention], but for those a person gave a repository.
func (a *Agent) maintainTools() {
	lock, ok := a.toolLock()
	if !ok {
		return
	}
	defer lock.Release()
	var keep []string
	for _, r := range a.current().Repos {
		keep = append(keep, r.Tools...)
	}
	if gone := (toolstore.Store{Dir: a.cfg.Paths.Tools}).Prune(a.now().Add(-toolRetention), keep); len(gone) > 0 {
		a.log.Info("removed exact versions no run has used for 30 days", "tools", gone)
	}
}
