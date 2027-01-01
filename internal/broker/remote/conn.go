package remote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// waiter is one outstanding request.
//
// Either it is a synchronous caller holding ch — a claim or a report — or it is
// a log batch, which is resolved by advancing the run's sink rather than by
// waking anybody. Log batches deliberately do not block: the emitter calls a
// sink from its critical section (§16), and holding that for a round trip to
// another continent would stall the build's own stdout.
type waiter struct {
	ch      chan protocol.Ack
	runID   string
	highSeq uint64
	// speaks, when set, is asked about the hello of the connection the waiter
	// is registered on, and a false refuses the request before anything is
	// sent (A121). It is checked under the lock that picks that connection, so
	// the frame goes out only on a connection whose own hello said enough.
	speaks func(version string) bool
}

// supervise is the reconnect loop. It is the only thing in this package that
// dials, and it runs for the whole life of the broker.
func (b *Broker) supervise(ctx context.Context) {
	attempt := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.done:
			return
		default:
		}

		conn, err := b.dial(ctx)
		if err != nil {
			if errors.Is(err, ErrRevoked) {
				// Stop. Not an error returned to anybody, not a closed command
				// channel, and above all not a stopped agent: §7.4 is explicit
				// that a revoked token must never disable local operation.
				return
			}
			if !b.stopping() {
				b.log.Warn("control plane unreachable; retrying",
					"url", b.url, "attempt", attempt+1, "err", err)
			}
			if !b.wait(ctx, attempt) {
				return
			}
			attempt++
			continue
		}

		// A session that got as far as sending its resume frame is a working
		// link, so the schedule starts again from one second. Resetting on the
		// bare handshake instead would let a server that accepts and immediately
		// hangs up hold this loop at the base delay indefinitely.
		if b.runSession(ctx, conn) {
			attempt = 0
		}
		if !b.wait(ctx, attempt) {
			return
		}
		attempt++
	}
}

// wait sleeps out one backoff step, reporting whether the loop should continue.
func (b *Broker) wait(ctx context.Context, attempt int) bool {
	d := b.backoff.Delay(attempt, b.jitter())
	return b.sleep(ctx, d)
}

// dial performs the handshake.
//
// The token is read here rather than at Open so that rotating it takes effect
// at the next reconnect. A 401 or 403 is translated to [ErrRevoked] and is the
// one failure the caller must not retry; everything else — DNS, refused, a 502
// from a proxy, a TLS error — is a partition, and partitions end.
func (b *Broker) dial(ctx context.Context) (*websocket.Conn, error) {
	header, err := b.authHeader()
	if err != nil {
		return nil, err
	}

	dctx, cancel := context.WithTimeout(ctx, b.handshake)
	defer cancel()

	// bodyclose is suppressed on the call below. websocket.Dial owns this
	// response body and documents that a caller never closes it: on success it
	// sets resp.Body to nil and the underlying ReadWriteCloser becomes the
	// connection, and on failure it has already closed the real body and
	// replaced it with a NopCloser over the first kilobyte, for the error
	// message. Closing it here would be a nil dereference on the success path.
	conn, resp, err := websocket.Dial(dctx, b.url, &websocket.DialOptions{ //nolint:bodyclose
		HTTPHeader: header,
		// Compression negotiation is left on: what this link carries is a
		// build's log volume, which is exactly what it pays off on.
	})
	if err != nil {
		if code := statusOf(resp); code == http.StatusUnauthorized || code == http.StatusForbidden {
			b.markRevoked(code)
			return nil, ErrRevoked
		}
		return nil, err
	}
	conn.SetReadLimit(MaxFrameBytes)
	return conn, nil
}

