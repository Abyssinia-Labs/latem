package remote

import (
	"context"
	"sync"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

func setupCommand(id string) protocol.Command {
	return protocol.NewSetupCommand(protocol.SetupRequest{ID: id, Tools: []string{"go"}, Origin: protocol.Origin{Kind: "manual"}})
}

func ackFor(t *testing.T, h *harness, runID string, n int) protocol.Ack {
	t.Helper()
	var out protocol.Ack
	h.CP.Await(t, "an answer to "+runID, func() bool {
		seen := 0
		for _, a := range h.CP.CommandAcks() {
			if a.RunID == runID {
				out, seen = a, seen+1
			}
		}
		return seen >= n
	})
	return out
}

// An agent that installs nothing says so with a code, and keeps no run.
func TestSetup_AnAgentWithoutItRefuses(t *testing.T) {
	h := newHarness(t, nil)
	h.AwaitConnected(t)
	h.CP.Command(setupCommand("s_none"))
	if ack := ackFor(t, h, "s_none", 1); ack.OK || ack.Code != protocol.ErrSetupOff {
		t.Errorf("answered %+v", ack)
	}
	if _, err := h.DB.Get(t.Context(), "s_none"); err == nil {
		t.Error("it left a run")
	}
}

// An id the machine has is answered as a repeated run is, and never asked of
// the agent twice.
func TestSetup_OneIDOnce(t *testing.T) {
	var (
		mu    sync.Mutex
		asked []string
		db    = newStore(t)
	)
	h := newHarness(t, func(o *harnessOptions) {
		o.db = db
		o.setup = func(ctx context.Context, req protocol.SetupRequest) error {
			mu.Lock()
			asked = append(asked, req.ID)
			mu.Unlock()
			if req.ID == "s_no" {
				return &Refusal{Code: protocol.ErrSetupBusy, Msg: "one runs already"}
			}
			return db.Create(ctx, store.Run{ID: req.ID, Job: store.SetupJob, State: protocol.StateQueued, OriginKind: "manual", Runner: "mac",
				Setup: &store.SetupRun{Tools: req.Tools}})
		}
	})
	h.AwaitConnected(t)
	h.CP.Command(setupCommand("s_twice"))
	if ack := ackFor(t, h, "s_twice", 1); !ack.OK {
		t.Fatalf("answered %+v", ack)
	}
	h.CP.Command(setupCommand("s_twice"))
	if ack := ackFor(t, h, "s_twice", 2); !ack.OK {
		t.Errorf("the second time: %+v", ack)
	}
	h.CP.Command(setupCommand("s_no"))
	if ack := ackFor(t, h, "s_no", 1); ack.OK || ack.Code != protocol.ErrSetupBusy || ack.Error != "one runs already" {
		t.Errorf("a refusal: %+v", ack)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 {
		t.Errorf("the agent was asked %q", asked)
	}
}

// What 2.14 added goes to no control plane from before it: that one refuses a
// field it does not know, and the whole frame with it.
func TestSetup_FieldsOnlyToAControlPlaneThatSays213(t *testing.T) {
	on := true
	for version, want := range map[string]bool{"2.12": false, "2.13": false, "2.14": true, "2.15": true, "": false} {
		h := newHarness(t, func(o *harnessOptions) { o.hello = &helloFrame{MachineID: "mch_test", Version: version} })
		h.AwaitConnected(t)
		h.AwaitResumes(t, 1)
		awaitSessionHello(t, h, version)
		if err := h.Heartbeat(t.Context(), protocol.MachineHealth{MachineID: "mch_test", InstallTools: &on}); err != nil {
			t.Fatal(err)
		}
		h.CP.Await(t, "a heartbeat", func() bool { return len(h.CP.Heartbeats()) > 0 })
		beats := h.CP.Heartbeats()
		if got := beats[len(beats)-1].InstallTools != nil; got != want {
			t.Errorf("hello %q: install_tools sent %v, want %v", version, got, want)
		}
		u := h.updateForPeer(protocol.Update{Tools: []protocol.ToolResult{{Name: "go", Result: protocol.ToolInstalled}}})
		if got := len(u.Tools) > 0; got != want {
			t.Errorf("hello %q: an update's tools sent %v, want %v", version, got, want)
		}
	}
}

// What a job lacked and got goes to a control plane that says 2.15 (A128).
func TestJobInstalls_OnlyToAControlPlaneThatSays215(t *testing.T) {
	update := protocol.Update{State: protocol.StateRunning, Runner: "mac",
		Installs: []protocol.JobInstall{{Name: "go", Result: protocol.ToolInstalled}}}
	for version, want := range map[string]bool{"2.12": false, "2.14": false, "2.15": true, "3.0": true, "": false} {
		h := newHarness(t, func(o *harnessOptions) { o.hello = &helloFrame{MachineID: "mch_test", Version: version} })
		h.AwaitConnected(t)
		h.AwaitResumes(t, 1)
		awaitSessionHello(t, h, version)
		if got := h.updateForPeer(update); (got.Installs != nil) != want || got.Runner != "mac" {
			t.Errorf("hello %q: sent %+v", version, got)
		}
	}
	if update.Installs == nil {
		t.Error("stripping for an old control plane wrote the caller's update")
	}
}
