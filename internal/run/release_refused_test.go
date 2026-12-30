package run

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// One thing is not as it was signed, and each time the job is refused before
// anything is read. internal/release has the same for the signature itself.
func TestRelease_AnythingElseThanWasSignedIsRefused(t *testing.T) {
	other := releasetest.New(t)
	for _, tc := range []struct {
		name, want string
		change     func(h *releaseHarness, i *releasetest.Intent, req *protocol.RunRequest)
	}{
		{"another machine", "machine", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("machineId", "m_2")
		}},
		{"another repository", "repository", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("repository", "acme/other")
		}},
		{"this machine's own name for it", "repository", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("repository", "app")
		}},
		{"another ref", "ref", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("ref", "refs/heads/main")
		}},
		{"another commit", "commit", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("sha", strings.Repeat("b", 40))
		}},
		{"another workflow", "workflow", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("workflowPath", ".github/workflows/other.yml")
		}},
		{"another file at that path", "is not the file that was signed", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("workflowSha256", strings.Repeat("1", 64))
		}},
		{"another job", "job", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("jobKey", "migrate")
		}},
		{"another event", "event", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("event", "workflow_dispatch")
		}},
		{"another attempt", "attempt", func(_ *releaseHarness, _ *releasetest.Intent, req *protocol.RunRequest) { req.RunAttempt = 2 }},
		{"another environment", "environment", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("environment", "staging")
		}},
		{"an input more", "input", func(_ *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
			*i = i.With("inputs", map[string]string{"dry": "true"})
		}},
		{"a leg of a matrix", "matrix", func(_ *releaseHarness, _ *releasetest.Intent, req *protocol.RunRequest) {
			req.Matrix = []byte(`{"os":"linux"}`)
		}},
		{"outputs of another job", "hands it outputs", func(_ *releaseHarness, _ *releasetest.Intent, req *protocol.RunRequest) {
			req.Needs = map[string]protocol.NeedResult{"build": {Result: "success", Outputs: map[string]string{"a": "b"}}}
		}},
		{"a failed job before it", "did not succeed", func(_ *releaseHarness, _ *releasetest.Intent, req *protocol.RunRequest) {
			req.Needs = map[string]protocol.NeedResult{"build": {Result: "failure"}}
		}},
		{"too late", "set the clock, if that is wrong", func(h *releaseHarness, _ *releasetest.Intent, _ *protocol.RunRequest) {
			h.now = h.now.Add(2*time.Hour + time.Minute)
		}},
		{"a clock that is behind", "set the clock, if that is wrong", func(h *releaseHarness, _ *releasetest.Intent, _ *protocol.RunRequest) {
			h.now = h.now.Add(-time.Hour)
		}},
		{"another passkey", "not signed by the passkey pinned", func(h *releaseHarness, _ *releasetest.Intent, _ *protocol.RunRequest) {
			h.passkey = other
		}},
		{"no passkey pinned", "latem release-key set", func(h *releaseHarness, _ *releasetest.Intent, _ *protocol.RunRequest) {
			h.cfg.ReleaseKey = config.ReleaseKey{}
		}},
		{"no name on GitHub", `github = "owner/name" under [repos.app]`, func(h *releaseHarness, _ *releasetest.Intent, _ *protocol.RunRequest) {
			h.cfg.Repos["app"].GitHub = ""
		}},
		// Production and production have secrets of their own (A131).
		{"another spelling of its environment", `it was signed for the environment "Production", and its file names "production"`,
			func(h *releaseHarness, i *releasetest.Intent, _ *protocol.RunRequest) {
				*i = i.With("environment", "Production")
			}},
		{"no isolated runner", "it needs a docker runner", func(h *releaseHarness, _ *releasetest.Intent, _ *protocol.RunRequest) {
			h.exec.name = "native"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReleaseHarness(t, "docker")
			intent, req := h.intentFor(shipWorkflow), h.deploy("run1")
			tc.change(h, &intent, &req)
			req.Release = h.passkey.Release(intent.Text())
			res := h.start(h.build(), req, shipWorkflow)
			refused(t, h, res, tc.want)
		})
	}
}

// What the commit itself has the job do, which its page could not show.
func TestRelease_AJobThatReadsWhatNobodySignedIsRefused(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"another job's files": {jobWith("environment: production", "needs: build") +
			"      \n  build: {runs-on: [linux], steps: [{run: make}]}\n", "did not succeed"},
		"a download": {strings.Replace(jobWith("environment: production"), "[{run: ./deploy.sh}]",
			"[{uses: actions/download-artifact@d3f86a106a0bac45b974a628896c90dbdf5c8093, with: {name: x}}]", 1), "downloads another job's files"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newReleaseHarness(t, "docker")
			req := h.deploy("run1")
			req.Release = h.passkey.Release(h.intentFor(tc.file).Text())
			refused(t, h, h.start(h.build(), req, tc.file), tc.want)
		})
	}
}

// One release is one run, also when that run failed, and for another job of
// the same workflow run.
func TestRelease_IsGoodForOneRunWhateverCameOfIt(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	h.secret.err = errors.New("the store is locked")
	o := h.build()
	req := h.deploy("run1")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).Text())
	res := h.start(o, req, shipWorkflow)
	if res.State == protocol.StateSucceeded || !strings.Contains(res.ErrorMsg, "this job's release is used: to deploy this commit, start the job again") {
		t.Fatalf("a job whose secrets could not be read: %s (%s)", res.State, res.ErrorMsg)
	}

	h.secret.err, h.secret.asked = nil, nil
	again := h.deploy("run2")
	again.Release = req.Release
	refused(t, h, h.start(o, again, shipWorkflow), "it was used already")
}