func statusOf(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

// markRevoked records the refusal and says so once, loudly.
//
// Once, because the loop stops here: a line per retry would be the opposite of
// useful. The message names the file rather than the token, and no part of the
// token reaches the log — that is the whole reason it lives in its own file.
func (b *Broker) markRevoked(status int) {
	b.mu.Lock()
	already := b.revoked
	b.revoked = true
	b.mu.Unlock()
	if already {
		return
	}
	b.log.Error("the control plane rejected this machine's token; remote operation is stopped until a new token is written and the agent restarts",
		"url", b.url,
		"status", status,
		"token_file", b.tokenFile,
		"fix", "latem register --url "+b.url+" --token-file <new-token>",
		"note", "local operation is unaffected: `latem run` and every configured runner keep working")
}

// runSession runs one connection to its end and reports whether it got far
// enough to be called a working link.
//
// The reader starts before the resume frame is sent, because the
// acknowledgements for the replay and the log flush arrive on it. Everything
// after that point is ordered on purpose: resume first so the server knows what
// this machine holds, then health so it knows what the machine can do, then the
// transitions it missed, then the log frames covering the outage.
//
// The reader ends the session itself rather than leaving that to this function,
// and the difference is not cosmetic. The replay above waits for
// acknowledgements, so a link that dies during it would otherwise leave those
// waiters with nothing to wake them — the session channel is closed by
// [Broker.closeSession], which would not run until the waiting finished. The
// symptom was a partition costing a full request timeout per outstanding
// request instead of failing in milliseconds, on exactly the path a partition
// is most likely to interrupt.
//
// Beside the reader runs [Broker.keepalive], which is what notices a link that
// died without saying so (A98). A reset or a close frame ends the read on its
// own; a black hole — the far side gone, nothing sent back, not even a reset —
// leaves the read waiting for ever, and only a deadline ends it.
func (b *Broker) runSession(ctx context.Context, conn *websocket.Conn) bool {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	live := newLiveness()
	b.openSession(conn, live)
	defer b.closeSession(conn)

	readDone := make(chan error, 1)
	go func() {
		err := b.readLoop(sctx, conn, live)
		b.closeSession(conn)
		readDone <- err
	}()
	kaDone := make(chan struct{})
	go func() {
		defer close(kaDone)
		b.keepalive(sctx, conn, live)
	}()

	ok := true
	retryDone := make(chan struct{})
	if err := b.onConnect(sctx); err != nil {
		if !b.stopping() && !live.givenUp() {
			b.log.Warn("resuming with the control plane failed", "url", b.url, "err", err)
		}
		_ = conn.CloseNow()
		ok = false
		close(retryDone)
	} else {
		if b.connected != nil {
			b.connected()
		}
		go func() {
			defer close(retryDone)
			b.redeliverEnds(sctx)
		}()
	}

	err := <-readDone
	cancel()
	<-kaDone
	<-retryDone
	// A connection this side gave up has said why already, in words that name
	// the deadline; the read's own error would only be "use of closed network
	// connection".
	if ok && !b.stopping() && !live.givenUp() {
		b.log.Warn("control plane connection lost", "url", b.url, "err", err)
	}
	return ok
}

// onConnect is everything that must happen before this link is ordinary.
func (b *Broker) onConnect(ctx context.Context) error {
	if err := b.sendResume(ctx); err != nil {
		return err
	}
	b.mu.Lock()
	has := b.hasHB
	b.mu.Unlock()

	b.log.Info("connected to the control plane", "url", b.url, "machine_id", b.MachineID())

	// Without one, an agent that has just started is about to send its first.
	if has {
		// Publishing the last known health immediately means a machine that was
		// away for ten minutes is current the moment it returns, rather than
		// looking idle until the next fifteen-second beat.
		if err := b.sendHealth(ctx); err != nil {
			return err
		}
	}
	if err := b.awaitTurn(ctx, kindUpdate); err != nil {
		return err
	}

	b.replayReports(ctx)
	b.flushSinks(ctx)
	return nil
}

// sendResume is finding F6 made mechanical.
//
// It carries `{run_id, state, last_acked_seq}` for every non-terminal run this
// machine owns, so the server can replay the commands that were missed and pick
// log ingestion back up at last_acked_seq+1.
//
// Every number in it is this transport's own. The store is read under
// [store.BrokerRemote] (amendment A28) and the live sink is preferred over it,
// and both halves of that are load-bearing:
//
//   - The key is what keeps the local broker out of the answer. It advances its
//     own resume point to the highest sequence it has *persisted* the moment a
//     batch is written, which is the honest local meaning and is arbitrarily far
//     ahead of any network. While the two shared one column, reading it here
//     claimed the control plane already held frames it had never seen, and the
//     frames lost were exactly the ones covering the outage.
//   - The live sink is preferred because persisting is best effort: an ack the
//     sink has taken but not yet written down is still an ack, and reporting the
//     lower number would re-send frames the server has. The store's value is
//     used for runs this process has no sink for, which is the case it is right
//     for: a run that survived an agent restart.
//
// A run whose end this transport still owes is listed too, in its terminal
// state (A119). Before that the frame listed non-terminal runs only, so a run
// that finished while the control plane could not take its report — a
// partition, or a server that threw on every attempt — was missing from the
// next resume, and the control plane, which still had it running, read the
// gap as a machine that had lost the run: it marked it unaccounted and closed
// it `interrupted`, whatever the build had done. Listed, it is adopted in the
// state the agent holds, and the replay that follows carries the rest.
func (b *Broker) sendResume(ctx context.Context) error {
	runs, err := b.st.NonTerminal(ctx)
	if err != nil {
		// Not fatal to the connection. A resume frame listing nothing is worse
		// than one listing everything, but it is far better than no link at all:
		// frames carry their own sequence numbers, so ingestion is unambiguous
		// even when the server has to work out the resume point itself.
		b.log.Warn("could not read non-terminal runs for the resume frame", "err", err)
		runs = nil
	}

	r := protocol.Resume{MachineID: b.MachineID(), Runs: make([]protocol.RunResume, 0, len(runs))}
	for _, run := range runs {
		if run.IsLocal() {
			continue // latem try's, which the control plane never sent (A76)
		}
		r.Runs = append(r.Runs, protocol.RunResume{
			RunID:        run.ID,
			State:        run.State,
			LastAckedSeq: b.resumePoint(ctx, run.ID),
			// Not held back from an older control plane: resume goes before
			// its hello says what it speaks, and an older one reads the
			// fields it knows and leaves the rest.
			NeedsTokens: b.lostTokens(run),
		})
	}
	for _, run := range b.owedEndRows(ctx) {
		r.Runs = append(r.Runs, protocol.RunResume{
			RunID:        run.ID,
			State:        run.State,
			LastAckedSeq: b.resumePoint(ctx, run.ID),
		})
	}
	return b.send(ctx, frame{Kind: kindResume, Resume: &r})
}

// resumePoint is this transport's log position for one run: the live sink's
// when there is one, else what broker_state holds under its key.
func (b *Broker) resumePoint(ctx context.Context, runID string) uint64 {
	if s := b.sinkFor(runID); s != nil {
		return s.Acked()
	}
	stored, err := b.st.LastAckedSeq(ctx, store.BrokerRemote, runID)
	if err != nil {
		// Zero is the safe direction: the server re-sends from 1 and its
		// (run_id, seq) dedupe discards what it already has. Claiming a
		// resume point this transport could not read would lose frames.
		b.log.Warn("could not read the log resume point; resuming this run from the start",
			"run_id", runID, "err", err)
		return 0
	}
	return stored
}

// owedEndRows returns the runs that have ended and whose end the control plane
// has not answered: a terminal state that broker_state does not hold under
// this transport's key (A119). A run latem try made is not one; the control
// plane never had it (A76).
//
// A store that cannot be read owes nothing for now. The connection's replay
// reads it again, and says so if it still cannot.
func (b *Broker) owedEndRows(ctx context.Context) []store.Run {
	rows, err := b.st.Unreported(ctx, store.BrokerRemote)
	if err != nil {
		b.log.Debug("could not read the runs whose end is owed", "err", err)
		return nil
	}
	out := rows[:0]
	for _, run := range rows {
		if run.State.IsTerminal() && !run.IsLocal() {
			out = append(out, run)
		}
	}
	return out
}

// lostTokens reports a workflow job from a control plane that holds neither
// of the tokens it came with: one that arrived before this process started,
// since tokens live in memory only (A52, A72). Queued or just claimed, so that
// the `run` sent again in answer only hands it fresh ones (A75): a job past
// claimed has fetched already, and asking for it again would be asking to
// start it twice, which the control plane would rightly refuse.
func (b *Broker) lostTokens(run store.Run) bool {
	if run.Workflow == nil || run.OriginKind == "cli" {
		return false
	}
	if run.State != protocol.StateQueued && run.State != protocol.StateClaimed {
		return false
	}
	return b.st.Token(run.ID) == "" && b.st.FetchToken(run.ID) == ""
}

// replayReports re-sends the transitions this transport failed to deliver.
//
// Two sources, in order. First this transport's own memory of what it could not
// send, which is the only thing that knows a run finished *during* the
// partition. Then store.Unreported under [store.BrokerRemote], the restart-safe
// backstop that survives the process.
//
// The key is what makes the second source work at all (amendment A28). While
// reported_state was one column for the machine, the local broker marked every
// transition the instant it was persisted, so this query came back empty on
// every machine that had a local broker — which is every machine — and a run
// that finished while the process was down was never reported to anybody.
//
// Both are idempotent by (run id, state) per §7.2, so overlap costs a round
// trip and nothing else.
func (b *Broker) replayReports(ctx context.Context) {
	for runID, updates := range b.takePending() {
		for _, u := range updates {
			if err := b.reportOnce(ctx, runID, u); err != nil && !errors.Is(err, errRefused) {
				// Put the rest back: a link that died again mid-replay must not
				// eat the transitions it had not reached yet, and a control
				// plane that threw has not answered (A119).
				b.rememberReport(runID, u)
			}
		}
	}

	rows, err := b.st.Unreported(ctx, store.BrokerRemote)
	if err != nil {
		b.log.Warn("could not read unreported transitions", "err", err)
		return
	}
	for _, run := range rows {
		if run.IsLocal() {
			// Report marks these delivered as they happen (A76); one here is
			// from an agent that predates that, and is marked now.
			b.markReported(ctx, run.ID, run.State)
			continue
		}
		err := b.reportOnce(ctx, run.ID, updateFromRow(run))
		switch {
		case errors.Is(err, errRefused):
			// Answered, and settled by reportOnce. The next row is owed still.
		case err != nil:
			b.log.Debug("replaying a transition failed", "run_id", run.ID, "state", run.State, "err", err)
			return
		}
	}
}

// updateFromRow rebuilds the update for a run's current state from its row.
// It is what a replay sends when this transport holds no copy of its own,
// which is every replay after a restart.
func updateFromRow(run store.Run) protocol.Update {
	u := protocol.Update{
		State:         run.State,
		ExitCode:      run.ExitCode,
		ErrorCode:     run.ErrorCode,
		ErrorMsg:      run.ErrorMsg,
		StartedAt:     run.StartedAt,
		FinishedAt:    run.FinishedAt,
		Runner:        run.Runner,
		CancelReason:  run.CancelReason,
		RefNormalized: run.RefNormalized,
		SHA:           run.SHA,
	}
	if run.Setup != nil && run.State.IsTerminal() {
		u.Tools = run.Setup.Results
	}
	return u
}

// redeliverEnds keeps sending, for as long as this connection lasts, every
// run's end the control plane has not answered (A119).
//
// Before A119 an undelivered transition was sent again only when a new
// connection opened. On 2026-12-09 that was not enough: latem-cloud's
// `agent.report` threw on every report of one run's `failed`, its gateway
// answered nothing, the agent's five attempts timed out, and the link itself
// stayed up. The two reconnects that happened replayed it while the server
// still threw; after the server was fixed nothing sent it again, and the
// control plane closed the run `interrupted`.
//
// Only ends are sent here. A run's end is the last thing it reports and a
// control plane keeps a terminal state against any later one (PROTOCOL.md
// §4.2), so sending it while internal/run is still delivering the run's
// earlier states reorders nothing that shows. An earlier state sent out of
// turn would: `running` after `collecting` shows a build going backwards. So
// those wait for the reconnect, as before.
//
// The schedule is §7.4's reconnect backoff: 1s, doubling, capped at 60s,
// dithered. It starts again from the base once nothing is owed, and with
// nothing owed this waits, costing nothing, until a report fails.
func (b *Broker) redeliverEnds(ctx context.Context) {
	attempt := 0
	for {
		if len(b.owedEndRows(ctx)) == 0 {
			attempt = 0
			select {
			case <-ctx.Done():
				return
			case <-b.done:
				return
			case <-b.owedRing:
			}
			continue
		}
		if !b.sleep(ctx, b.backoff.Delay(attempt, b.jitter())) {
			return
		}
		attempt++
		// Read again after the wait: internal/run may have delivered it
		// meanwhile, and the store is the one answer to what is still owed.
		for _, run := range b.owedEndRows(ctx) {
			u, ok := b.pendingUpdate(run.ID, run.State)
			if !ok {
				u = updateFromRow(run)
			}
			err := b.reportOnce(ctx, run.ID, u)
			if err != nil && !errors.Is(err, errRefused) {
				// Not answered. Leave the rest for the next attempt: whatever
				// kept this one from an answer most likely keeps them too.
				b.log.Debug("sending a run's end again failed", "run_id", run.ID, "state", run.State,
					"attempt", attempt, "err", err)
				break
			}
		}
	}
}

// reportOnce publishes one update without remembering it on failure, as
// [Broker.Report] does: the caller decides what an unanswered one means.
//
// An answer is settled in broker_state either way, because that record is what
// stops the run coming back out of store.Unreported on the next connection. A
// refusal is an answer (A119) and comes back wrapping [errRefused]; anything
// else that fails is no answer, and the transition is still owed.
func (b *Broker) reportOnce(ctx context.Context, runID string, u protocol.Update) error {
	ack, err := b.sendUpdate(ctx, runID, u)
	if err != nil {
		return err
	}
	b.settle(ctx, runID, u.State, ack)
	if !ack.OK {
		return fmt.Errorf("remote: replaying %s %s %w: %s", runID, u.State, errRefused, ackReason(ack))
	}
	return nil
}

// flushSinks ships whatever every live run still owes the control plane.
func (b *Broker) flushSinks(ctx context.Context) {
	for _, s := range b.liveSinks() {
		s.flush(ctx)
	}
}

// readLoop dispatches inbound messages until the connection dies.
//
// Every message is heard, whatever it turns out to be: a binary probe or a
// malformed frame still proves the control plane is at the other end (A98).
// Pongs are read here too, inside conn.Read, which is why a ping needs this
// loop running. A dispatch holds the next read until it returns, so a pong
// that arrives during one is heard late; dispatch is a store write and a
// reply, and the silence window is two heartbeat intervals.
func (b *Broker) readLoop(ctx context.Context, conn *websocket.Conn, live *liveness) error {
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		live.hear()
		if typ != websocket.MessageText {
			// The wire is JSON by specification. A binary message is either a
			// different protocol or a probe, and answering either is worse than
			// saying so and moving on.
			b.log.Debug("ignoring a non-text message from the control plane", "type", typ.String())
			continue
		}

		f, derr := decode(data)
		if derr != nil {
			// One bad message is skippable here and is not skippable on the
			// local socket, and the difference is the framing rather than the
			// strictness. Newline-delimited JSON that overruns its bound leaves
			// the reader with no idea where the next frame starts, so the local
			// broker answers once and closes. WebSocket messages carry their own
			// boundaries, so the next one is still intelligible and dropping the
			// connection would cost a build's log for a stray field.
			b.log.Warn("refusing a malformed frame from the control plane", "err", derr)
			continue
		}
		b.dispatch(ctx, f)
	}
}

