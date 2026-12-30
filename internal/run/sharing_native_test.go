package run

import (
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
	"github.com/Abyssinia-Labs/latem/internal/source"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// nativeBranches is where a native runner's caches are, whoever's job it is.
var nativeBranches = cache.Place{Runner: "docker-1", Group: sharing.ForBranches()}

// A branch's and a tag's jobs on a native runner have the caches and the warm
// workspace they always had, at the paths they always had.
func TestExecuteNative_ABranchKeepsWhatItHad(t *testing.T) {
	for _, ref := range []string{"main", "refs/tags/v1"} {
		t.Run(ref, func(t *testing.T) {
			h := keepingHarness(t, "native")
			req := h.request("test")
			req.Ref = ref
			if res := h.run(h.build(), req); res.State != protocol.StateSucceeded {
				t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
			}
			if at := h.caches.places; len(at) != 1 || at[0] != nativeBranches {
				t.Errorf("caches were taken at %+v", at)
			}
			want := source.WarmKey{For: sharing.Branches, OneGroup: true, Runner: "docker-1", Job: "test"}
			if keys := h.source.warm.keys; len(keys) != 1 || keys[0] != want {
				t.Errorf("warm workspaces %+v, want %+v", keys, want)
			}
		})
	}
}

// A pull request's job on a native runner is held for a person before gate 18
// takes any cache. Once approved it takes the runner's, lock and all, since it
// would use them through ~/.gradle anyway. Its commit is checked out before the
// approval, so it never has a warm workspace.
func TestExecuteNative_APullRequestTakesTheRunnersCachesOnlyOnceItIsApproved(t *testing.T) {
	for _, ref := range []string{"refs/pull/7/merge", "refs/pull/7/head"} {
		t.Run(ref, func(t *testing.T) {
			h := keepingHarness(t, "native")
			o := h.build()
			req := h.request("test")
			req.Ref = ref
			if res := h.run(o, req); res.State != protocol.StateAwaitingApproval {
				t.Fatalf("state = %s (%s), want awaiting_approval", res.State, res.ErrorMsg)
			}
			if at := h.caches.places; len(at) != 0 {
				t.Errorf("before the approval, it took caches at %+v", at)
			}
			// acquireCaches says one of these two whenever it is reached.
			for _, never := range []string{"mounted 1 cache(s)", "no cache is mounted"} {
				if log := h.logContents("run1"); strings.Contains(log, never) {
					t.Errorf("gate 18 was reached before the approval:\n%s", log)
				}
			}
			if _, err := o.Approve(t.Context(), "run1"); err != nil {
				t.Fatal(err)
			}
			if res := h.rerun(o, "run1"); res.State != protocol.StateSucceeded {
				t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
			}
			if at := h.caches.places; len(at) != 1 || at[0] != nativeBranches {
				t.Errorf("approved, it took caches at %+v, want %+v", at, nativeBranches)
			}
			if h.caches.releaseCount() != 1 || len(h.env.runSpec().Caches) != 1 {
				t.Errorf("it mounted %+v and released its locks %d times", h.env.runSpec().Caches, h.caches.releaseCount())
			}
			if keys := h.source.warm.keys; len(keys) != 0 {
				t.Errorf("it was checked out into the kept workspace %+v", keys)
			}
			log := h.logContents("run1")
			for _, want := range []string{"shared by every job on this runner", "built in a fresh clone", "before anybody approves it"} {
				if !strings.Contains(log, want) {
					t.Errorf("the log does not say %q:\n%s", want, log)
				}
			}
			if strings.Contains(log, "cold build") {
				t.Errorf("the log calls it a cold build:\n%s", log)
			}
		})
	}
}

// The caches ask for the approval themselves too, and one of another commit is
// none.
func TestShares_OnANativeRunnerAPullRequestNeedsTheApprovalOfItsCommit(t *testing.T) {
	const sha, other = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	native := &Runner{Name: "mac", Executor: &fakeExecutor{name: "native"}}
	for approved, want := range map[string]bool{"": false, other: false, sha: true} {
		x := &execution{refNormalized: "refs/pull/7/merge", sha: sha,
			req: protocol.RunRequest{Repo: "app"}, run: store.Run{ApprovedSHA: approved}}
		if group, ok := x.shares(native, packageCaches); ok != want || group != sharing.ForBranches() {
			t.Errorf("approved %q: %v, %t; want %t", approved, group, ok, want)
		}
		for _, what := range []leftover{toolCache, warmWorkspace} {
			if _, ok := x.shares(native, what); ok {
				t.Errorf("approved %q: it was given the shared leftover %d", approved, what)
			}
		}
	}
}

// Its tool cache is its own and goes with the run.
func TestExecuteNative_AnApprovedPullRequestsWorkflowJobHasAToolCacheOfItsOwn(t *testing.T) {
	h := pullRequestHarness(t, "native")
	o := h.build()
	if res := runPullRequest(t, h, o, prRequest(h, "run1", true), prWorkflowNoSecrets); res.State != protocol.StateAwaitingApproval {
		t.Fatalf("state = %s (%s), want awaiting_approval", res.State, res.ErrorMsg)
	}
	if _, err := o.Approve(t.Context(), "run1"); err != nil {
		t.Fatal(err)
	}
	h.writeWorkspaceFile("run1", prWorkflowPath, prWorkflowNoSecrets)
	if res := h.rerun(o, "run1"); res.State != protocol.StateSucceeded {
		t.Fatalf("state = %s (%s), want succeeded", res.State, res.ErrorMsg)
	}
	if spec := h.env.runSpec(); spec.ToolCache != "" || !spec.OwnToolCache {
		t.Errorf("it has the tool cache %q, own: %t; want one of its own", spec.ToolCache, spec.OwnToolCache)
	}
}

// A run from changed files builds in a workspace of its own on a native runner,
// and has the runner's caches as before.
func TestExecuteNative_AChangesRunHasAWarmWorkspaceOfItsOwnAndTheRunnersCaches(t *testing.T) {
	h := keepingHarness(t, "native")
	h.source.commits = map[string]bool{changesSHA: false}
	res, err := h.build().Execute(t.Context(), h.queueChanges("test", changesSHA, h.source.sha, changesSHA))
	if err != nil {
		t.Fatal(err)
	}
	if res.State != protocol.StateSucceeded {
		t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
	}
	if at := h.caches.places; len(at) != 1 || at[0] != nativeBranches {
		t.Errorf("caches were taken at %+v", at)
	}
	if keys := h.source.warm.keys; len(keys) != 1 || keys[0].For != sharing.Changes {
		t.Errorf("warm workspaces %+v, want one of changes runs", keys)
	}
}
