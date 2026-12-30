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
// had. What protects it is who may start a job there: a pull request's job needs
// an approval, and a run from changed files a person who allowed them. Such a
// job can reach every one of these folders whatever latem mounts. So this keeps
// a pull request's job there from the tool cache, [execution.sharesCaches] gives
// it the package caches once it is approved, and [execution.sharesWarm] keeps
// leftovers apart.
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

// sharesCaches is [execution.shares] for the package caches. On a runner that
// keeps one group an approved pull request's job takes them with their locks, as
// every job there does: ~/.gradle is a link to the cache and stays one, so the
// job would use it without the lock otherwise, beside a branch's build.
func (x *execution) sharesCaches(on *Runner) (sharing.Group, bool) {
	if !keepsGroups(on) {
		return sharing.ForBranches(), !x.isPullRequest() || x.approvedHere()
	}
	return x.shares(on)
}

// sharesWarm is [execution.shares] for a warm workspace. A pull request's job
// has none on a runner that keeps one group, approved or not, since it would be
// checked out into it before the gate that holds it. A run from changed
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

// sharedBy names, for the log, the jobs a cache of group is shared by.
func sharedBy(on *Runner, group sharing.Group) string {
	if !keepsGroups(on) {
		return "every job on this runner"
	}
	return group.String()
}

// noteSharesNothing says in the log what the run goes without, and why.
func (x *execution) noteSharesNothing(on *Runner, what string) {
	why := fmt.Sprintf("%s is no branch, tag or pull request, so it shares none with other jobs", x.refNormalized)
	switch {
	case x.isPullRequest() && !keepsGroups(on):
		why = "a pull request's commit is checked out before anybody approves it, so it gets none that other jobs on this runner use"
	case x.isPullRequest():
		why = "a pull request's job that was approved here shares none with other jobs"
	}
	x.note("%s: %s (A130)", what, why)
}