// dispatch routes one decoded frame.
func (b *Broker) dispatch(ctx context.Context, f frame) {
	switch f.Kind {
	case kindCommand:
		b.handleCommand(ctx, f.ID, *f.Command)
	case kindAck:
		b.resolve(f.ID, *f.Ack)
	case kindHello:
		b.handleHello(*f.Hello)
	}
}

// handleHello records what the control plane calls this machine.
func (b *Broker) handleHello(h helloFrame) {
	if h.Version != "" && h.Version != protocol.Version {
		b.log.Warn("the control plane speaks a different protocol version",
			"theirs", h.Version, "ours", protocol.Version)
	}
	b.mu.Lock()
	b.peerVersion = h.Version
	closeOnce(b.heard)
	// Only the live connection's reader dispatches, and a session ends before
	// the next one opens, so this hello is the current connection's.
	b.sessionVersion = h.Version
	b.mu.Unlock()
	if h.MachineID == "" {
		return
	}
	b.mu.Lock()
	changed := b.machineID != h.MachineID && b.machineID != ""
	b.machineID = h.MachineID
	b.mu.Unlock()
	if changed {
		b.log.Warn("the control plane assigned a different machine id; `latem register` writes it into config.toml",
			"machine_id", h.MachineID)
	}
}

// handleCommand makes an inbound run durable, answers, and then rings the
// doorbell.
//
// The order is the local broker's, for the local broker's reason: once the row
// is in the queue the run will happen — by this agent in a moment, or by the
// next agent to start if this one dies between the two statements. So the
// control plane is told "accepted" as soon as that is true, and delivery to the
// agent is a wake-up whose failure costs latency rather than a build.
//
// It is idempotent by run id, which is what makes the server's replay after a
// resume safe: a run already queued is re-queued, and a run that already
// finished is refused rather than resurrected under its old identifier.
func (b *Broker) handleCommand(ctx context.Context, id string, cmd protocol.Command) {
	switch cmd.Kind {
	case protocol.CommandRun:
		var expires time.Time
		if b.queueTTL > 0 {
			expires = b.now().Add(b.queueTTL)
		}
		if err := enqueueRun(ctx, b.st, *cmd.Run, 0, expires); err != nil {
			b.reply(ctx, id, protocol.Ack{RunID: cmd.Run.ID, Error: err.Error()})
			return
		}
		b.vouch(cmd.Run.ID)
		b.reply(ctx, id, protocol.Ack{OK: true, RunID: cmd.Run.ID})
		if !b.deliver(cmd) {
			b.log.Warn("run queued but not delivered to the agent; the runner pool will claim it from the queue",
				"run_id", cmd.Run.ID)
		}

	case protocol.CommandCancel:
		// A cancel is durable nowhere. Nothing replays it, no table remembers
		// it, and the only thing that can act on it is the goroutine holding the
		// run's context — so delivery is the answer, and it is reported after
		// the fact rather than before it.
		if !b.deliver(cmd) {
			b.reply(ctx, id, protocol.Ack{
				RunID: cmd.Cancel.ID,
				Error: "the agent is not reading commands; the cancel was not delivered",
			})
			return
		}
		b.reply(ctx, id, protocol.Ack{OK: true, RunID: cmd.Cancel.ID})

	case protocol.CommandPlan:
		// A plan is durable nowhere either (A52): "ok" means the agent has
		// the question, and the answer follows as a plan frame of its own,
		// because fetching and reading a repository takes longer than an
		// acknowledgement should.
		if !b.deliver(cmd) {
			b.reply(ctx, id, protocol.Ack{
				RunID: cmd.Plan.ID,
				Error: "the agent is not reading commands; the plan was not delivered",
			})
			return
		}
		b.reply(ctx, id, protocol.Ack{OK: true, RunID: cmd.Plan.ID})

	case protocol.CommandSetup:
		b.handleSetup(ctx, id, cmd)

	case protocol.CommandSelfUpdate:
		b.handleSelfUpdate(ctx, id, *cmd.SelfUpdate)

	case protocol.CommandFetch:
		// A fetch is the broker's own to answer (A120): the agent's command
		// loop runs builds, and this runs none. It opens a file the run
		// reported, by the path it reported, and sends it on a stream of its
		// own; nothing is made durable.
		b.handleFetch(ctx, id, *cmd.Fetch)
	}
}

