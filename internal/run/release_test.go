package run

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

const (
	fixRef     = "refs/heads/fix-1"
	deployPath = ".github/workflows/deploy.yml"
)

// shipWorkflow reads a secret from each of the three places a workflow's
// secret may be: the environment, the repository and the machine.
const shipWorkflow = `
on: [push]
jobs:
  deploy:
    runs-on: [linux]
    environment: production
    steps:
      - run: ./deploy.sh
        env:
          DEPLOY_KEY: ${{ secrets.DEPLOY_KEY }}
          REPO_ONLY: ${{ secrets.REPO_ONLY }}
          MACHINE_ONLY: ${{ secrets.MACHINE_ONLY }}
          AFTER: ${{ github.event.after }}
          MESSAGE: ${{ github.event.head_commit.message }}
          ACTOR: ${{ github.actor }}
`

// jobWith is a workflow whose one job, deploy, has these lines and one step.
func jobWith(lines ...string) string {
	return "on: [push]\njobs:\n  deploy:\n    runs-on: [linux]\n    " +
		strings.Join(append(lines, "steps: [{run: ./deploy.sh}]"), "\n    ") + "\n"
}

type releaseHarness struct {
	*harness
	passkey *releasetest.Passkey
	now     time.Time
	started time.Time // the agent, a day before
}

// newReleaseHarness is a machine that takes a fix's branch only for a release:
// fix-1 is in release_refs, and the owner's passkey is pinned.
func newReleaseHarness(t *testing.T, executorName string) *releaseHarness {
	t.Helper()
	h := &releaseHarness{harness: newHarness(t), passkey: releasetest.New(t), now: time.Unix(1_800_000_000, 0)}
	h.started = h.now.Add(-24 * time.Hour)
	h.opts.Now = func() time.Time { return h.now }
	h.opts.Started = func() time.Time { return h.started }
	h.source.registry = ""
	h.source.refs = map[string]bool{"refs/heads/main": true, fixRef: true}
	app := h.cfg.Repos["app"]
	app.GitHub, app.AllowedRefs, app.ReleaseRefs = "acme/app", []string{"main"}, []string{"fix-*"}
	h.cfg.Machine.ID = "m_1"
	h.cfg.ReleaseKey = config.ReleaseKey{PublicKey: h.passkey.PublicKey(), Origin: releasetest.Origin}
	h.exec.name = executorName
	h.secret.values = map[string]string{
		"app__production__DEPLOY_KEY": "production deploy key",
		"app__REPO_ONLY":              "a secret of the repository",
		"MACHINE_ONLY":                "a secret of the machine",
	}
	return h
}

// deploy is the fix's deploy as the control plane sends it.
func (h *releaseHarness) deploy(id string) protocol.RunRequest {
	req := workflowRequest(h.harness, "deploy")
	req.ID, req.Workflow, req.Ref, req.Needs = id, deployPath, fixRef, nil
	req.Event.Ref = fixRef
	return req
}

// intentFor is what the owner would be shown of deploying file.
func (h *releaseHarness) intentFor(file string) releasetest.Intent {
	sum := sha256.Sum256([]byte(file))
	return releasetest.NewIntent(h.now).With("ref", fixRef).With("sha", h.source.sha).
		With("workflowSha256", hex.EncodeToString(sum[:]))
}

// start sends req and runs it, with file as its commit's workflow.
func (h *releaseHarness) start(o *Orchestrator, req protocol.RunRequest, file string) Result {
	h.t.Helper()
	r := h.admitAndClaim(o, req)
	h.writeWorkspaceFile(req.ID, req.Workflow, file)
	res, err := o.Execute(h.t.Context(), r)
	if err != nil {
		h.t.Fatalf("Execute: %v", err)
	}
	return res
}

func succeeded(t *testing.T, res Result) {
	t.Helper()
	if res.State != protocol.StateSucceeded {
		t.Fatalf("state = %s/%s (%s), want succeeded", res.State, res.ErrorCode, res.ErrorMsg)
	}
}

