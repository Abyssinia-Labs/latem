package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// The agent's half of the environments that need a release (A132): the list
// is on disk before a run goes by it, a run that waits ends with its release,
// and what an earlier run may have left running is looked after until its
// runner says that nothing is.

// listTimeout bounds the write of the list, which holds up every run that is
// about to begin.
const listTimeout = 30 * time.Second

// releaseList is what next lists, and which of its keys went by another name
// on GitHub in prev. Without prev, at a start, no run is going that did.
func (a *Agent) releaseList(prev, next *config.Config) store.ReleaseEnvironments {
	e := store.ReleaseEnvironments{GitHub: next.GitHubOf(), Now: a.now()}
	seen := map[string]bool{}
	for _, slug := range e.GitHub {
		if seen[slug] {
			continue
		}
		seen[slug] = true
		for _, name := range next.ReleaseEnvironmentsOf(slug) {
			e.Wanted = append(e.Wanted, store.ReleaseEnvironment{GitHub: slug, Environment: registry.FoldEnvironment(name)})
		}
	}
	if prev != nil {
		was := prev.GitHubOf()
		for key, slug := range e.GitHub {
			if was[key] != slug {
				e.Renamed = append(e.Renamed, key)
			}
		}
	}
	return e
}

// apply makes next the config, with its list on disk first: a list that isn't
// is a promise this machine could not keep after a restart. reloadMu is held.
func (a *Agent) apply(next *config.Config) error {
	record := func() error {
		if a.db != nil {
			ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
			defer cancel()
			if err := a.db.SyncReleaseEnvironments(ctx, a.releaseList(a.current(), next)); err != nil {
				return fmt.Errorf("the config was read, and is not applied: which environments need a release could not be written down: %w", err)
			}
		}
		a.live.Store(next)
		return nil
	}
	if a.orch == nil {
		return record()
	}
	return a.orch.Apply(next, record)
}

func (a *Agent) beatSoon() {
	select {
	case a.beat <- struct{}{}:
	default:
	}
}

// lockedEnvironments is each repository's list as the heartbeat has it, by its
// GitHub name in lower case: the names as a person typed them, with since when
// and whether each is ready. One that can't be read is left out, which claims
// less than is so and never more.
func (a *Agent) lockedEnvironments(ctx context.Context, cfg *config.Config) map[string][]protocol.ReleaseEnvironment {
	if a.db == nil {
		return nil
	}
	states, err := a.db.ReleaseEnvironments(ctx)
	if err != nil {
		a.log.Warn("reading which environments need a release", "err", err)
		return nil
	}
	out := map[string][]protocol.ReleaseEnvironment{}
	for _, slug := range cfg.GitHubOf() {
		if out[slug] != nil {
			continue
		}
		for _, name := range cfg.ReleaseEnvironmentsOf(slug) {
			i := slices.IndexFunc(states, func(s store.ReleaseEnvironmentState) bool {
				return s.GitHub == slug && s.Environment == registry.FoldEnvironment(name)
			})
			if i >= 0 {
				out[slug] = append(out[slug], protocol.ReleaseEnvironment{Name: name, Since: states[i].Since, Ready: states[i].Ready})
			}
		}
	}
	return out
}

func (a *Agent) releasesLoop(ctx context.Context) {
	every(ctx, a.releasesEvery, a.endLateReleases)
}

func (a *Agent) endLateReleases(ctx context.Context) {
	if err := a.orch.EndLateReleases(ctx); err != nil && ctx.Err() == nil {
		a.log.Error("ending runs whose release is over", "err", err)
	}
}

func (a *Agent) cleanupsLoop(ctx context.Context) {
	every(ctx, a.cleanupsEvery, a.lookAfterCleanups)
}

func every(ctx context.Context, d time.Duration, do func(context.Context)) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			do(ctx)
		}
	}
}

// lookAfterCleanups asks the runners of what is open to clear up again, and
// closes what they answer for.
func (a *Agent) lookAfterCleanups(ctx context.Context) {
	open, err := a.db.OpenCleanups(ctx)
	if err != nil || len(open) == 0 {
		if err != nil && ctx.Err() == nil {
			a.log.Error("reading what earlier runs may have left", "err", err)
		}
		return
	}
	live, err := a.liveSet(ctx)
	if err != nil {
		a.log.Error("reading which runs are live", "err", err)
		return
	}
	open = over(open, live)
	reaped, silent := a.askRunners(ctx, live, func(runner string) bool {
		return slices.ContainsFunc(open, func(c store.OpenCleanup) bool { return c.Runner == "" || c.Runner == runner })
	})
	for _, r := range reaped {
		a.log.Warn("cleared up after an earlier run", "kind", r.Kind, "ref", r.Ref, "run_id", r.RunID)
	}
	for runner, reason := range silent {
		a.log.Warn("a runner can't say yet that earlier runs left nothing running", "runner", runner, "err", reason)
	}
	if err := a.closeAnswered(ctx, open, silent); err != nil {
		a.log.Error("closing what earlier runs left", "err", err)
	}
}

// askRunners has the runners that which names remove what runs that aren't
// live left, and reports the ones that did not say that nothing is left.
func (a *Agent) askRunners(ctx context.Context, live func(string) bool, which func(runner string) bool) (all []executor.Reaped, silent map[string]error) {
	silent = map[string]error{}
	for _, r := range a.runners {
		if !which(r.name) {
			continue
		}
		if !r.usable() {
			silent[r.name] = errors.New(r.unavailableReason())
			continue
		}
		reaped, err := r.ex.Reap(ctx, live)
		all = append(all, reaped...)
		if err != nil {
			silent[r.name] = err
		}
	}
	return all, silent
}

// over is open without the runs that are live, which no runner clears up: its
// answer says nothing of them. It is asked before the runners are, since a run
// may end in between.
func over(open []store.OpenCleanup, live func(string) bool) []store.OpenCleanup {
	return slices.DeleteFunc(open, func(c store.OpenCleanup) bool { return live(c.RunID) })
}

// closeAnswered closes each of open whose runner has just answered. One whose
// runner isn't known takes every runner's answer, and one whose runner is gone
// from the config stays for a person.
func (a *Agent) closeAnswered(ctx context.Context, open []store.OpenCleanup, silent map[string]error) error {
	var done []string
	for _, c := range open {
		answered := len(silent) == 0
		if c.Runner != "" {
			_, isSilent := silent[c.Runner]
			answered = !isSilent && slices.ContainsFunc(a.runners, func(r *runnerState) bool { return r.name == c.Runner })
		}
		if answered {
			done = append(done, c.RunID)
		}
	}
	if len(done) == 0 {
		return nil
	}
	n, err := a.db.CloseCleanups(ctx, done)
	if n > 0 {
		a.log.Info("nothing is left of earlier runs", "runs", done)
		a.beatSoon()
	}
	return err
}

// recordCrashed writes down that a run which was in flight as the agent died
// may have left something running. One whose row says that it never began left
// nothing of the repository's.
func (a *Agent) recordCrashed(ctx context.Context, r store.Run) error {
	if r.Setup != nil || (r.Began != nil && !*r.Began) {
		return nil
	}
	return a.db.RecordCleanup(ctx, store.OpenCleanup{
		RunID: r.ID, Repo: r.Repo, GitHub: a.cfg.GitHubOf()[r.Repo], Runner: r.Runner, At: a.now(),
		What: "the agent stopped while it ran",
	})
}