// It went back to the queue for its concurrency group, with its release
// written down as used. It is the same run, and runs once.
func TestRelease_TheSameRunMayUseItsOwnAgain(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	o := h.build()
	req := h.deploy("run1")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).Text())
	r := h.admitAndClaim(o, req)
	h.writeWorkspaceFile("run1", deployPath, shipWorkflow)
	x := &execution{o: o, req: requestOf(r), run: r, sha: r.SHA}
	key, _ := h.cfg.ReleaseKey.Key()
	signed, err := key.Open(*x.req.Release)
	if err != nil {
		t.Fatalf("the release did not come through the store whole: %v", err)
	}
	x.release = signed
	if out, ok := x.spendRelease(t.Context()); !ok {
		t.Fatalf("spending it: %s", out.msg)
	}
	res, err := o.Execute(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	succeeded(t, res)
}

// A native runner and a docker one on the same labels: a released job goes to
// the one that isolates it, whichever the config names first. Without a
// release the first is taken, as ever, and the table decides.
func TestRelease_GoesToTheRunnerThatIsolates(t *testing.T) {
	for _, order := range [][]string{{"native", "docker"}, {"docker", "native"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			h := newReleaseHarness(t, "docker")
			h.runners = nil
			for _, name := range order {
				h.runners = append(h.runners, Runner{Name: name + "-1", Labels: []string{"linux"},
					Executor: &fakeExecutor{env: h.env, name: name}})
			}
			o := h.build()
			req := h.deploy("run1")
			req.Release = h.passkey.Release(h.intentFor(shipWorkflow).Text())
			res := h.start(o, req, shipWorkflow)
			succeeded(t, res)
			if res.Runner != "docker-1" {
				t.Errorf("it ran on %s", res.Runner)
			}
			res = h.start(o, h.deploy("run2"), jobWith())
			if want := map[string]protocol.RunState{"native": protocol.StateAwaitingApproval, "docker": protocol.StateSucceeded}[order[0]]; res.State != want {
				t.Errorf("a job without a release: %s (%s), want %s", res.State, res.ErrorMsg, want)
			}
		})
	}
}

// A release is no way in for a ref that no list has.
func TestRelease_IsNoWayInForARefThatNoListHas(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	app := h.cfg.Repos["app"]
	app.ReleaseRefs = nil
	o := h.build()
	req := h.deploy("run0")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).Text())
	held(t, h.harness, h.start(o, req, shipWorkflow), "is outside allowed_refs")

	app.RequireApprovalOtherwise = false
	req.ID = "run1"
	r, err := o.Admit(t.Context(), req, 0)
	if err != nil || r.State != protocol.StateRejected || r.ErrorCode != protocol.ErrInvalidRef {
		t.Errorf("a ref in no list: %s/%s %v", r.State, r.ErrorCode, err)
	}
}

// A132: a job that came with a release is the one its owner signed, or
// nothing, also on a ref where the same job without one would run.
func TestRelease_IsCheckedOnEveryRef(t *testing.T) {
	h := newReleaseHarness(t, "docker")
	o := h.build()
	onMain := func(id string) protocol.RunRequest {
		req := h.deploy(id)
		req.Ref, req.Event.Ref = "refs/heads/main", "refs/heads/main"
		return req
	}
	req := onMain("run1")
	req.Release = releasetest.New(t).Release("{}")
	refused(t, h, h.start(o, req, shipWorkflow), "not signed by the passkey pinned")

	req = onMain("run2")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).With("ref", "refs/heads/main").Text())
	succeeded(t, h.start(o, req, shipWorkflow))
	if env := h.env.executed()[0].Env; env["DEPLOY_KEY"] == "" || env["REPO_ONLY"] != "" || env["MACHINE_ONLY"] != "" {
		t.Errorf("a released job on main had %v", env)
	}
	if spec := h.env.runSpec(); spec.ToolCache != "" || !spec.OwnToolCache {
		t.Errorf("a released job on main shares the tool cache %q", spec.ToolCache)
	}

	h.exec.name, h.secret.asked, h.exec.prepared = "native", nil, 0
	req = onMain("run3")
	req.Release = h.passkey.Release(h.intentFor(shipWorkflow).With("ref", "refs/heads/main").With("approvalId", "another").Text())
	refused(t, h, h.start(o, req, shipWorkflow), "it needs a docker runner")
}

// main may have moved since the owner looked, so a released job's checkout
// step takes the commit that was signed and no other, trusted or not. And a
// ref in release_refs vouches for nobody else's checkout.
func TestRelease_ACheckoutTakesOnlyTheCommitThatWasSigned(t *testing.T) {
	const elsewhere = "5555555555555555555555555555555555555555"
	h := newReleaseHarness(t, "docker")
	h.source.commits = map[string]bool{elsewhere: false}
	h.source.containing = map[string][]string{elsewhere: {"refs/heads/main"}}
	file := strings.Replace(jobWith("environment: production"), "[{run: ./deploy.sh}]",
		"[{uses: actions/checkout@v4, with: {ref: '"+elsewhere+"'}}]", 1)
	req := h.deploy("run1")
	req.Release = h.passkey.Release(h.intentFor(file).Text())
	res := h.start(h.build(), req, file)
	if res.State != protocol.StateFailed || !strings.Contains(res.ErrorMsg, "not the commit this job was released for") {
		t.Errorf("a released job's checkout of main: %s (%s)", res.State, res.ErrorMsg)
	}

	policy := h.cfg.Repos["app"].Policy()
	policy.AllowedRefs = []string{"*"}
	if _, ok := registry.AdmitCheckout(elsewhere, h.source.sha, []string{fixRef}, policy); ok {
		t.Error("a ref in both lists vouched for a checkout")
	}
}
