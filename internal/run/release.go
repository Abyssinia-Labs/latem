package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// A job on a ref in release_refs (A129): a fix's branch, which an agent wrote.
//
// Such a ref may run and is not trusted. Without its owner's release a job of
// it gets what a pull request's gets and less ([execution.holdReleaseRef]).
// With one it is exactly the job that the owner's passkey signed, or nothing:
// each check below refuses the run, and none falls back to holding it.

// releaseAgain is what the owner does about a release that did not work, or
// that a run used.
const releaseAgain = "to deploy this commit, start the job again and release that one"

// refuseRelease ends a run whose release may not be used.
func refuseRelease(format string, args ...any) registry.Decision {
	return registry.Decision{
		State: protocol.StateRejected,
		Code:  protocol.ErrRelease,
		Msg:   fmt.Sprintf("this job came with a release and may not run by it: "+format, args...),
	}
}

// openRelease is the first four checks of a release (A129), at gate 8, once
// this machine knows the ref and the commit it would build. It decides too
// whether the ref is one of release_refs at all.
//
// It looks at every release, on every ref (A132): a job that came with one is
// the job its owner signed, or nothing.
func (x *execution) openRelease(policy registry.RepoPolicy) registry.Decision {
	x.releaseRef = policy.OnlyReleases(x.refNormalized)
	if x.req.Release == nil {
		return registry.Decision{}
	}
	signed, fingerprint, err := x.checkRelease(x.o.config())
	if err != nil {
		return releaseRefusal(err)
	}

	x.release = signed
	x.req.Event = signedEvent(signed)
	x.req.Origin.Actor = ""
	x.note("released by its owner's passkey %s (release %s)", fingerprint, signed.ApprovalID)
	return registry.Decision{}
}

// howTo is why no release at all works on this machine, with what mends it:
// another release would not.
type howTo struct{ error }

func releaseRefusal(err error) registry.Decision {
	var h howTo
	if errors.As(err, &h) {
		return refuseRelease("%v", err)
	}
	return refuseRelease("%v; %s", err, releaseAgain)
}

// checkRelease is whether, by cfg and at this moment, the run's release is one
// the owner's passkey signed, is not too old, and is for this very run.
func (x *execution) checkRelease(cfg *config.Config) (*release.Intent, string, error) {
	key, err := cfg.ReleaseKey.Key()
	if err != nil {
		return nil, "", howTo{fmt.Errorf("the pinned passkey cannot be read: %w", err)}
	}
	if key == nil {
		return nil, "", howTo{errors.New("no passkey is pinned on this machine. The person who runs it types, at its terminal: latem release-key set")}
	}
	if _, ok := x.githubRepository(); !ok {
		return nil, "", howTo{fmt.Errorf("a release names a repository as GitHub does, and this machine's config has no such name for %q. "+
			"The person who runs it writes github = \"owner/name\" under [repos.%s] in its config.toml", x.req.Repo, x.req.Repo)}
	}
	signed, err := key.Open(*x.req.Release)
	if err == nil {
		err = signed.Fresh(x.o.now(), x.o.started())
	}
	if err == nil {
		err = signed.Covers(x.releasedJob(cfg))
	}
	switch {
	case err != nil:
		return nil, "", err
	case len(x.req.Matrix) > 0:
		return nil, "", errors.New("it is one of a matrix, which a release does not cover")
	case x.isPullRequest():
		return nil, "", errors.New("it builds a pull request, and a release is for a branch or a tag")
	}
	return signed, key.Fingerprint(), nil
}

// pickRunner is gate 13's choice. A released job goes to the first runner that
// fits and isolates it, whatever order the config has them in: one on the same
// labels that does not isolate would only be refused. When none isolates, the
// ordinary choice comes back, for [execution.holdReleaseRef] to refuse by name.
func (x *execution) pickRunner(reg *registry.Registry) *Runner {
	if x.release != nil {
		if r := x.o.selectRunnerAmong(reg, x.req.Job, executorIsolates); r != nil {
			return r
		}
	}
	return x.o.selectRunner(reg, x.req.Job)
}

