package run

import (
	"context"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// SetupRuns is how a run made by a `setup` command is carried out (A124). It
// has a log and a state machine like any run, and nothing else of one: no
// repository, no commit, no secret, no step.
type SetupRuns struct {
	// Install installs the tools, and is the only thing here that starts a
	// process.
	Install install.Func
	// Slot takes the run's turn on its runner. The pool gives it back.
	Slot func(ctx context.Context, runner, runID string) error
	// Allowed is asked before each tool, and Start before each install, which
	// it counts.
	Allowed func(ctx context.Context) error
	Start   func(ctx context.Context, runID, tool string) error
	// Probe is what the machine has at this moment. Nil leaves what the agent
	// last saw.
	Probe func(ctx context.Context) system.Toolchains
	// Done is told when the machine may have changed.
	Done func()
}

func (x *execution) driveSetup(ctx context.Context) Result {
	s, want := x.o.setups, x.run.Setup
	if err := x.openLogs(ctx); err != nil {
		return x.endSetup(ctx, fail(err, protocol.ErrExecutor))
	}
	defer x.closeLogs(ctx)

	if err := x.to(ctx, protocol.StatePreparing, protocol.Update{StartedAt: &x.started}); err != nil {
		return x.raced(err)
	}
	x.note("set up %s", strings.Join(want.Tools, ", "))
	if x.run.OriginActor != "" {
		x.note("latem.dev says %s asked for it", x.run.OriginActor)
	}
	if want.Repo != "" {
		x.note("latem.dev says it is for %s", want.Repo)
	}
	for i := range x.o.runners {
		if x.o.runners[i].Name == x.run.Runner {
			x.runner = &x.o.runners[i]
		}
	}
	switch {
	case s == nil:
		return x.endSetup(ctx, outcome{state: protocol.StateFailed, code: protocol.ErrInstall, msg: "this agent installs no tools"})
	case x.runner == nil:
		return x.endSetup(ctx, outcome{state: protocol.StateFailed, code: protocol.ErrInstall, msg: "the runner " + x.run.Runner + " is not running here"})
	}
	if err := s.Slot(ctx, x.runner.Name, x.run.ID); err != nil {
		return x.endSetup(ctx, fail(err, protocol.ErrExecutor))
	}
	if err := x.to(ctx, protocol.StateRunning, protocol.Update{Runner: x.runner.Name}); err != nil {
		return x.raced(err)
	}
	// As before a job's first step: its row says no less than what it did.
	if err := x.o.store.Begin(ctx, x.run.ID, ""); err != nil {
		return x.endSetup(ctx, fail(err, protocol.ErrExecutor))
	}

	out := x.stream(protocol.StreamStdout)
	results, err := s.Install(ctx, install.Request{
		Tools:   want.Tools,
		Allowed: s.Allowed,
		Start: func(ctx context.Context, tool string) error {
			if err := s.Allowed(ctx); err != nil {
				return err
			}
			if err := x.checkDisk(ctx); err != nil {
				return err
			}
			return s.Start(ctx, x.run.ID, tool)
		},
		// What a setup brought, or could not, is what the next job goes by.
		Ended: func(o install.Outcome) {
			switch o.Result {
			case protocol.ToolInstalled, protocol.ToolPresent:
				x.remember(ctx, o.Name, false)
			case protocol.ToolFailed:
				if ctx.Err() == nil {
					x.remember(ctx, o.Name, true)
				}
			}
		},
		Out:  out.pw,
		Note: x.note,
	})
	out.close()
	s.Done()
	x.toolResults = results
	return x.endSetup(ctx, setupOutcome(results, err))
}

// setupOutcome is succeeded when every tool is here or a person's to finish.
func setupOutcome(results []protocol.ToolResult, err error) outcome {
	var not []string
	for _, r := range results {
		if r.Result == protocol.ToolFailed || r.Result == protocol.ToolNotTried {
			not = append(not, r.Name)
		}
	}
	if err == nil && len(not) == 0 {
		return outcome{state: protocol.StateSucceeded}
	}
	out := outcome{state: protocol.StateFailed, code: protocol.ErrInstall}
	if len(not) > 0 {
		out.msg = "not installed: " + strings.Join(not, ", ") + ". The log says why"
	}
	if err != nil {
		if codeOf(err) == protocol.ErrDisk {
			out.code = protocol.ErrDisk
		}
		out.msg = strings.TrimPrefix(out.msg+". "+err.Error(), ". ")
	}
	return out
}

// endSetup ends the run, by way of collecting when it was running: that is
// the one edge to succeeded.
func (x *execution) endSetup(ctx context.Context, out outcome) Result {
	cancelled, reason, actor := x.h.enterCollecting()
	if cancelled {
		out = cancelOutcome(out, reason, actor)
	}
	if x.toolResults == nil {
		x.toolResults = notTried(x.run.Setup)
	}
	if x.run.State == protocol.StateRunning {
		if err := x.to(ctx, protocol.StateCollecting, protocol.Update{}); err != nil {
			return x.raced(err)
		}
	}
	return x.terminate(ctx, out)
}

// notTried is a setup's results when it ended before its first tool.
func notTried(s *store.SetupRun) []protocol.ToolResult {
	if s == nil {
		return nil
	}
	out := make([]protocol.ToolResult, len(s.Tools))
	for i, name := range s.Tools {
		out[i] = protocol.ToolResult{Name: name, Result: protocol.ToolNotTried}
	}
	return out
}
