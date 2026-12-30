package run

import (
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// keepingRegistryYAML has a job that wants both of the things a jobs.yaml job
// can find again: a cache and its workspace.
const keepingRegistryYAML = `
version: 1
caches:
  - name: pnpm
    path: /caches/pnpm
jobs:
  test:
    runs_on: [linux]
    workspace: warm
    caches: [pnpm]
    steps:
      - name: test
        run: ./ci/test.sh
  deploy:
    runs_on: [linux]
    workspace: warm
    caches: [pnpm]
    secrets: [MATCH_PASSWORD]
    steps:
      - name: deploy
        run: ./ci/deploy.sh
`

func keepingHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.exec.name = "docker" // isolates, so a pull request's job runs unapproved
	h.source.registry = keepingRegistryYAML
	h.source.warm = &fakeWarm{}
	h.source.refs = map[string]bool{"refs/heads/main": true, "refs/tags/v1": true,
		"refs/pull/7/merge": true, "refs/pull/7/head": true, "refs/pull/8/merge": true}
	h.cfg.Repos["app"].AllowedRefs = []string{"main", "refs/tags/v*", "refs/pull/**"}
	return h
}

// Which jobs share is decided by the ref and the run's own row. An approval of
// another commit is none, and a ref that is none of the known ones shares with
// nobody rather than with the branches.
func TestShares_WhoSharesWithWhom(t *testing.T) {
	const sha, other = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for name, tc := range map[string]struct {
		ref, approved, base string
		want                sharing.Group
		none                bool
	}{
		"a branch":                                {ref: "refs/heads/main", want: sharing.ForBranches()},
		"a branch approved by hand":               {ref: "refs/heads/feature", approved: sha, want: sharing.ForBranches()},
		"a branch named like a pull request":      {ref: "refs/heads/pull/7/merge", want: sharing.ForBranches()},
		"a tag":                                   {ref: "refs/tags/v1", want: sharing.ForBranches()},
		"a pull request's merge":                  {ref: "refs/pull/7/merge", want: sharing.ForPulls("app")},
		"a pull request's head":                   {ref: "refs/pull/7/head", want: sharing.ForPulls("app")},
		"a pull request, another commit approved": {ref: "refs/pull/7/merge", approved: other, want: sharing.ForPulls("app")},
		"a pull request, approved":                {ref: "refs/pull/7/merge", approved: sha, none: true},
		"a changes run on a branch":               {ref: "refs/heads/main", approved: sha, base: other, want: sharing.ForChanges("app")},
		"a merge queue's ref":                     {ref: "refs/merge-queue/main/1", none: true},
		"no ref":                                  {ref: "", none: true},
	} {
		t.Run(name, func(t *testing.T) {
			x := &execution{refNormalized: tc.ref, sha: sha, req: protocol.RunRequest{Repo: "app"},
				run: store.Run{ApprovedSHA: tc.approved}}
			if tc.base != "" {
				x.run.Workflow = &store.WorkflowRun{Local: true, Base: tc.base}
			}
			got, shares := x.shares()
			if got != tc.want || shares == tc.none {
				t.Errorf("shares() = %v, %t; want %v, %t", got, shares, tc.want, !tc.none)
			}
		})
	}
}

// What a run mounts and builds in, for each sort of ref: a pull request's
// caches and workspace are never a branch's, two pull requests of one
// repository have the same ones, and so have a branch and a tag.
func TestExecute_APullRequestHasCachesAndAWarmWorkspaceOfItsOwn(t *testing.T) {
	for ref, want := range map[string]sharing.Group{
		"main":              sharing.ForBranches(),
		"refs/tags/v1":      sharing.ForBranches(),
		"refs/pull/7/merge": sharing.ForPulls("app"),
		"refs/pull/7/head":  sharing.ForPulls("app"),
		"refs/pull/8/merge": sharing.ForPulls("app"),
	} {
		t.Run(ref, func(t *testing.T) {
			h := keepingHarness(t)
			req := h.request("test")
			req.Ref = ref
			if res := h.run(h.build(), req); res.State != protocol.StateSucceeded {
				t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
			}
			assertPlaces(t, h, want)
			if log := h.logContents("run1"); !strings.Contains(log, "mounted 1 cache(s), shared by "+want.String()) {
				t.Errorf("the log does not say whose caches it mounted:\n%s", log)
			}
		})
	}
}

func assertPlaces(t *testing.T, h *harness, want sharing.Group) {
	t.Helper()
	if at := h.caches.places; len(at) != 1 || at[0] != (cache.Place{Runner: "docker-1", Group: want}) {
		t.Errorf("caches were taken at %+v, want those of %v", at, want)
	}
	if keys := h.source.warm.keys; len(keys) != 1 || keys[0].For != want.Kind {
		t.Errorf("warm workspaces %+v, want one of %v", keys, want)
	}
}

