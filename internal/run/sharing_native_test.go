package run

import (
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
	"github.com/Abyssinia-Labs/latem/internal/source"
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

// A pull request's job on a native runner is held for a person first. Nothing
// is shared with it before that, when its commit is checked out, nor after.
func TestExecuteNative_APullRequestSharesNothingBeforeItIsHeldNorOnceItIsApproved(t *testing.T) {
	for _, ref := range []string{"refs/pull/7/merge", "refs/pull/7/head"} {
		t.Run(ref, func(t *testing.T) {
			h := keepingHarness(t, "native")
			o := h.build()
			nothing := func(when string) {
				t.Helper()
				if keys := h.source.warm.keys; len(keys) != 0 {
					t.Errorf("%s, it was checked out into the kept workspace %+v", when, keys)
				}
				if at := h.caches.places; len(at) != 0 {
					t.Errorf("%s, it took caches at %+v", when, at)
				}
			}
			req := h.request("test")
			req.Ref = ref
			if res := h.run(o, req); res.State != protocol.StateAwaitingApproval {
				t.Fatalf("state = %s (%s), want awaiting_approval", res.State, res.ErrorMsg)
			}
			nothing("before it was held")
			if _, err := o.Approve(t.Context(), "run1"); err != nil {
				t.Fatal(err)
			}
			if res := h.rerun(o, "run1"); res.State != protocol.StateSucceeded {
				t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
			}
			nothing("approved")
			if len(h.env.runSpec().Caches) != 0 {
				t.Errorf("it mounted %+v", h.env.runSpec().Caches)
			}
			log := h.logContents("run1")
			for _, want := range []string{"no cache is mounted", "built in a fresh clone", "a runner that does not isolate it"} {
				if !strings.Contains(log, want) {
					t.Errorf("the log does not say %q:\n%s", want, log)
				}
			}
		})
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
