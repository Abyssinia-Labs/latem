package run

import (
	"fmt"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// shares says with which other jobs this run's shares what it leaves on the
// machine: its package caches, its tool cache and its warm workspace (A130).
// It reports false for a run that shares with none.
//
// It is decided by the ref this machine normalized, as [execution.isPullRequest]
// is, and by the run's own row, never by what the job asks for. A pull
// request's job that names an environment and wants no secret is not held, and
// a branch's build job wants none either and makes what a deploy ships. So what
// a job asks for says nothing about whose files it may be given.
//
// An approval is for one commit, typed by a person who read it, and it reaches
// no further than that commit. So the job it is for shares with none.
func (x *execution) shares() (sharing.Group, bool) {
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

// noteSharesNothing says in the log what the run goes without, and why.
func (x *execution) noteSharesNothing(what string) {
	why := "a pull request's job that was approved here shares none with other jobs"
	if !x.isPullRequest() {
		why = fmt.Sprintf("%s is no branch, tag or pull request, so it shares none with other jobs", x.refNormalized)
	}
	x.note("%s: %s (A130)", what, why)
}