// refused asserts that a release did not let a job run, and that nothing of
// the machine's was read for it.
func refused(t *testing.T, h *releaseHarness, res Result, want string) {
	t.Helper()
	if res.State != protocol.StateRejected || res.ErrorCode != protocol.ErrRelease {
		t.Fatalf("state = %s/%s (%s), want rejected with E_RELEASE", res.State, res.ErrorCode, res.ErrorMsg)
	}
	if !strings.Contains(res.ErrorMsg, want) {
		t.Errorf("message %q does not say %q", res.ErrorMsg, want)
	}
	if asked := h.secret.lookedUp(); len(asked) > 0 {
		t.Errorf("the secret store was asked for %q", asked)
	}
	if h.exec.prepared != 0 {
		t.Error("an environment was prepared")
	}
}

// Each row of A129's first table that has no release. The event's name is the
// control plane's word, so a pull request's changes nothing.
func TestReleaseRef_AJobWithoutAReleaseIsHeldForWhatItAsks(t *testing.T) {
	for _, tc := range []struct{ name, executor, file, want string }{
		{"nothing, isolated", "docker", jobWith(), ""},
		{"nothing, on the machine itself", "native", jobWith(), "as this machine's own user"},
		{"a secret", "docker", strings.Replace(shipWorkflow, "environment: production", "", 1), "asks for secrets DEPLOY_KEY"},
		{"an environment and no secret", "docker", jobWith("environment: production"), "names the environment production"},
		{"a token that can write", "docker", jobWith("permissions: {contents: write, issues: read}"), "that can write (contents)"},
		{"every scope", "docker", jobWith("permissions: write-all"), "contents"},
		{"an identity token", "docker", jobWith("permissions: {id-token: write}"), "that can write (id-token)"},
	} {
		for _, event := range []string{"push", "pull_request"} {
			t.Run(tc.name+", "+event, func(t *testing.T) {
				h := newReleaseHarness(t, tc.executor)
				req := h.deploy("run1")
				req.Event.Name = event
				res := h.start(h.build(), req, tc.file)
				if tc.want == "" {
					succeeded(t, res)
					return
				}
				held(t, h.harness, res, tc.want, fixRef+" is in release_refs")
			})
		}
	}
}

// The narrower list wins, or a wide allowed_refs would trust what an agent
// wrote.
func TestReleaseRef_InBothListsIsHeld(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	h.cfg.Repos["app"].AllowedRefs = []string{"*"}
	held(t, h.harness, h.start(h.build(), h.deploy("run1"), shipWorkflow), "names the environment production")
}

// `latem approve` stays what it is for a pull request: a person at the
// terminal gives the run all that it asks for. It still shares no cache.
func TestReleaseRef_AnApprovedCommitGetsWhatItAsksFor(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	o := h.build()
	held(t, h.harness, h.start(o, h.deploy("run1"), shipWorkflow))
	if _, err := o.Approve(t.Context(), "run1"); err != nil {
		t.Fatal(err)
	}
	h.writeWorkspaceFile("run1", deployPath, shipWorkflow)
	succeeded(t, h.rerun(o, "run1"))
	if env := h.env.executed()[0].Env; env["REPO_ONLY"] == "" || h.env.runSpec().ToolCache != "" {
		t.Errorf("its step had %v, and the tool cache %q", env, h.env.runSpec().ToolCache)
	}
}