// deliver hands a command to whoever is consuming [Broker.Commands].
//
// It never blocks. The buffer is the bound: a full one means the agent is not
// draining commands, and waiting here would stall the reader — and with it
// every log acknowledgement for every other run on the machine.
func (b *Broker) deliver(cmd protocol.Command) bool {
	select {
	case b.cmds <- cmd:
		return true
	default:
		return false
	}
}

// reply answers an inbound command. A frame that carried no id gets no answer,
// because there is nothing to correlate it with.
func (b *Broker) reply(ctx context.Context, id string, ack protocol.Ack) {
	if id == "" {
		return
	}
	if err := b.send(ctx, frame{Kind: kindAck, ID: id, Ack: &ack}); err != nil {
		b.log.Debug("could not answer the control plane", "err", err)
	}
}

// send writes one frame on the current connection.
//
// Every frame has a write deadline, the silence window (A98). A write returns
// once the frame is in the socket's send buffer, so on a dead link most writes
// succeed and the deadline that catches it is the read side's, in
// [Broker.keepalive]. This one catches what that cannot: a far side that still
// sends but no longer reads, whose buffer this side fills until a write
// blocks. A frame that cannot be written in that time ends the connection, as
// silence does.
func (b *Broker) send(ctx context.Context, f frame) error {
	return b.sendOnSession(ctx, nil, f)
}

