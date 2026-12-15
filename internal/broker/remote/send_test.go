package remote

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// The tests of a frame's write and its caller's context.
//
// coder/websocket closes the whole connection when the context of a write ends
// while that write holds the connection, and it can take the connection with a
// context that has already ended: its lock is a select, and a select between
// a lock that is free and a context that is done picks either. A caller's
// context is the caller's business, so before this the agent's own heartbeat,
// whose context ends at the next beat, could cut the link mid-test with
// nothing said but "use of closed network connection".

// TestSend_AFrameWhoseCallerHasGivenUpIsNotWrittenAndTheLinkIsKept is how
// main's macos-15 job went red: the heartbeat loop gives each beat one
// interval, gathering the health spends some of it, and a beat whose deadline
// had passed by the time it was written closed the connection one time in
// four. Sixty-four of them left a connection standing by chance about once in
// a hundred million runs.
func TestSend_AFrameWhoseCallerHasGivenUpIsNotWrittenAndTheLinkIsKept(t *testing.T) {
	h := newHarness(t, nil)
	h.AwaitConnected(t)
	// Not only the resume: onConnect publishes the last health it holds, and
	// it must have read it before this test gives it one.
	h.AwaitOnConnect(t, 1)
	before := len(h.CP.Heartbeats())

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for range 64 {
		_ = h.Heartbeat(ended, protocol.MachineHealth{MachineID: "mch_ended"})
	}

	if err := h.Heartbeat(t.Context(), protocol.MachineHealth{MachineID: "mch_live"}); err != nil {
		t.Fatalf("a heartbeat whose caller is waiting: %v", err)
	}
	h.CP.Await(t, "the live heartbeat", func() bool {
		hb := h.CP.Heartbeats()
		return len(hb) > before && hb[len(hb)-1].MachineID == "mch_live"
	})

	if n := h.CP.Handshakes(); n != 1 {
		t.Errorf("%d handshakes; a frame whose caller had given up ended the connection", n)
	}
	if n := h.Narration.Count("control plane connection lost"); n != 0 {
		t.Errorf("the connection was lost %d time(s) to frames nobody was waiting for", n)
	}
	// The control plane reads in order, so every frame written before the live
	// one has arrived by now.
	if got := len(h.CP.Heartbeats()) - before; got != 1 {
		t.Errorf("%d heartbeats arrived; want only the live one, since nobody was waiting for the others", got)
	}
}

// TestSend_ACallerThatGivesUpMidWriteDoesNotEndTheConnection is the same
// failure with the frame already on its way: a control plane that is slow to
// read, and a caller that stops waiting while the agent's send buffer is full.
// The frame is finished rather than torn, so the connection carries on, and
// the caller's giving up costs it nothing but its own wait.
func TestSend_ACallerThatGivesUpMidWriteDoesNotEndTheConnection(t *testing.T) {
	// The default ping interval: the silence window is half a minute, far past
	// anything here, so only a caller's context could end the connection.
	h := newHarness(t, func(o *harnessOptions) { o.maxBuf = 1 << 30 })
	const runID = "r_slow"
	seedRun(t, h.DB, runID, protocol.StateRunning)
	h.AwaitConnected(t)
	// Not only the resume: onConnect publishes the last health it holds, and
	// it must have read it before this test gives it one.
	h.AwaitOnConnect(t, 1)
	before := len(h.CP.Heartbeats())

	h.CP.PauseNext()
	if err := h.Heartbeat(t.Context(), protocol.MachineHealth{MachineID: "mch_test"}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	h.CP.Await(t, "the control plane to stop reading", func() bool { return h.CP.Pauses() == 1 })

	sink, err := h.Logs(t.Context(), runID)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}

	// A quarter of a megabyte a write, which is one batch, up to 64 MB: past
	// what any loopback socket's buffers hold, so a write blocks.
	ctx, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	var written atomic.Uint64
	flooded := make(chan struct{})
	go func() {
		defer close(flooded)
		line := strings.Repeat("x", 4<<10)
		const perWrite = 64
		for seq := uint64(1); seq <= 256*perWrite && ctx.Err() == nil; seq += perWrite {
			batch := make([]protocol.LogFrame, 0, perWrite)
			for s := seq; s < seq+perWrite; s++ {
				batch = append(batch, protocol.LogFrame{
					RunID: runID, Seq: s, Stream: protocol.StreamStdout,
					At: time.Unix(0, int64(s)).UTC(), Line: fmt.Sprintf("%s %d", line, s),
				})
			}
			_ = sink.Write(ctx, batch)
			written.Store(seq + perWrite - 1)
		}
	}()
	awaitStuck(t, &written, flooded)

	giveUp()
	h.CP.ResumeReading()
	select {
	case <-flooded:
	case <-time.After(20 * time.Second):
		t.Fatal("the writer did not return after the control plane read again")
	}

	if err := h.Heartbeat(t.Context(), protocol.MachineHealth{MachineID: "mch_after"}); err != nil {
		t.Fatalf("Heartbeat after: %v", err)
	}
	h.CP.Await(t, "the heartbeat after", func() bool {
		hb := h.CP.Heartbeats()
		return len(hb) > before+1 && hb[len(hb)-1].MachineID == "mch_after"
	})

	if n := h.CP.Handshakes(); n != 1 {
		t.Errorf("%d handshakes; a caller that stopped waiting mid-write ended the connection", n)
	}
	if n := h.Narration.Count("control plane connection lost"); n != 0 {
		t.Errorf("the connection was lost %d time(s) to a caller that stopped waiting", n)
	}
}

// awaitStuck returns once the writer counting into n has stopped advancing:
// it is blocked on a send buffer the far side is not draining. There is no
// signal for that — the kernel says nothing — so this is the one wait here
// that watches for an absence, and it fails the test rather than guessing if
// the writer finishes instead.
func awaitStuck(t *testing.T, n *atomic.Uint64, finished <-chan struct{}) {
	t.Helper()
	const still = 4
	deadline := time.After(20 * time.Second)
	last, unchanged := n.Load(), 0
	for unchanged < still {
		select {
		case <-finished:
			t.Fatalf("the writer finished after %d frames without blocking; the control plane was not reading", n.Load())
		case <-deadline:
			t.Fatalf("the writer never stopped; at %d frames", n.Load())
		case <-time.After(50 * time.Millisecond):
		}
		if now := n.Load(); now != last {
			last, unchanged = now, 0
			continue
		}
		unchanged++
	}
}