// The whole point: the owner signed this job, so it runs, with production's
// secrets and with no other, and with an event made of what they signed.
func TestRelease_AJobTheOwnerSignedRunsWithItsEnvironmentsSecretsAlone(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	req := h.deploy("run1")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).Text())
	succeeded(t, h.start(h.build(), req, shipWorkflow))

	env := h.env.executed()[0].Env
	if env["DEPLOY_KEY"] != "production deploy key" || env["REPO_ONLY"] != "" || env["MACHINE_ONLY"] != "" {
		t.Errorf("the step's secrets are %v", env)
	}
	for _, name := range h.secret.lookedUp() {
		if !strings.HasPrefix(name, "app__production__") {
			t.Errorf("the store was asked for %q, outside the environment", name)
		}
	}
	if env["AFTER"] != h.source.sha || env["MESSAGE"] != "" || env["ACTOR"] != "" {
		t.Errorf("the event is not the signed one: %v", env)
	}
	var event map[string]any
	if err := json.Unmarshal(h.env.runSpec().Event, &event); err != nil || event["ref"] != fixRef || event["head_commit"] != nil {
		t.Errorf("the event file is %s", h.env.runSpec().Event)
	}
	log := h.logContents("run1")
	for _, want := range []string{"released by its owner's passkey", "secret REPO_ONLY is not set for the environment production"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q:\n%s", want, log)
		}
	}
}

// A run that is started by hand has inputs, which are signed one by one.
func TestRelease_ADispatchRunsWithTheInputsThatWereSigned(t *testing.T) {
	const file = "on: {workflow_dispatch: {inputs: {what: {type: string}}}}\n" + `
jobs:
  deploy:
    runs-on: [linux]
    environment: production
    steps:
      - run: ./deploy.sh
        env: {WHAT: "${{ inputs.what }}", EVENT: "${{ github.event.inputs.what }}"}
`
	h := newReleaseHarness(t, "docker")
	o := h.build()
	send := func(id string, sent map[string]string) Result {
		req := h.deploy(id)
		req.Event.Name, req.Inputs = "workflow_dispatch", sent
		req.Release = h.passkey.Release(h.intentFor(file).With("event", "workflow_dispatch").
			With("inputs", map[string]string{"what": "api"}).Text())
		return h.start(o, req, file)
	}
	refused(t, h, send("run1", map[string]string{"what": "database"}), `input "what" is not the one that was signed`)
	succeeded(t, send("run2", map[string]string{"what": "api"}))
	if env := h.env.executed()[0].Env; env["WHAT"] != "api" || env["EVENT"] != "api" {
		t.Errorf("the step's inputs are %v", env)
	}
}

// A107 and A129: nothing that another job of the runner can write is there.
func TestReleaseRef_NoJobOnOneSharesACache(t *testing.T) {
	const file = `
on: [push]
jobs:
  deploy:
    runs-on: [linux]
    steps:
      - uses: actions/cache@0057852bfaa89a56745cba8c7296529d2fc39830
        with: {path: ~/.npm, key: npm}
      - run: echo "$RUNNER_TOOL_CACHE"
`
	for _, ref := range []string{"refs/heads/main", fixRef} {
		h := newReleaseHarness(t, "docker")
		req := h.deploy("run1")
		req.Ref, req.Event.Ref = ref, ref
		succeeded(t, h.start(h.build(), req, file))
		spec, shared := h.env.runSpec(), ref != fixRef
		if got := len(h.caches.requests()) > 0; got != shared || (len(spec.Caches) > 0) != shared {
			t.Errorf("%s: a cache was mounted: %v, want %v", ref, got, shared)
		}
		if (spec.ToolCache != "") != shared || spec.OwnToolCache == shared {
			t.Errorf("%s: the tool cache is %q, its own %v", ref, spec.ToolCache, spec.OwnToolCache)
		}
	}
}

