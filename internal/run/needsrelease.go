package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// The environments of this machine's own list (A132): no job that names one
// deploys without its owner's release, whoever sent it, on whichever ref.
//
// A run is held to the list three times: once its file is read, as its release
// is used, before the first secret, and right before its first step. The last
// two are one step each with a reload ([Orchestrator.Apply]), so once a person
// has put an environment on the list, no job begins by the list before.

// environmentTeardown is the teardown that clears what a run's steps started.
const environmentTeardown = "environment"

// beginTimeout bounds the write that a run has begun, which holds up a reload.
const beginTimeout = 10 * time.Second

// needsRelease refuses a job that has no release and names an environment on
// cfg's list. It goes by the repository's name as the run was let in, and by
// the one its key has in cfg, so that neither naming it anew nor a second key
// is a way past the list.
func (x *execution) needsRelease(cfg *config.Config, environment string) registry.Decision {
	if x.release != nil {
		return registry.Decision{}
	}
	slug, _ := x.githubRepository()
	if !cfg.NeedsRelease(slug, environment) {
		if slug = gitHubName(cfg, x.req.Repo); !cfg.NeedsRelease(slug, environment) {
			return registry.Decision{}
		}
	}
	pin := ""
	if cfg.ReleaseKey.PublicKey == "" {
		pin = ". No passkey is pinned here yet: latem release-key set"
	}
	return registry.Decision{
		State: protocol.StateRejected,
		Code:  protocol.ErrRelease,
		Msg: fmt.Sprintf("%s deploys to %q only with its owner's release on this machine, and this job has none. "+
			"Release it with the passkey in Latem Cloud, or take the environment off the list at this machine's terminal: "+
			"latem repo release-environments %s --off %s%s", slug, environment, slug, shellWord(environment), pin),
	}
}

// shellWord is s as one word of a command that a person copies.
func shellWord(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("_-./", r)
	}) < 0 && s[0] != '-' {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// mayGoOn is the look at the list, the release and the clock that a run gets
// before its first secret and again before its first step. The caller holds
// [Orchestrator.gate] until what it lets through is written down.
func (x *execution) mayGoOn() registry.Decision {
	cfg := x.o.config()
	if x.release == nil {
		return x.needsRelease(cfg, x.resolved.Job.Environment)
	}
	// The key again, and the names: the person may have pinned another
	// passkey since, or given the repository another name.
	signed, _, err := x.checkRelease(cfg)
	switch {
	case err != nil:
		return releaseRefusal(err)
	case signed.ApprovalID != x.release.ApprovalID || signed.Environment != x.resolved.Job.Environment:
		return refuseRelease("it is not the one that was checked; %s", releaseAgain)
	}
	return registry.Decision{}
}

// useRelease is the second look, and the last check of a release: that no
// other run has used it.
func (x *execution) useRelease(ctx context.Context) (outcome, bool) {
	x.o.gate.RLock()
	defer x.o.gate.RUnlock()
	if ctx.Err() != nil {
		return fail(ctx.Err(), protocol.ErrExecutor), false
	}
	if d := x.mayGoOn(); !d.OK() {
		return fromDecision(d), false
	}
	return x.spendRelease(ctx)
}

// begin lets a run's first step start: the third look, and then, before
// anything of the repository's runs, the word on disk that it may have.
func (x *execution) begin(ctx context.Context, label string, budget time.Duration) (outcome, bool) {
	x.o.gate.RLock()
	defer x.o.gate.RUnlock()
	if out, done := x.checkBudget(ctx, label, budget); done {
		return out, false
	}
	if ctx.Err() != nil {
		return outcome{state: protocol.StateCancelled, msg: fmt.Sprintf("run stopped before step %q", label)}, false
	}
	if d := x.mayGoOn(); !d.OK() {
		out := fromDecision(d)
		out.state = protocol.StateFailed // a run that is running can't be rejected any more
		return out, false
	}
	if x.clock != nil && !x.clock.extend(x.deadline) {
		out := x.o.releaseTooLate(x.run)
		out.state = protocol.StateFailed
		return out, false
	}
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), beginTimeout)
	defer cancel()
	if err := x.o.store.Begin(bctx, x.run.ID, x.startedFor()); err != nil {
		// It may be on disk all the same, so a step may not follow and the
		// row's word that one may have is kept.
		return fail(fmt.Errorf("this machine could not write down that the job begins, so it doesn't: %w", err), protocol.ErrExecutor), false
	}
	x.began = true
	return outcome{}, true
}

