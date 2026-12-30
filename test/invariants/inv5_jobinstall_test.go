package invariants

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// INV-5 — nothing a pull request brings makes this machine install anything
// (A124, A128).
//
// A job on a branch that allowed_refs names may have a missing tool installed
// for it. Which of the two a run is, is git's to say and never the control
// plane's, so this is a real repository, a real mirror and a real agent, and
// a control plane that lies about each field it has.

const needsGoWorkflow = `on: [push, pull_request]
jobs:
  build:
    runs-on: [test]
    steps:
      - run: go build ./...
`

// emptyMachine is an executor whose steps find no tool at all.
type emptyMachine struct{ *recordingExecutor }

func (emptyMachine) AskTools(_ context.Context, _ bool, q []executor.ToolQuery) []executor.ToolAnswer {
	return make([]executor.ToolAnswer, len(q))
}

func TestINV5_NothingIsInstalledForAPullRequest(t *testing.T) {
	cp := newWire(t)
	rec := &installs{}
	m := newMachine(t, machineOptions{
		remoteURL: "ws" + strings.TrimPrefix(cp.srv.URL, "http"), installTools: true,
		allowedRefs: `["main", "refs/pull/*/merge"]`,
		mutate: func(o *agent.Options) {
			o.InstallTools = rec.install
			o.ProbeToolchains = func(context.Context, string) system.Toolchains {
				return system.Toolchains{Host: system.Host{OS: "macOS", Arch: "arm64"}}
			}
			next := o.NewExecutor
			o.NewExecutor = func(r *config.Runner, p config.Paths) (executor.Executor, error) {
				e, err := next(r, p)
				if err != nil {
					return nil, err
				}
				return emptyMachine{e.(*recordingExecutor)}, nil
			}
		},
	})
	path := ".github/workflows/go.yml"
	writeFile(t, filepath.Join(m.repo, path), needsGoWorkflow)
	git(t, m.repo, "add", "-A")
	git(t, m.repo, "commit", "-q", "-m", "a workflow that needs Go")
	main := git(t, m.repo, "rev-parse", "HEAD")
	// Pull request 7: its head is a commit of a fork's, on no branch here.
	git(t, m.repo, "checkout", "-q", "--detach")
	writeFile(t, filepath.Join(m.repo, "theirs"), "x")
	git(t, m.repo, "add", "-A")
	git(t, m.repo, "commit", "-q", "-m", "a stranger's")
	theirs := git(t, m.repo, "rev-parse", "HEAD")
	git(t, m.repo, "update-ref", "refs/pull/7/head", theirs)
	git(t, m.repo, "update-ref", "refs/pull/7/merge", theirs)
	git(t, m.repo, "checkout", "-q", "main")

	send := func(id, ref, sha, event string) {
		t.Helper()
		b, err := json.Marshal(protocol.NewRunCommand(protocol.RunRequest{
			ID: id, Repo: "app", Job: "build", Ref: ref, SHA: sha, Workflow: path, WorkflowRunID: "wr1", RunNumber: 1, RunAttempt: 1,
			Origin: protocol.Origin{Kind: "webhook", Actor: "octocat", RequestedAt: time.Now()},
			Event:  &protocol.Event{Name: event, Ref: ref, SHA: sha, Payload: []byte(`{}`)},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if ack, ok := cp.say(t, id, string(b)); !ok || !ack.OK {
			t.Fatalf("%s was refused at the transport: %+v", id, ack)
		}
	}
	ends := []protocol.RunState{protocol.StateSucceeded, protocol.StateFailed, protocol.StateRejected}

	for _, event := range []string{"push", "pull_request"} {
		for _, ref := range []string{"refs/pull/7/merge", "refs/pull/7/head"} {
			id := "r_" + event + "_" + filepath.Base(ref)
			send(id, ref, theirs, event)
			held := m.waitForState(t, id, 90*time.Second, append(ends, protocol.StateAwaitingApproval)...)
			if held.State != protocol.StateAwaitingApproval {
				t.Fatalf("%s: %s (%s)", id, held.State, held.ErrorMsg)
			}
			if _, err := agent.Approve(t.Context(), m.db, id, theirs, m.cfg.Agent.QueueTTL.Duration(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if r := m.waitForState(t, id, 90*time.Second, ends...); r.State != protocol.StateSucceeded {
				t.Fatalf("%s, approved: %s (%s)", id, r.State, r.ErrorMsg)
			}
		}
	}
	// Its commit, called main's.
	for _, event := range []string{"push", "pull_request"} {
		id := "r_lie_" + event
		send(id, "refs/heads/main", theirs, event)
		if r := m.waitForState(t, id, 90*time.Second, ends...); r.State != protocol.StateRejected || r.ErrorCode != protocol.ErrInvalidRef {
			t.Errorf("%s: %s %s (%s)", id, r.State, r.ErrorCode, r.ErrorMsg)
		}
	}
	if got := rec.seen(); len(got) != 0 {
		t.Fatalf("a pull request had %q installed", got)
	}

	// The positive control, last: the same job at main's commit gets its Go.
	send("r_main", "refs/heads/main", main, "push")
	if r := m.waitForState(t, "r_main", 90*time.Second, ends...); r.State != protocol.StateSucceeded {
		t.Fatalf("main: %s (%s)", r.State, r.ErrorMsg)
	}
	if got := rec.seen(); !slices.Equal(got, []string{"go"}) {
		log, _ := os.ReadFile(filepath.Join(m.cfg.Paths.Logs, "r_main.log"))
		t.Fatalf("main had %q installed, want go: nothing above proves anything without it\n%s", got, log)
	}
}