// releasedJob is this run in what a release names of it. The repository is
// GitHub's name for it from this machine's own config: run.repo is only this
// machine's key, and a name in the event is the control plane's word.
//
// The name is cfg's of this moment, and has to be the one the run was let in
// by too: what was built since is that repository's.
func (x *execution) releasedJob(cfg *config.Config) release.Job {
	slug := gitHubName(cfg, x.req.Repo)
	if was, _ := x.githubRepository(); !strings.EqualFold(was, slug) {
		slug = "" // which no release is for
	}
	j := release.Job{
		MachineID: cfg.Machine.ID, Repository: slug,
		Ref: x.refNormalized, SHA: x.sha,
		Workflow: x.req.Workflow, Job: x.req.Job,
		Attempt: max(x.req.RunAttempt, 1), Inputs: x.req.Inputs,
	}
	if x.req.Event != nil {
		j.Event = x.req.Event.Name
	}
	return j
}

// signedEvent is github.event made of what was signed and nothing else, in
// the shape Latem Cloud gives it. A step reads the event as well as it reads
// an input, a body can name another commit, and the owner was shown neither.
func signedEvent(i *release.Intent) *protocol.Event {
	owner, name, _ := strings.Cut(i.Repository, "/")
	body := map[string]any{
		"ref": i.Ref,
		"repository": map[string]any{
			"full_name": i.Repository, "name": name, "owner": map[string]any{"login": owner},
		},
	}
	ev := &protocol.Event{Name: i.Event, Ref: i.Ref, SHA: i.SHA}
	if i.Event == release.EventDispatch {
		ev.Workflow, ev.Inputs = i.Workflow, i.Inputs
		body["workflow"], body["inputs"] = i.Workflow, i.Inputs
	} else {
		body["after"] = i.SHA
	}
	ev.Payload, _ = json.Marshal(body) // strings in maps, which always encode
	return ev
}

// releaseOptions has a released job compiled from the file that was signed,
// and refuses it the files of other jobs, whose content nobody signed.
func (x *execution) releaseOptions(opts *workflow.Options) {
	if x.release == nil {
		return
	}
	opts.SHA256 = x.release.WorkflowSHA256
	opts.ArtifactsFrom = func() []string {
		x.releaseReads = "it downloads another job's files"
		return nil
	}
}

// checkCompiled is the fifth check of a release: the job as the commit has
// it. The file was compared already, before it was compiled.
func (x *execution) checkCompiled(job *registry.Job, src workflow.Source) registry.Decision {
	if x.release == nil {
		return registry.Decision{}
	}
	why := x.releaseReads
	switch {
	case why != "":
	case src.JobFile != "":
		why = "it is a job of a workflow that this one calls"
	// Exactly: Production and production have secrets of their own (A131).
	case job != nil && job.Environment != x.release.Environment:
		why = fmt.Sprintf("it was signed for the environment %q, and its file names %q", x.release.Environment, job.Environment)
	default:
		why = x.unsignedNeed(src.Needs)
	}
	if why == "" {
		return registry.Decision{}
	}
	return refuseRelease("%s, which a release does not cover", why)
}

