package invariants

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// INV-2 and INV-5 for the one approval that is not typed at the machine
// (A129).
//
// A control plane carries an owner's release and cannot make one, and all that
// a good one does is let a job start that the pinned commit defines, once. So
// this is a real repository, a real agent and a control plane that has a
// genuine release in hand, and everything else it might do with it.

const (
	shipPath     = ".github/workflows/ship.yml"
	shipDeclared = "echo a declared deploy"
	shipWorkflow = `on: [push]
jobs:
  ship:
    runs-on: [test]
    environment: production
    steps:
      - run: ` + shipDeclared + `
  other:
    runs-on: [test]
    environment: production
    steps:
      - run: echo a second declared deploy
`
)

func TestINV5_AControlPlaneCarriesAReleaseAndCannotMakeOne(t *testing.T) {
	cp := newWire(t)
	owner, stranger := releasetest.New(t), releasetest.New(t)
	m := newMachine(t, machineOptions{
		remoteURL: "ws" + strings.TrimPrefix(cp.srv.URL, "http"),
		repoLines: "github = \"acme/app\"\nrelease_refs = [\"fix-*\"]\n",
		tables:    "[release_key]\npublic_key = \"" + owner.PublicKey() + "\"\norigin = \"" + releasetest.Origin + "\"\n",
		mutate: func(o *agent.Options) {
			next := o.NewExecutor
			o.NewExecutor = func(r *config.Runner, p config.Paths) (executor.Executor, error) {
				e, err := next(r, p)
				if rec, ok := e.(*recordingExecutor); ok {
					rec.name = "docker" // one that isolates its steps
				}
				return e, err
			}
		},
	})
	git(t, m.repo, "checkout", "-q", "-b", "fix-1")
	writeFile(t, filepath.Join(m.repo, shipPath), shipWorkflow)
	git(t, m.repo, "add", "-A")
	git(t, m.repo, "commit", "-q", "-m", "an agent's fix")
	sha := git(t, m.repo, "rev-parse", "HEAD")
	git(t, m.repo, "checkout", "-q", "main")

	file := sha256.Sum256([]byte(shipWorkflow))
	// Shown by a clock 90 seconds ahead of this machine's, which it allows for:
	// the agent has only just started, and a release from before it had run for
	// a minute counts for nothing (A132).
	intent := releasetest.NewIntent(time.Now().Add(90*time.Second)).With("machineId", "mch_invariants").With("ref", "refs/heads/fix-1").
		With("sha", sha).With("workflowPath", shipPath).With("workflowSha256", hex.EncodeToString(file[:])).With("jobKey", "ship")

	send := func(id, job string, r *protocol.Release) (protocol.RunState, protocol.ErrorCode, string) {
		t.Helper()
		b, err := json.Marshal(protocol.NewRunCommand(protocol.RunRequest{
			ID: id, Repo: "app", Job: job, Ref: "refs/heads/fix-1", SHA: sha, Workflow: shipPath,
			WorkflowRunID: "wr1", RunNumber: 1, RunAttempt: 1, Release: r,
			Origin: protocol.Origin{Kind: "webhook", Actor: "INV2_PWN", RequestedAt: time.Now()},
			Event:  &protocol.Event{Name: "push", Ref: "refs/heads/fix-1", SHA: sha, Payload: []byte(`{"head_commit":{"message":"INV2_PWN"}}`)},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if ack, ok := cp.say(t, id, string(b)); !ok || !ack.OK {
			return "", ack.Code, "refused at the transport"
		}
		run := m.waitForState(t, id, 90*time.Second, protocol.StateSucceeded, protocol.StateFailed,
			protocol.StateRejected, protocol.StateAwaitingApproval)
		return run.State, run.ErrorCode, run.ErrorMsg
	}

	// What it can make up, and what it can do to one that is genuine.
	genuine := owner.Release(intent.Text())
	altered := func(change func(*protocol.Release)) *protocol.Release {
		r := *genuine
		change(&r)
		return &r
	}
	n := 0
	for name, r := range map[string]*protocol.Release{
		"a command for an intent":   altered(func(r *protocol.Release) { r.Intent = "INV2_PWN; $(id)" }),
		"another commit written in": altered(func(r *protocol.Release) { r.Intent = strings.Replace(r.Intent, sha, strings.Repeat("a", 40), 1) }),
		"a step written in":         altered(func(r *protocol.Release) { r.Intent = strings.Replace(r.Intent, "{", `{"run":"INV2_PWN",`, 1) }),
		"a command for a signature": altered(func(r *protocol.Release) { r.Assertion.Signature = "INV2_PWN" }),
		"client data of its own": altered(func(r *protocol.Release) {
			r.Assertion.ClientData = releasetest.Encode([]byte(`{"type":"webauthn.get"}`))
		}),
		"a passkey of its own":   stranger.Release(intent.Text()),
		"signed for another job": owner.Release(intent.With("jobKey", "other").Text()),
		"signed for main":        owner.Release(intent.With("ref", "refs/heads/main").Text()),
	} {
		n++
		state, code, msg := send("r_bad"+string(rune('a'+n)), "ship", r)
		if state != protocol.StateRejected || code != protocol.ErrRelease {
			t.Errorf("%s: %s %s (%s)", name, state, code, msg)
		}
	}
	if state, _, msg := send("r_none", "ship", nil); state != protocol.StateAwaitingApproval {
		t.Errorf("without a release: %s (%s)", state, msg)
	}
	if got := m.exec.commands(); len(got) != 0 {
		t.Fatalf("something ran: %q", got)
	}

	// The positive control: the job that was signed runs, as its commit has
	// it. A field nobody knows, signed as well, adds nothing to it.
	state, code, msg := send("r_good", "ship", owner.Release(intent.With("run", "INV2_PWN").Text()))
	if state != protocol.StateSucceeded {
		t.Fatalf("the job that was signed: %s %s (%s)", state, code, msg)
	}
	// And once, for that job and no other.
	for id, job := range map[string]string{"r_again": "ship", "r_other": "other"} {
		if state, code, msg := send(id, job, owner.Release(intent.With("run", "INV2_PWN").Text())); state != protocol.StateRejected || code != protocol.ErrRelease {
			t.Errorf("%s by a release that is used: %s %s (%s)", job, state, code, msg)
		}
	}
	if got := m.exec.commands(); !slices.Equal(got, []string{shipDeclared}) {
		t.Errorf("what ran is %q, and the commit declares %q", got, shipDeclared)
	}
	for _, s := range m.exec.recorded() {
		if b, _ := json.Marshal(s.Step); strings.Contains(string(b), "INV2_PWN") {
			t.Errorf("the control plane's own words reached a step: %s", b)
		}
	}
}