// sendOnSession is [Broker.send], held to one session when session is not
// nil: if the connection that session belongs to has gone, the frame is not
// sent on its successor, and the error is [ErrDisconnected].
//
// The caller's context decides whether the frame is written, never how the
// write ends. coder/websocket closes the whole connection when the context of
// a write ends while that write holds the connection, and its lock is a
// select that can take the connection with a context that has already ended.
// So a caller's context reached the library as this one's deadline, and any
// caller with a short one could cut the link for every run on the machine:
// the heartbeat loop gives each beat one interval and spends some of it
// gathering the health, and on a loaded runner a beat now and then reached
// the write with its deadline passing. The connection closed, the log said
// only "use of closed network connection", and whatever was in flight was
// replayed on the next one.
//
// Now a caller waits for [Broker.writer] for as long as its context allows,
// and gives up there with nothing written. A frame that has the writer is
// written to the end under the silence window alone, and its caller waits for
// it: a frame is never abandoned halfway, and none goes out after its caller
// was told it did not.
func (b *Broker) sendOnSession(ctx context.Context, session <-chan struct{}, f frame) error {
	return b.sendBuilt(ctx, session, f.Kind, func(string) (frame, error) { return f, nil })
}

// sendBuilt is [Broker.sendOnSession] for a frame that is made once it has the
// link to itself, from the version that the connection it goes out on has
// said, "" while it has said none (A132). build may read and may not wait.
func (b *Broker) sendBuilt(
	ctx context.Context, session <-chan struct{}, kind frameKind, build func(version string) (frame, error),
) error {
	select {
	case b.writer <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("remote: writing %s frame: %w", kind, ctx.Err())
	}
	defer func() { <-b.writer }()
	// A select picks at random between cases that are both ready, so the
	// writer may have been taken for a caller that had already given up.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remote: writing %s frame: %w", kind, err)
	}

	b.mu.Lock()
	conn, live, revoked, version := b.conn, b.live, b.revoked, b.sessionVersion
	current := session == nil || session == (<-chan struct{})(b.session)
	turn, resumed, beaten := b.turn(kind), b.resumed, b.beaten
	b.mu.Unlock()
	switch {
	case revoked:
		return ErrRevoked
	case conn == nil, !current:
		return ErrDisconnected
	case turn != nil:
		// The connection it waited for has been replaced, and this one is new.
		return fmt.Errorf("%w: the connection was replaced, and a %s frame has to wait on the new one", ErrDisconnected, kind)
	}
	f, err := build(version)
	if err != nil {
		return err
	}
	data, err := encode(f)
	if err != nil {
		return err
	}

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.silence)
	defer cancel()
	if err := conn.Write(wctx, websocket.MessageText, data); err != nil {
		if wctx.Err() != nil {
			b.giveUp(conn, live,
				fmt.Sprintf("could not write a frame to the control plane in %s, reconnecting", b.silence),
				"kind", kind)
		}
		return fmt.Errorf("remote: writing %s frame: %w", kind, err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch kind {
	case kindResume:
		closeOnce(resumed)
	case kindHeartbeat:
		closeOnce(beaten)
	}
	return nil
}

// request sends a frame and waits for its acknowledgement.
//
// It selects on the session as well as on the timeout, so a partition fails the
// call in milliseconds rather than holding a reporting goroutine for the full
// request timeout — which, multiplied by internal/run's five retries, is what
// would turn a brief outage into two and a half minutes of a run not being
// reported.
func (b *Broker) request(ctx context.Context, f frame) (protocol.Ack, error) {
	return b.requestIf(ctx, f, nil)
}

// requestIf is [Broker.request] for a frame only some control planes take.
// speaks is asked about the current connection's own hello when the waiter is
// registered; a false is [ErrIDTokenUnsupported] and nothing is sent. The
// frame then goes out on that connection and no other: if it has been
// replaced since, the waiter's session has ended and the call fails as a
// dropped link does, rather than sending on a connection nobody asked.
func (b *Broker) requestIf(ctx context.Context, f frame, speaks func(string) bool) (protocol.Ack, error) {
	return b.requestBuilt(ctx, f.Kind, func(string) (frame, error) { return f, nil }, speaks)
}

// requestBuilt is [Broker.requestIf] for a frame that [Broker.sendBuilt] makes.
func (b *Broker) requestBuilt(
	ctx context.Context, kind frameKind, build func(version string) (frame, error), speaks func(string) bool,
) (protocol.Ack, error) {
	ch := make(chan protocol.Ack, 1)
	w := &waiter{ch: ch, speaks: speaks}
	id, session, err := b.register(w)
	if err != nil {
		return protocol.Ack{}, err
	}
	defer b.forget(id)
	if err := b.awaitTurn(ctx, kind); err != nil {
		return protocol.Ack{}, err
	}

	held := session
	if speaks == nil {
		held = nil // on whichever connection there is
	}
	err = b.sendBuilt(ctx, held, kind, func(version string) (frame, error) {
		f, err := build(version)
		f.ID = id
		return f, err
	})
	if err != nil {
		return protocol.Ack{}, err
	}

	timer := time.NewTimer(b.reqTimeout)
	defer timer.Stop()
	select {
	case ack := <-ch:
		return ack, nil
	case <-session:
		return protocol.Ack{}, ErrDisconnected
	case <-timer.C:
		return protocol.Ack{}, fmt.Errorf("remote: the control plane did not answer a %s frame within %s", kind, b.reqTimeout)
	case <-ctx.Done():
		return protocol.Ack{}, ctx.Err()
	case <-b.done:
		return protocol.Ack{}, errors.New("remote: broker closed")
	}
}

// register allocates a correlation id and records a waiter against the current
// session.
func (b *Broker) register(w *waiter) (string, <-chan struct{}, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed:
		return "", nil, errors.New("remote: broker closed")
	case b.revoked:
		return "", nil, ErrRevoked
	case b.conn == nil:
		return "", nil, ErrDisconnected
	case w.speaks != nil && !w.speaks(b.sessionVersion):
		return "", nil, ErrIDTokenUnsupported
	}
	b.nextID++
	id := strconv.FormatUint(b.nextID, 36)
	b.waiters[id] = w
	return id, b.session, nil
}