// Nor does one that a person let through, by the owner's release or by an
// approval on the machine. The ref is a branch's, whose jobs do share.
func TestReleaseRef_AJobThatAPersonLetThroughSharesNoCacheEither(t *testing.T) {
	file := strings.Replace(shipWorkflow, "      - run: ./deploy.sh\n", `      - uses: actions/cache@0057852bfaa89a56745cba8c7296529d2fc39830
        with: {path: ~/.npm, key: npm}
      - run: ./deploy.sh
`, 1)
	for _, how := range []string{"released", "approved"} {
		h := newReleaseHarness(t, "docker")
		o, req := h.build(), h.deploy("run1")
		if how == "released" {
			req.Release = h.passkey.Release(h.intentFor(file).Text())
			succeeded(t, h.start(o, req, file))
		} else {
			if res := h.start(o, req, file); res.State != protocol.StateAwaitingApproval {
				t.Fatalf("state = %s (%s), want awaiting_approval", res.State, res.ErrorMsg)
			}
			if _, err := o.Approve(t.Context(), "run1"); err != nil {
				t.Fatal(err)
			}
			h.writeWorkspaceFile("run1", deployPath, file)
			succeeded(t, h.rerun(o, "run1"))
		}
		spec := h.env.runSpec()
		if len(h.caches.requests()) > 0 || len(spec.Caches) > 0 || spec.ToolCache != "" || !spec.OwnToolCache {
			t.Errorf("%s: it took caches %v, mounted %v, and has the tool cache %q, its own %t",
				how, h.caches.requests(), spec.Caches, spec.ToolCache, spec.OwnToolCache)
		}
		why := map[string]string{"released": "a released job shares none", "approved": "a job on a ref in release_refs shares none"}[how]
		if log := h.logContents("run1"); !strings.Contains(log, why) {
			t.Errorf("%s: the log does not say why no cache is mounted:\n%s", how, log)
		}
	}
}

// On the machine itself ~/.npm is a link to the runner's cache, so an approved
// job would use it anyway. It takes it with its lock, and only once approved.
func TestReleaseRef_AnApprovedJobOnTheMachineItselfTakesTheCachesWithTheirLocks(t *testing.T) {
	file := jobWith("steps: [{uses: actions/cache@0057852bfaa89a56745cba8c7296529d2fc39830, with: {path: ~/.npm, key: npm}}, {run: ./deploy.sh}]")
	file = strings.Replace(file, "    steps: [{run: ./deploy.sh}]\n", "", 1)
	h := newReleaseHarness(t, "native")
	o := h.build()
	if res := h.start(o, h.deploy("run1"), file); res.State != protocol.StateAwaitingApproval {
		t.Fatalf("state = %s (%s), want awaiting_approval", res.State, res.ErrorMsg)
	}
	if at := h.caches.places; len(at) != 0 {
		t.Errorf("before the approval, it took caches at %+v", at)
	}
	if _, err := o.Approve(t.Context(), "run1"); err != nil {
		t.Fatal(err)
	}
	h.writeWorkspaceFile("run1", deployPath, file)
	succeeded(t, h.rerun(o, "run1"))
	if at := h.caches.places; len(at) != 1 || at[0].Group != sharing.ForBranches() || h.caches.releaseCount() != 1 {
		t.Errorf("approved, it took caches at %+v and released their locks %d times", at, h.caches.releaseCount())
	}
	if spec := h.env.runSpec(); len(spec.Caches) != 1 || spec.ToolCache != "" || !spec.OwnToolCache {
		t.Errorf("it mounted %v, and has the tool cache %q, its own %t", spec.Caches, spec.ToolCache, spec.OwnToolCache)
	}
}

// A release that this machine can't write down as used could be used twice, so
// the job ends there, before a secret is read.
func TestRelease_ReadsNoSecretWhenItsUseCannotBeWrittenDown(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	o := h.build()
	raw, err := sql.Open("sqlite", filepath.Join(h.dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(t.Context(), "CREATE TRIGGER full BEFORE INSERT ON releases BEGIN SELECT RAISE(ABORT, 'the disk is full'); END"); err != nil {
		t.Fatal(err)
	}
	req := h.deploy("run1")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).Text())
	refused(t, h, h.start(o, req, shipWorkflow), "could not write down that it is used")
}
