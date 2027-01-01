package remote

import (
	"context"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

func selfUpdateCommand(id string, action protocol.SelfUpdateAction) protocol.Command {
	return protocol.NewSelfUpdateCommand(protocol.SelfUpdateRequest{ID: id, Action: action, Origin: protocol.Origin{Kind: "manual"}})
}

func (h *harness) answerUpdates(ack *protocol.Ack) {
	h.CP.mu.Lock()
	h.CP.updateAnswer = ack
	h.CP.mu.Unlock()
}

func (h *harness) updateAsks() int {
	h.CP.mu.Lock()
	defer h.CP.mu.Unlock()
	return len(h.CP.updateAsks)
}

func TestSelfUpdate_TheAgentAnswers(t *testing.T) {
	var got []protocol.SelfUpdateAction
	h := newHarness(t, func(o *harnessOptions) {
		o.selfUpdate = func(_ context.Context, req protocol.SelfUpdateRequest) error {
			got = append(got, req.Action)
			if req.Action == protocol.SelfUpdateOff {
				return &Refusal{Code: protocol.ErrUpdateOff, Msg: "on the machine itself"}
			}
			return nil
		}
	})
	h.AwaitConnected(t)
	h.CP.Command(selfUpdateCommand("u_now", protocol.SelfUpdateNow))
	if ack := ackFor(t, h, "u_now", 1); !ack.OK {
		t.Errorf("answered %+v", ack)
	}
	h.CP.Command(selfUpdateCommand("u_off", protocol.SelfUpdateOff))
	if ack := ackFor(t, h, "u_off", 1); ack.OK || ack.Code != protocol.ErrUpdateOff || ack.Error != "on the machine itself" {
		t.Errorf("answered %+v", ack)
	}
	if len(got) != 2 {
		t.Errorf("the agent was asked %v", got)
	}
	if _, err := h.DB.Get(t.Context(), "u_now"); err == nil {
		t.Error("it left a run")
	}
}

func TestSelfUpdate_AnAgentWithoutItRefuses(t *testing.T) {
	h := newHarness(t, nil)
	h.AwaitConnected(t)
	h.CP.Command(selfUpdateCommand("u_none", protocol.SelfUpdateNow))
	if ack := ackFor(t, h, "u_none", 1); ack.OK || ack.Code != protocol.ErrUpdateUnavailable {
		t.Errorf("answered %+v", ack)
	}
}

func TestMaySelfUpdate(t *testing.T) {
	h := newHarness(t, func(o *harnessOptions) {
		o.hello = &helloFrame{MachineID: "mch_test", Version: "2.19"}
		o.reqTimeout = 300 * time.Millisecond
	})
	h.AwaitConnected(t)
	awaitSessionHello(t, h, "2.19")

	h.answerUpdates(&protocol.Ack{OK: true})
	if ok, _, err := h.MaySelfUpdate(t.Context(), "v0.22.0"); !ok || err != nil {
		t.Errorf("a yes came back as %v, %v", ok, err)
	}
	h.answerUpdates(&protocol.Ack{Code: protocol.ErrUpdateHeld, Error: "mini goes first"})
	if ok, why, err := h.MaySelfUpdate(t.Context(), "v0.22.0"); ok || why != "mini goes first" || err != nil {
		t.Errorf("a not yet came back as %v, %q, %v", ok, why, err)
	}
	// Another refusal, or none at all, is no answer.
	h.answerUpdates(&protocol.Ack{Error: "something broke"})
	if ok, _, err := h.MaySelfUpdate(t.Context(), "v0.22.0"); ok || err == nil {
		t.Errorf("a refusal with no code came back as %v, %v", ok, err)
	}
	h.answerUpdates(nil)
	if ok, _, err := h.MaySelfUpdate(t.Context(), "v0.22.0"); ok || err == nil {
		t.Errorf("silence came back as %v, %v", ok, err)
	}
	if n := h.updateAsks(); n != 4 {
		t.Errorf("asked %d times", n)
	}
	if ok, _, err := h.MaySelfUpdate(t.Context(), "latest"); ok || err == nil {
		t.Errorf("asked about no release: %v, %v", ok, err)
	}

	h.CP.Partition()
	h.CP.Await(t, "the broker to notice", func() bool { return !h.Connected() })
	if ok, _, err := h.MaySelfUpdate(t.Context(), "v0.22.0"); ok || err == nil {
		t.Errorf("with no connection: %v, %v", ok, err)
	}
}

// A control plane from before 2.19 knows neither frame, and holds nobody back.
func TestSelfUpdate_AnOlderControlPlaneIsSentNothing(t *testing.T) {
	h := newHarness(t, func(o *harnessOptions) { o.hello = &helloFrame{MachineID: "mch_test", Version: "2.18"} })
	h.AwaitConnected(t)
	awaitSessionHello(t, h, "2.18")
	if ok, _, err := h.MaySelfUpdate(t.Context(), "v0.22.0"); !ok || err != nil {
		t.Errorf("%v, %v", ok, err)
	}
	if n := h.updateAsks(); n != 0 {
		t.Errorf("it was asked %d times", n)
	}
	status := &protocol.SelfUpdateStatus{Installer: protocol.SelfUpdateByLatem}
	if got := h.healthForPeer(protocol.MachineHealth{SelfUpdate: status}, "2.18"); got.SelfUpdate != nil {
		t.Error("its heartbeat says self_update")
	}
}

func TestSelfUpdate_TheHeartbeatSaysItFrom2_19(t *testing.T) {
	h := newHarness(t, func(o *harnessOptions) { o.hello = &helloFrame{MachineID: "mch_test", Version: "2.19"} })
	h.AwaitConnected(t)
	awaitSessionHello(t, h, "2.19")
	status := &protocol.SelfUpdateStatus{Installer: protocol.SelfUpdateByLatem}
	if got := h.healthForPeer(protocol.MachineHealth{SelfUpdate: status}, "2.19"); got.SelfUpdate == nil {
		t.Error("it left self_update out")
	}
}
