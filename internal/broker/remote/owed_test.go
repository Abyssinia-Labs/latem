package remote

import (
	"errors"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// These are A119's tests: a run's end that the control plane has not
// answered stays owed until it is answered, across the connection it failed
// on, a reconnect, and a restart.
//
// "Not answered" is what latem-cloud's gateway does with a report whose
// mutation throws: it logs the exception and writes no ack, so the agent's
// request times out. [controlPlane.ThrowUpdates] does the same. The incident
// was run rc78wfd4dn3gbtjs5qemp4rwy on 2026-12-09: `agent.report` threw on
// every report of its `failed`, and after the server was fixed nothing sent it
// again, so the control plane closed it `interrupted`.

// owedTimeout is the request timeout these tests use: an unanswered update
// costs this much real time, not DefaultRequestTimeout's thirty seconds.
const owedTimeout = 100 * time.Millisecond

// finishFailed moves a running run to failed in the store, as internal/run
// does before it reports, and returns the update it would report.
func finishFailed(t *testing.T, db *store.DB, runID string) protocol.Update {
	t.Helper()
	exit := 1
	finished := time.Now().UTC().Truncate(time.Millisecond)
	u := protocol.Update{
		State:      protocol.StateFailed,
		ExitCode:   &exit,
		ErrorCode:  protocol.ErrStep,
		ErrorMsg:   `step "test" exited 1`,
		FinishedAt: &finished,
	}
	if err := db.Transition(t.Context(), runID, protocol.StateFailed, u); err != nil {
		t.Fatalf("Transition to failed: %v", err)
	}
	return u
}

// connectedWith seeds a running run, connects, and waits until the control
// plane has that run's `running`, so that what follows is about its end only.
func connectedWith(t *testing.T, runID string, mutate func(*harnessOptions)) *harness {
	t.Helper()
	db := newStore(t)
	seedRun(t, db, runID, protocol.StateRunning)
	h := newHarnessOn(t, db, func(o *harnessOptions) {
		o.reqTimeout = owedTimeout
		if mutate != nil {
			mutate(o)
		}
	})
	h.AwaitConnected(t)
	h.AwaitResumes(t, 1)
	awaitNothingOwed(t, h)
	return h
}

func awaitNothingOwed(t *testing.T, h *harness) {
	t.Helper()
	h.CP.Await(t, "nothing owed to the control plane", func() bool {
		rows, err := h.DB.Unreported(t.Context(), store.BrokerRemote)
		return err == nil && len(rows) == 0
	})
}

// acceptedEnd returns the end the control plane recorded for runID, if any.
func acceptedEnd(h *harness, runID string) (protocol.Update, bool) {
	for _, u := range h.CP.Updates() {
		if u.RunID == runID && u.Update.State.IsTerminal() {
			return u.Update, true
		}
	}
	return protocol.Update{}, false
}

func resumeListing(r protocol.Resume, runID string) (protocol.RunResume, bool) {
	for _, run := range r.Runs {
		if run.RunID == runID {
			return run, true
		}
	}
	return protocol.RunResume{}, false
}

// TestOwedEnd_ServerThatThrowsIsAskedAgainOnTheSameConnection is the
// incident's own shape: the link stays up, the server throws on the first
// three reports of a run's end, then takes the fourth. Before A119 nothing
// sent it again until a reconnect that never came.
func TestOwedEnd_ServerThatThrowsIsAskedAgainOnTheSameConnection(t *testing.T) {
	const runID = "r_throws_three"
	h := connectedWith(t, runID, nil)
	handshakes := h.CP.Handshakes()

	h.CP.ThrowUpdates(3)
	u := finishFailed(t, h.DB, runID)
	err := h.Report(t.Context(), runID, u)
	if err == nil {
		t.Fatal("Report returned nil for an update the control plane never answered")
	}
	if errors.Is(err, errRefused) {
		t.Fatalf("an unanswered update was taken for a refusal: %v", err)
	}

	h.CP.Await(t, "the run's end to be accepted", func() bool {
		_, ok := acceptedEnd(h, runID)
		return ok
	})
	got, _ := acceptedEnd(h, runID)
	if got.State != protocol.StateFailed || got.ErrorCode != protocol.ErrStep ||
		got.ExitCode == nil || *got.ExitCode != 1 || got.ErrorMsg != u.ErrorMsg {
		t.Errorf("the control plane took %+v, want the whole failed update %+v", got, u)
	}
	if n := h.CP.Thrown(); n != 3 {
		t.Errorf("the control plane threw on %d reports, want 3", n)
	}
	if h.CP.Handshakes() != handshakes {
		t.Errorf("delivering it took a reconnect (%d handshakes, was %d); it must not need one",
			h.CP.Handshakes(), handshakes)
	}
	awaitNothingOwed(t, h)
	if h.pendingCount() != 0 {
		t.Errorf("%d transitions still remembered after the end was accepted", h.pendingCount())
	}

	// Sent again on §7.4's schedule, from the base.
	sched := h.Clock.Schedule()
	if len(sched) < 2 || sched[0] != time.Second || sched[1] != 2*time.Second {
		t.Errorf("the retries waited %v, want 1s then 2s first", sched)
	}
}

// TestOwedEnd_IsListedInResumeAndSentAfterAReconnect. A server that throws
// until after the link drops: the next resume lists the run in the state the
// agent holds — not leaving it out, which is what the control plane read as a
// machine that had lost the run — and the end is sent until it is taken.
func TestOwedEnd_IsListedInResumeAndSentAfterAReconnect(t *testing.T) {
	const runID = "r_throws_across_reconnect"
	h := connectedWith(t, runID, nil)

	h.CP.ThrowUpdates(-1)
	u := finishFailed(t, h.DB, runID)
	if err := h.Report(t.Context(), runID, u); err == nil {
		t.Fatal("Report returned nil for an update the control plane never answered")
	}
	h.CP.Await(t, "a retry on the same connection", func() bool { return h.CP.Thrown() >= 2 })

	resumes := len(h.CP.Resumes())
	h.CP.Partition()
	h.CP.Await(t, "the broker to notice the partition", func() bool { return !h.Connected() })
	h.CP.ThrowUpdates(2)
	h.CP.Heal()
	h.AwaitResumes(t, resumes+1)

	r := h.CP.Resumes()[resumes]
	listed, ok := resumeListing(r, runID)
	if !ok {
		t.Fatalf("the resume after the reconnect left out a run whose end is owed: %+v", r.Runs)
	}
	if listed.State != protocol.StateFailed {
		t.Errorf("the resume listed the run as %q, want the state the agent holds, failed", listed.State)
	}

	h.CP.Await(t, "the run's end to be accepted", func() bool {
		_, ok := acceptedEnd(h, runID)
		return ok
	})
	awaitNothingOwed(t, h)

	// Settled, it is not listed again.
	resumes = len(h.CP.Resumes())
	h.CP.Partition()
	h.CP.Await(t, "the broker to notice the partition", func() bool { return !h.Connected() })
	h.CP.Heal()
	h.AwaitResumes(t, resumes+1)
	if _, ok := resumeListing(h.CP.Resumes()[resumes], runID); ok {
		t.Error("a run whose end was accepted is still listed in resume")
	}
}

// TestOwedEnd_SurvivesARestart. The agent stops while the server is still
// throwing. The next agent has no memory of the report, only the store; it
// lists the run in its first resume and sends the end until it is taken.
func TestOwedEnd_SurvivesARestart(t *testing.T) {
	const runID = "r_throws_across_restart"
	first := connectedWith(t, runID, nil)

	first.CP.ThrowUpdates(-1)
	u := finishFailed(t, first.DB, runID)
	if err := first.Report(t.Context(), runID, u); err == nil {
		t.Fatal("Report returned nil for an update the control plane never answered")
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	second := newHarnessOn(t, first.DB, func(o *harnessOptions) {
		o.reqTimeout = owedTimeout
		o.throwUpdates = 2
	})
	second.AwaitResumes(t, 1)
	listed, ok := resumeListing(second.CP.Resumes()[0], runID)
	if !ok || listed.State != protocol.StateFailed {
		t.Fatalf("the first resume after a restart listed %+v (found %v), want the run as failed", listed, ok)
	}

	second.CP.Await(t, "the run's end to be accepted", func() bool {
		_, ok := acceptedEnd(second, runID)
		return ok
	})
	got, _ := acceptedEnd(second, runID)
	if got.ErrorCode != protocol.ErrStep || got.ExitCode == nil || *got.ExitCode != 1 {
		t.Errorf("after a restart the control plane took %+v; the row's error and exit code were lost", got)
	}
	if n := second.CP.Thrown(); n != 2 {
		t.Errorf("the control plane threw on %d reports after the restart, want 2", n)
	}
	awaitNothingOwed(t, second)
}

// TestOwedEnd_ARefusalSettlesIt. `ok: false` is the control plane's answer,
// and it ends the matter: the end is not sent again, not on this connection
// and not after a reconnect, and the resume does not list it.
func TestOwedEnd_ARefusalSettlesIt(t *testing.T) {
	const runID = "r_refused_end"
	h := connectedWith(t, runID, nil)

	h.CP.RefuseUpdates(true)
	u := finishFailed(t, h.DB, runID)
	err := h.Report(t.Context(), runID, u)
	if !errors.Is(err, errRefused) {
		t.Fatalf("Report = %v, want a refusal", err)
	}
	awaitNothingOwed(t, h)
	if h.pendingCount() != 0 {
		t.Errorf("a refused end is remembered for replay (%d pending)", h.pendingCount())
	}

	resumes := len(h.CP.Resumes())
	h.CP.Partition()
	h.CP.Await(t, "the broker to notice the partition", func() bool { return !h.Connected() })
	h.CP.Heal()
	h.AwaitResumes(t, resumes+1)
	if _, ok := resumeListing(h.CP.Resumes()[resumes], runID); ok {
		t.Error("a run whose end was refused is listed in resume")
	}
	// Nothing is left for the reconnect's replay or the retry to send: both
	// read only this memory and what the store says is unanswered.
	if rows, err := h.DB.Unreported(t.Context(), store.BrokerRemote); err != nil || len(rows) != 0 {
		t.Errorf("after a reconnect, Unreported = %+v, %v; a refused end would be sent again", rows, err)
	}
	if h.pendingCount() != 0 {
		t.Errorf("after a reconnect, %d transitions are remembered for replay", h.pendingCount())
	}
}