// A changes run is under its branch's name, and shares nothing with it.
func TestExecute_AChangesRunHasCachesAndAWarmWorkspaceOfItsOwn(t *testing.T) {
	h := keepingHarness(t)
	h.source.commits = map[string]bool{changesSHA: false}
	o := h.build()
	res, err := o.Execute(t.Context(), h.queueChanges("test", changesSHA, h.source.sha, changesSHA))
	if err != nil {
		t.Fatal(err)
	}
	if res.State != protocol.StateSucceeded {
		t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
	}
	assertPlaces(t, h, sharing.ForChanges("app"))
}

// An approval is for one commit, and so the job it is for starts from that
// commit alone: no cache, and a fresh clone.
func TestExecute_AnApprovedPullRequestSharesNoCacheAndNoWarmWorkspace(t *testing.T) {
	h := keepingHarness(t)
	o := h.build()
	req := h.request("deploy")
	req.Ref = "refs/pull/7/merge"
	if res := h.run(o, req); res.State != protocol.StateAwaitingApproval {
		t.Fatalf("state = %s (%s), want awaiting_approval", res.State, res.ErrorMsg)
	}
	if _, err := o.Approve(t.Context(), "run1"); err != nil {
		t.Fatal(err)
	}
	h.source.warm.keys = nil // the first attempt was not approved yet
	if res := h.rerun(o, "run1"); res.State != protocol.StateSucceeded {
		t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
	}
	if len(h.caches.places) != 0 || len(h.env.spec.Caches) != 0 {
		t.Errorf("it took caches at %+v and mounted %+v", h.caches.places, h.env.spec.Caches)
	}
	if len(h.source.warm.keys) != 0 {
		t.Errorf("it was built in the kept workspace %+v", h.source.warm.keys)
	}
	log := h.logContents("run1")
	for _, want := range []string{"no cache is mounted", "built in a fresh clone", "approved here shares none"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q:\n%s", want, log)
		}
	}
}

// The tool cache follows the caches. A job that shares none still has one,
// which is its own: the setup-* actions fail without.
func TestExecute_APullRequestsToolCacheIsNotTheBranches(t *testing.T) {
	h := pullRequestHarness(t, "docker")
	o := h.build()
	if res := runPullRequest(t, h, o, prRequest(h, "run1", true), prWorkflowNoSecrets); res.State != protocol.StateSucceeded {
		t.Fatalf("state = %s (%s), want succeeded", res.State, res.ErrorMsg)
	}
	if spec := h.env.spec; !strings.HasPrefix(spec.ToolCache, "latem-toolcache.pulls-docker-1-app-") || spec.OwnToolCache {
		t.Errorf("an unapproved pull request's job has the tool cache %q, own: %t", spec.ToolCache, spec.OwnToolCache)
	}

	if res := runPullRequest(t, h, o, prRequest(h, "run2", true), prWorkflow); res.State != protocol.StateAwaitingApproval {
		t.Fatalf("state = %s (%s), want awaiting_approval", res.State, res.ErrorMsg)
	}
	if _, err := o.Approve(t.Context(), "run2"); err != nil {
		t.Fatal(err)
	}
	h.writeWorkspaceFile("run2", prWorkflowPath, prWorkflow)
	if res := h.rerun(o, "run2"); res.State != protocol.StateSucceeded {
		t.Fatalf("state = %s (%s), want succeeded", res.State, res.ErrorMsg)
	}
	if spec := h.env.spec; spec.ToolCache != "" || !spec.OwnToolCache {
		t.Errorf("an approved pull request's job has the tool cache %q, own: %t; want one of its own", spec.ToolCache, spec.OwnToolCache)
	}
}

// Every pair of sorts of run has two tool caches, on either executor.
func TestToolCache_NoTwoSortsOfRunHaveTheSame(t *testing.T) {
	for _, kind := range []string{"docker", "native"} {
		seen := map[string]string{}
		for _, tc := range []struct{ ref, base, repo string }{
			{"refs/heads/main", "", "app"},
			{"refs/pull/7/merge", "", "app"},
			{"refs/pull/7/merge", "", "other"},
			{"refs/heads/main", "b", "app"},
			{"refs/heads/main", "b", "other"},
		} {
			x := &execution{
				o:             &Orchestrator{cfg: &config.Config{Paths: config.Paths{ToolCache: "/home/ci/.latem/toolcache"}}},
				workflow:      &workflow.Source{Path: ".github/workflows/ci.yml"},
				runner:        &Runner{Name: "mini", Executor: &fakeExecutor{name: kind}},
				refNormalized: tc.ref,
				req:           protocol.RunRequest{Repo: tc.repo},
				run:           store.Run{Workflow: &store.WorkflowRun{Local: tc.base != "", Base: tc.base}},
			}
			who := tc.repo + " " + tc.ref + " " + tc.base
			got := x.toolCache()
			if got == "" || seen[got] != "" {
				t.Errorf("%s: %q and %q both have the tool cache %q", kind, who, seen[got], got)
			}
			seen[got] = who
		}
	}
}