// startedFor is the run's repository on GitHub as it was let in, or "" when
// its key had none: what this machine's list goes by as long as the run may
// have something running, whatever its key is given to meanwhile.
func (x *execution) startedFor() string {
	if slug, isGitHub := x.githubRepository(); isGitHub {
		return slug
	}
	return ""
}

// releaseEnd is when a run that came with a release is over unless a step of
// it has begun: with the hour that its release says, which nobody has checked
// yet, and at the latest when any release of its age would be.
func releaseEnd(r store.Run) time.Time {
	end := r.CreatedAt.Add(release.Longest)
	if r.Workflow != nil && r.Workflow.Release != nil {
		if e := release.ExpiryOf(*r.Workflow.Release); !e.IsZero() && e.Before(end) {
			return e
		}
	}
	return end
}

// releaseOver is how a run ended whose release ran out before its first step,
// whatever was under way as it did.
func (x *execution) releaseOver(out outcome) outcome {
	if x.clock == nil || x.began || out.ok() || out.code == protocol.ErrRelease ||
		!errors.Is(x.clock.Err(), context.DeadlineExceeded) {
		return out
	}
	over := x.o.releaseTooLate(x.run)
	if x.run.State == protocol.StateRunning {
		over.state = protocol.StateFailed
	}
	if !x.releaseSpent {
		over.msg += "; " + releaseAgain
	}
	return over
}

func (o *Orchestrator) releaseTooLate(r store.Run) outcome {
	const at = "2006-01-02 15:04:05 MST"
	return outcome{
		state: protocol.StateRejected, code: protocol.ErrRelease,
		msg: fmt.Sprintf("its owner's release was good until %s, this machine's clock says it is %s, and no step of the job had begun: "+
			"set the clock, if that is wrong", releaseEnd(r).UTC().Format(at), o.now().UTC().Format(at)),
	}
}

// EndLateReleases ends the runs that wait here with a release whose hour is
// over: a queue is no place to keep one for later (A132). A run that is being
// carried out ends by its own clock.
func (o *Orchestrator) EndLateReleases(ctx context.Context) error {
	waiting, err := o.store.WaitingReleases(ctx)
	if err != nil {
		return fmt.Errorf("run: ending late releases: %w", err)
	}
	var errs []error
	for _, r := range waiting {
		if o.now().Before(releaseEnd(r)) {
			continue
		}
		out := o.releaseTooLate(r)
		out.msg += "; " + releaseAgain
		u := o.terminalUpdate(out, nil)
		// Only from where it was read: it may have been claimed or cancelled.
		switch ended, err := o.store.TransitionFrom(ctx, r.ID, r.State, out.state, u); {
		case err != nil:
			errs = append(errs, fmt.Errorf("run: ending %s: %w", r.ID, err))
		case ended:
			o.reporter.enqueue(r.ID, u)
			o.reporter.forget(r.ID)
		}
	}
	return errors.Join(errs...)
}

// recordLeft writes down that a run that began may have left something
// running, and with an empty what tries again what failed before.
func (x *execution) recordLeft(ctx context.Context, what string) error {
	if x.remains == "" {
		x.remains = what
	}
	if !x.began || x.remains == "" || x.remainsRecorded {
		return nil
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	err := x.o.store.RecordCleanup(sctx, store.OpenCleanup{
		RunID: x.run.ID, Repo: x.req.Repo, GitHub: x.startedFor(), Runner: runnerName(x.runner), What: x.remains, At: x.o.now(),
	})
	if err != nil {
		return fmt.Errorf("what it may have left running could not be written down: %w", err)
	}
	x.remainsRecorded = true
	x.note("this job may have left something running (%s); this machine keeps looking until its runner says that nothing is left", x.remains)
	return nil
}