func (b *Broker) forget(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.waiters, id)
}

// resolve delivers an acknowledgement to whatever was waiting for it.
func (b *Broker) resolve(id string, ack protocol.Ack) {
	if id == "" {
		return
	}
	b.mu.Lock()
	w := b.waiters[id]
	delete(b.waiters, id)
	b.mu.Unlock()
	if w == nil {
		// An ack for a request that timed out, or one the far side invented.
		// Neither is worth more than a debug line: the frames it covered are
		// still in the sink's buffer and will be offered again.
		return
	}

	switch {
	case w.ch != nil:
		select {
		case w.ch <- ack:
		default:
		}
	case w.runID != "":
		if s := b.sinkFor(w.runID); s != nil {
			s.ack(w.highSeq, ack)
		}
	}
}

// openSession publishes a new connection, its liveness, and the channel that
// marks its life.
func (b *Broker) openSession(conn *websocket.Conn, live *liveness) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.conn = conn
	b.live = live
	b.session = make(chan struct{})
	// This connection has said nothing yet. peerVersion keeps the last hello,
	// which the resume in onConnect relies on; a gate that must hold for this
	// connection reads sessionVersion instead.
	b.sessionVersion = ""
	// Its hello has a while to come. After that it is taken for one that says
	// none, until it does.
	heard := make(chan struct{})
	b.heard = heard
	b.resumed, b.beaten = make(chan struct{}), make(chan struct{})
	time.AfterFunc(b.helloWait, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		closeOnce(heard)
	})
}

