package run

import (
	"fmt"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// shares says with which other jobs this run's shares what it leaves on runner
// on: its package caches, its tool cache and its warm workspace (A130). It
// reports false for a run that shares with none.
//
// It is decided by the ref this machine normalized, as [execution.isPullRequest]
// is, and by the run's own row, never by what the job asks for. A pull
// request's job that names an environment and wants no secret is not held, and
// a branch's build job wants none either and makes what a deploy ships. So what
// a job asks for says nothing about whose files it may be given.
//
// An approval is for one commit, typed by a person who read it, and it reaches
// no further than that commit. So the job it is for shares with none.
//
// A runner that does not isolate its jobs keeps one group, the one it always
// had, and only a pull request's job shares none there. It runs there only with
// an approval, but its warm workspace would be checked out before the gate that
// holds it, so this does not ask. A run from changed files runs there where a
// person allowed them, and could reach any of these folders whatever latem
// mounted: its caches are the branches', and [execution.sharesWarm] keeps what
// it left in a workspace from theirs.
func (x *execution) shares(on *Runner) (sharing.Group, bool) {
	if !keepsGroups(on) {
		return sharing.ForBranches(), !x.isPullRequest()
	}
	switch {
	case x.run.ChangesBase() != "":
		// Under a branch's name, and on no ref (A91).
		return sharing.ForChanges(x.req.Repo), true
	case strings.HasPrefix(x.refNormalized, "refs/heads/"), strings.HasPrefix(x.refNormalized, "refs/tags/"):
		return sharing.ForBranches(), true
	case x.isPullRequest() && !x.approvedHere():
		return sharing.ForPulls(x.req.Repo), true
	}
	return sharing.Group{}, false
}

// sharesWarm is [execution.shares] for a warm workspace. A run from changed
// files has its own on every runner: what an agent's files made of the ignored
// paths is not what a branch's build starts from.
func (x *execution) sharesWarm(on *Runner) (sharing.Group, bool) {
	if x.run.ChangesBase() != "" {
		return sharing.ForChanges(x.req.Repo), true
	}
	return x.shares(on)
}

// keepsGroups reports whether a runner keeps apart what its jobs share: Docker,
// whose jobs can reach only what is mounted for them.
func keepsGroups(r *Runner) bool { return r != nil && executorName(r) == "docker" }

// noteSharesNothing says in the log what the run goes without, and why.
func (x *execution) noteSharesNothing(on *Runner, what string) {
	why := fmt.Sprintf("%s is no branch, tag or pull request, so it shares none with other jobs", x.refNormalized)
	switch {
	case x.isPullRequest() && !keepsGroups(on):
		why = "a pull request's job shares none with other jobs on a runner that does not isolate it"
	case x.isPullRequest():
		why = "a pull request's job that was approved here shares none with other jobs"
	}
	x.note("%s: %s (A130)", what, why)
}
