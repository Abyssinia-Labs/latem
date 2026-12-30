package run

import (
	"fmt"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// leftover is a sort of thing that one job leaves on a runner for the next.
type leftover int

const (
	packageCaches leftover = iota
	toolCache
	warmWorkspace
)

// shares says with which other jobs this run's shares what it leaves on runner
// on (A130). It reports false for a run that shares with none. Nothing else
// decides that, for any kind of runner, ref or leftover.
//
// It is decided by the ref this machine normalized, as [execution.isPullRequest]
// is, and by the run's own row, never by what the job asks for. A pull
// request's job that names an environment and wants no secret is not held, and
// a branch's build job wants none either and makes what a deploy ships. So what
// a job asks for says nothing about whose files it may be given.
//
// A ref in release_refs comes first (A129), and has to: it is a fix's own
// branch, refs/heads/fix-1, which the cases below would put in with main and
// every deploy. Its jobs share with none, whoever released or approved them. The
// one exception is an approved job on a runner that does not isolate it, which
// takes the package caches for the reason a pull request's does, below.
//
// A released job shares with none on any ref, main's too (A132): the owner
// signed one commit, and a folder that other jobs write is no part of it.
//
// An approval is for one commit, typed by a person who read it, and it reaches
// no further than that commit. So on Docker the job it is for shares with none.
//
// A runner that does not isolate its jobs keeps one group, the one it always
// had. What protects it is who may start a job there: a pull request's job needs
// an approval, and a run from changed files a person who allowed them. Such a
// job can reach every one of these folders whatever latem mounts. So for each
// sort of leftover the question is what works best there:
//
//   - An approved pull request's job takes the package caches, with their
//     locks. ~/.gradle is a link to the cache and stays one, so the job would
//     use it without the lock otherwise, beside a branch's build.
//   - It has no warm workspace, approved or not, since it would be checked out
//     into it before the gate that holds it, and no tool cache of the runner's.
//   - A run from changed files has a warm workspace of its own: what an agent's
//     files made of the ignored paths is not what a branch's build starts from.
func (x *execution) shares(on *Runner, what leftover) (sharing.Group, bool) {
	changes, pull := x.run.ChangesBase() != "", x.isPullRequest()
	switch {
	case x.release != nil:
		return sharing.Group{}, false
	case x.releaseRef && (keepsGroups(on) || what != packageCaches || !x.approvedHere()):
		return sharing.Group{}, false // before the branches, since it is one: see above
	case !keepsGroups(on) && what == warmWorkspace && changes:
		return sharing.ForChanges(x.req.Repo), true
	case !keepsGroups(on):
		return sharing.ForBranches(), !pull || what == packageCaches && x.approvedHere()
	case changes: // under a branch's name, and on no ref (A91)
		return sharing.ForChanges(x.req.Repo), true
	case strings.HasPrefix(x.refNormalized, "refs/heads/"), strings.HasPrefix(x.refNormalized, "refs/tags/"):
		return sharing.ForBranches(), true
	case pull && !x.approvedHere():
		return sharing.ForPulls(x.req.Repo), true
	}
	return sharing.Group{}, false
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
	case x.release != nil:
		why = "a released job shares none with other jobs"
	case x.releaseRef:
		why = "a job on a ref in release_refs shares none with other jobs"
	case x.isPullRequest() && !keepsGroups(on):
		why = "a pull request's commit is checked out before anybody approves it, so it gets none that other jobs on this runner use"
	case x.isPullRequest():
		why = "a pull request's job that was approved here shares none with other jobs"
	}
	x.note("%s: %s (A130)", what, why)
}