// closeOnce closes a channel that b.mu guards, unless it is closed.
func closeOnce(ch chan struct{}) {
	if !isClosed(ch) {
		close(ch)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// closeSession drops the connection and releases every waiter on it.
//
// Waiters are released rather than left to time out because a report that has
// already lost its connection has nothing to gain from waiting thirty seconds
// to be told so, and because the run it belongs to may be finishing.
//
// Idempotent. It is called by the reader the moment the link dies and again by
// [Broker.runSession] on the way out, and a second call must not disturb a
// session that has since been opened by the next connection — which is why the
// conn is compared rather than assumed.
func (b *Broker) closeSession(conn *websocket.Conn) {
	b.mu.Lock()
	if b.conn != conn {
		// Already retired, or already replaced by a newer session. Either way
		// this call has nothing left to do, and clearing the waiters would
		// strand the requests belonging to the connection that is now live.
		b.mu.Unlock()
		_ = conn.CloseNow()
		return
	}
	b.conn = nil
	b.live = nil
	b.sessionVersion = ""
	session := b.session
	b.session = closedChan()
	b.waiters = map[string]*waiter{}
	sinks := make([]*sink, 0, len(b.sinks))
	for _, s := range b.sinks {
		sinks = append(sinks, s)
	}
	b.mu.Unlock()

	// Every batch that was written but never answered goes back on offer. This
	// is the other half of finding F6: without it the frames covering the outage
	// would be marked sent, never acknowledged, and never seen again.
	for _, s := range sinks {
		s.resetSession()
	}

	select {
	case <-session:
	default:
		close(session)
	}
	_ = conn.CloseNow()
}

// stopping reports whether Close has been called, so shutdown does not narrate
// its own teardown as a series of failures.
func (b *Broker) stopping() bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}