// unsignedNeed is what is wrong with the jobs this one comes after. Their
// results are the control plane's word and are no part of what was signed, so
// each has passed and none says anything.
func (x *execution) unsignedNeed(declared []string) string {
	for _, name := range declared {
		if x.req.Needs[name].Result != protocol.NeedSuccess {
			return fmt.Sprintf("job %q, which it comes after, did not succeed", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(x.req.Needs)) {
		switch need := x.req.Needs[name]; {
		case need.Result != protocol.NeedSuccess:
			return fmt.Sprintf("job %q, which it comes after, did not succeed", name)
		case len(need.Outputs) > 0:
			return fmt.Sprintf("job %q hands it outputs", name)
		}
	}
	return ""
}

// holdReleaseRef is gate 15's first half for a ref in release_refs: A85's rule
// for a pull request's job, and stricter in what such a branch has no reason
// to ask for before its release. A released job passes when its runner
// isolates it, the sixth check, and is refused otherwise.
func (x *execution) holdReleaseRef() (registry.Decision, bool) {
	switch host := !executorIsolates(x.runner); {
	case !x.releaseRef && x.release == nil:
		return registry.Decision{}, true
	case x.release != nil && host:
		return refuseRelease("runner %q would run it as this machine's own user, where every secret store is in reach; "+
			"it needs a docker runner", x.runner.Name), false
	case x.release != nil:
		return registry.Decision{}, true
	case x.approvedHere():
		x.note("a commit of a ref in release_refs, approved on this machine at %s: it gets what it asks for", shortSHA(x.sha))
		return registry.Decision{}, true
	}

	var asks []string
	if env := x.resolved.Job.Environment; env != "" {
		asks = append(asks, "names the environment "+env)
	}
	if wants := x.machineSecrets(); len(wants) > 0 {
		asks = append(asks, "asks for secrets "+strings.Join(wants, ", "))
	}
	if can := writeScopes(x.resolved.Job.Permissions); len(can) > 0 {
		asks = append(asks, "asks for a GitHub token that can write ("+strings.Join(can, ", ")+")")
	}
	if !executorIsolates(x.runner) {
		asks = append(asks, fmt.Sprintf("would run on runner %q as this machine's own user, "+
			"where every secret store is in reach", x.runner.Name))
	}
	if len(asks) == 0 {
		return registry.Decision{}, true
	}
	return registry.Decision{
		State: protocol.StateAwaitingApproval,
		Msg: fmt.Sprintf("%s is in release_refs, and its job %s; its owner's release lets a deploy through, "+
			"and `latem approve %s` at this machine's terminal gives it all of that",
			x.refNormalized, strings.Join(asks, ", and "), x.run.ID),
	}, false
}

// writeScopes are the scopes of a job's GitHub token that change something.
// With contents: write a job could push to a branch this machine trusts.
func writeScopes(permissions map[string]string) []string {
	var out []string
	for _, scope := range slices.Sorted(maps.Keys(permissions)) {
		if permissions[scope] == "write" {
			out = append(out, scope)
		}
	}
	return out
}

// spendRelease is the last check: this release was never used. It is written
// down before the job's first secret is read, and stays used whatever comes
// of the job, because what a job did before it failed is not known here.
func (x *execution) spendRelease(ctx context.Context) (outcome, bool) {
	if x.release == nil {
		return outcome{}, true
	}
	err := x.o.store.SpendRelease(ctx, store.SpentRelease{
		ApprovalID: x.release.ApprovalID, RunID: x.run.ID, Repo: x.req.Repo,
		SHA: x.sha, Environment: x.release.Environment, At: x.o.now(),
	})
	switch {
	case errors.Is(err, store.ErrReleaseSpent):
		return fromDecision(refuseRelease("it was used already (%v), and one release is good for one run; %s", err, releaseAgain)), false
	case err != nil:
		return fromDecision(refuseRelease("this machine could not write down that it is used: %v; %s", err, releaseAgain)), false
	}
	x.releaseSpent = true
	x.note("the release is used from here on, whatever comes of this job")
	return outcome{}, true
}

// afterRelease says in a failed job's error what its owner does now: a
// released job cannot be tried again by the release it had.
func (x *execution) afterRelease(out outcome) outcome {
	switch out.state {
	case protocol.StateRejected, protocol.StateFailed, protocol.StateTimedOut:
		if x.releaseSpent {
			out.msg += " (this job's release is used: " + releaseAgain + ")"
		}
	}
	return out
}
