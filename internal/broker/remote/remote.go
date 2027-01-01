// Package remote is the [broker.Broker] that reaches a control plane.
//
// It is a WebSocket client to the URL in `[broker.remote] url`, authenticated
// with `Authorization: Bearer <machine-token>` read from `token_file`
// (RUNNER_SPEC §7.4). It reconnects on its own, resumes without duplicating
// log output, and never becomes a reason the machine stops building.
//
// # INV-1 is why this is a client
//
// The agent only makes outbound connections. This package dials; it never
// listens, binds a port, or accepts anything. That is what makes the product
// installable on a Mac behind a domestic NAT with no router
// configuration, no inbound firewall rule, and no conversation with anybody's
// network team. TestINV1_RemoteBrokerBindsNothing asserts it by enumerating
// the process's own sockets while a broker is connected.
//
// # The resume frame is the replay mechanism — and that differs from local
//
// This is the single most important thing to know when reading the agent,
// because both transports are consumed through one interface and the
// difference is invisible at the call site.
//
//   - internal/broker/local deliberately does NOT replay. sqlite is the truth
//     and its socket is only a doorbell, so a run enqueued while the agent was
//     down is picked up by store.ClaimNext and never arrives as a command.
//   - Here there is no shared database. The control plane holds work this
//     machine has not seen, so on every connect the agent sends
//     [protocol.Resume] — `{run_id, state, last_acked_seq}` for every
//     non-terminal run it owns, and for every run whose end it still owes
//     (A119) — and the server replays the commands that were missed and picks
//     log ingestion back up at `last_acked_seq + 1`.
//
// So [Broker.Commands] on this transport does yield a backlog, and every
// handler must be idempotent by run id. The two places that matters are
// [enqueueRun], which re-queues an existing non-terminal run rather than
// failing, and cancel, which §7.1 already defines as a no-op for an unknown,
// unclaimed, or terminal id.
//
// # A revoked token is a product property, not an error path
//
// On HTTP 401 or 403 the reconnect loop stops, logs loudly, and stays stopped.
// It does not return an error to the agent, does not close [Broker.Commands],
// and above all does not prevent [Open] from succeeding: the local broker keeps
// serving and the machine keeps building. A hosted layer that can switch off
// somebody's build machine by revoking a token is a hosted layer nobody should
// install.
//
// For the same reason [Open] never blocks on the network. It returns as soon as
// the transport exists, and the first connection happens in the background —
// so an unreachable control plane costs the agent no startup time at all.
//
// # Contract defects recorded here
//
// Three, none of them fixed in pkg/protocol, which is frozen:
//
//   - There is no envelope type. A WebSocket carries six kinds of message in
//     two directions and [protocol.Command] is only one of them, so this
//     package defines [frame]. It is unexported for the same reason the local
//     broker's `reply` was: nothing outside may mistake it for protocol. See
//     the [frame] comment.
//   - [protocol.Update] carries no run id. [broker.Broker.Report] takes the id
//     as a separate argument, so a transport that puts an update on a wire has
//     to pair them itself. [protocol.LogFrame] has a RunID field; Update does
//     not.
//   - [protocol.Ack] has no correlation identifier and no sequence number
//     (amendment A18 added the type, not a request/response discipline). Both
//     live on the envelope instead, which is why [frame.ID] exists.
//
// A fourth was recorded here when this package was written and has since been
// fixed: §22 gave `reported_state` and `last_acked_seq` one column each for the
// whole machine, and the local broker's meaning of both won. Amendment A28
// replaced them with the `broker_state` table, keyed by transport, which is what
// lets this package run beside the local one. Every store call here passes
// [store.BrokerRemote]; nothing in this package reads a number the local
// transport wrote.
package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Abyssinia-Labs/latem/internal/broker"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// LogMode is `[agent] remote_logs` (§7.4). internal/config declares the same
// two values; they are restated here so this package does not depend on the
// config loader, exactly as internal/broker/local takes a socket path rather
// than a *config.Config.
type LogMode string

const (
	// LogsAlways ships frames as they are produced. It is the default.
	LogsAlways LogMode = "always"
	// LogsOnFailure buffers a run's output and ships it only if the run reaches
	// a failing terminal state. It exists for verbose Gradle builds and trades
	// live viewing for bandwidth.
	LogsOnFailure LogMode = "on_failure"
)

// Defaults for the knobs in [Options].
const (
	// DefaultCommandBuffer bounds how many inbound commands may wait for the
	// agent to read them.
	//
	// Unlike the local broker's buffer this one has no durable queue behind it
	// for cancels, so it is the only thing standing between a slow consumer and
	// a dropped Stop button. It is still small: a full buffer means the agent is
	// not draining commands at all, and blocking the reader to wait would also
	// stall the log acknowledgements every other run is waiting on.
	DefaultCommandBuffer = 64

	// DefaultRequestTimeout bounds one round trip that waits for an
	// acknowledgement — a claim or a report. Beyond this the far side is not
	// answering, and the caller has a durable copy either way.
	DefaultRequestTimeout = 30 * time.Second

	// DefaultHandshakeTimeout bounds the HTTP upgrade. It is short because a
	// control plane that has not answered in ten seconds is one the backoff
	// loop should be waiting on rather than one this dial should keep holding.
	DefaultHandshakeTimeout = 10 * time.Second

	// DefaultPingInterval is how often the agent pings the control plane: §20's
	// heartbeat interval (A98). A connection on which nothing — no frame, no
	// pong — has arrived for two intervals is given up and dialled again, and so
	// is one that cannot write a frame in two. Thirty seconds, so a dead link is
	// replaced before the control plane's three missed beats (45s) mark the
	// machine offline; and two intervals rather than one, so a single pong late
	// behind a busy link's own output does not end it.
	DefaultPingInterval = 15 * time.Second

	// DefaultHelloWait is how long a control plane has to say hello before it is
	// taken for one from before 2.17 (A132).
	DefaultHelloWait = 5 * time.Second

	// DefaultMaxBufferBytes is §7.4's per-run log buffer bound: 50 MB. Beyond
	// it frames are dropped and one marker records how many, so the gap is
	// visible rather than silent. See [sink].
	DefaultMaxBufferBytes int64 = 50 << 20
)

// ErrRevoked is returned by operations attempted after the control plane
// refused the machine token. It is terminal: nothing this process does will
// clear it, and rotating the token means writing a new one and restarting.
var ErrRevoked = errors.New("remote: the control plane rejected the machine token")

// ErrDisconnected means there is no live connection right now. It is an
// ordinary condition — the reconnect loop is already working on it — and
// callers should treat it as "not yet", not as a failure of the run.
var ErrDisconnected = errors.New("remote: not connected to the control plane")

// Options configures a remote broker.
type Options struct {
	// URL is the control plane's agent endpoint, wss:// in anything but a test.
	// The scheme is validated by the config loader, which rejects plain ws:// to
	// a non-loopback host because the machine token rides in a header.
	URL string

	// TokenFile holds the machine token, mode 0600. It is a path rather than a
	// value because it is re-read on every dial: rotating a token with
	// `latem register` then takes effect at the next reconnect rather than at
	// the next restart, which is what internal/config's reloader promises.
	TokenFile string

	// MachineID is `[machine] id`. It may be empty on a machine that has
	// connected but never completed registration; the control plane assigns one
	// and this package records what it was told (see [Broker.MachineID]).
	MachineID string

	// Store is required. The resume frame is built from store.NonTerminal, and
	// an inbound run is made durable before it is acknowledged — the same
	// property §7.3 gives the local socket, for the same reason: a control plane
	// told "accepted" for a run that evaporates on the next restart was lied to.
	Store Store

	// Artifacts opens what a run reported collecting, for a fetch (A120).
	// Nil answers every fetch E_ARTIFACT.
	Artifacts ArtifactSource

	// Setup takes a `setup` whose id this machine has not seen (A124): it
	// queues the run, or records it as rejected and returns a [*Refusal]. Nil
	// refuses every one.
	Setup func(ctx context.Context, req protocol.SetupRequest) error

	// SelfUpdate takes a `self_update` (A136), and returns a [*Refusal] for one
	// this machine does not obey. Nil refuses every one.
	SelfUpdate func(ctx context.Context, req protocol.SelfUpdateRequest) error

	// QueueTTL sets expires_at on a run accepted from the control plane (§11,
	// §22). Zero means no deadline. It is configuration, so it lives here and
	// not on the wire (INV-2).
	QueueTTL time.Duration

	// LogMode is `[agent] remote_logs`. Empty means [LogsAlways].
	LogMode LogMode

	// MaxBufferBytes overrides [DefaultMaxBufferBytes].
	MaxBufferBytes int64

	// Backoff is the reconnect schedule. The zero value is [DefaultBackoff].
	Backoff Backoff

	// CommandBuffer, RequestTimeout, HandshakeTimeout default to the constants
	// above.
	CommandBuffer    int
	RequestTimeout   time.Duration
	HandshakeTimeout time.Duration
	// IDTokenTimeout bounds one identity token request (A121). Zero means
	// [DefaultIDTokenTimeout].
	IDTokenTimeout time.Duration

	// PingInterval is how often the connection is pinged; twice it is the
	// silence after which the connection is given up, and every frame's write
	// deadline (A98). Zero means [DefaultPingInterval]. It is not configuration,
	// for the reason the heartbeat interval is not: a machine that could lengthen
	// it could keep a dead link for as long as it liked.
	PingInterval time.Duration

	// Clock is what this machine's clock says, and when its agent began by it,
	// asked as each heartbeat is written (A132). Nil sends neither.
	Clock func() (now, started time.Time)

	// HelloWait is how long a connection's first heartbeat and its updates wait
	// for the control plane's hello, which says whether it takes what 2.17
	// added. Zero means [DefaultHelloWait].
	HelloWait time.Duration

	// Logger receives the transport's narration. Nil discards it. Unlike the
	// local broker, whose failures are mostly a client hanging up, this one's
	// failures are the ones an operator most wants in the log: a partition and
	// a revoked token both look like "builds are not appearing in the web app".
	Logger *slog.Logger

	// sleep waits for d and reports whether the wait completed. It is the only
	// clock in the reconnect loop, and it is injectable so a test can simulate a
	// ten-minute partition in microseconds — see [Backoff] and helpers_test.go.
	sleep func(ctx context.Context, d time.Duration) bool

	// jitter returns a value in [0,1) for [Backoff.Delay]. Injectable so the
	// schedule can be asserted exactly rather than probabilistically.
	jitter func() float64

	// connected, when set, is called each time a session has finished
	// [Broker.onConnect]: everything a reconnect sends of its own accord has
	// been sent. For tests.
	connected func()

	// now is the clock for anything that is not a delay.
	now func() time.Time
}

// Broker is the WebSocket transport. It satisfies [broker.Broker].
type Broker struct {
	url       string
	tokenFile string
	st        Store
	artifacts ArtifactSource
	setup     func(ctx context.Context, req protocol.SetupRequest) error
	// selfUpdate is [Options.SelfUpdate].
	selfUpdate func(ctx context.Context, req protocol.SelfUpdateRequest) error
	// streams holds a slot for each artifact being sent (MaxArtifactStreams).
	streams chan struct{}
	// life ends when the broker closes; an artifact stream outlives the
	// command that asked for it, and no longer than this.
	life       context.Context
	queueTTL   time.Duration
	mode       LogMode
	maxBuffer  int64
	backoff    Backoff
	reqTimeout time.Duration
	handshake  time.Duration
	// idTokenTimeout is [Options.IDTokenTimeout].
	idTokenTimeout time.Duration
	// pingEvery and silence are A98's: how often the connection is pinged, and
	// how long it may go without a frame or a pong — which is also how long one
	// frame may take to write.
	pingEvery time.Duration
	silence   time.Duration
	clock     func() (now, started time.Time)
	helloWait time.Duration
	log       *slog.Logger
	sleep     func(ctx context.Context, d time.Duration) bool
	jitter    func() float64
	connected func()
	now       func() time.Time

	cmds chan protocol.Command

	// done is closed by Close and is what unblocks every goroutine here.
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
	cancel    context.CancelFunc

	mu        sync.Mutex
	closed    bool
	consumed  bool
	revoked   bool
	machineID string
	conn      *websocket.Conn
	// live is conn's liveness (A98), published and retired with it.
	live *liveness
	// writer holds a token while a frame is being written. A caller waits for
	// it only as long as its own context allows; a frame that has it is
	// written to the end. See [Broker.sendOnSession].
	writer chan struct{}
	// session is closed when the current connection ends. Waiters select on it
	// so a partition unblocks them instead of holding them for RequestTimeout.
	session chan struct{}
	nextID  uint64
	waiters map[string]*waiter
	sinks   map[string]*sink
	// pending holds transitions this transport has not delivered, per run, in
	// order. See [Broker.replayReports].
	pending map[string][]protocol.Update
	// owedRing is rung when a transition could not be delivered, and wakes
	// [Broker.redeliverEnds] (A119). One slot: a ring nobody has heard yet
	// says everything a second would.
	owedRing chan struct{}
	health   protocol.MachineHealth
	hasHB    bool
	// peerVersion is the protocol version the control plane's last hello
	// said, or "" before one: what decides whether 2.2's fields are sent.
	peerVersion string
	// sessionVersion is what the current connection's own hello said, or ""
	// until it has said it. It is cleared when a connection opens or closes,
	// so a frame that a reconnect could carry to an older control plane is
	// gated on it rather than on peerVersion (A121, PROTOCOL.md §4.10).
	sessionVersion string
	// heard is closed once the current connection has said hello, or has had
	// [Options.HelloWait] to.
	heard chan struct{}
	// resumed and beaten are closed once the current connection has carried its
	// resume, and its first heartbeat. See [Broker.turn].
	resumed, beaten chan struct{}
	// delivered is every run this transport queued from a control plane's
	// `run` command in this process, until it ends: the proof that a run
	// came from here and not from a local client, whatever origin it names
	// (A121). Memory only, as tokens are; a run sent again after a restart
	// for its tokens (A75) is vouched for again.
	delivered map[string]struct{}
}

var _ broker.Broker = (*Broker)(nil)

// Open creates the transport and starts connecting in the background.
//
// It does not wait for a connection and it does not fail because there is not
// one. §6 starts brokers at step 7 of a startup sequence that must finish
// whether or not a control plane is reachable, and an agent that refused to
// start because api.example.com was down would be an agent that turns an
// outage somewhere else into an outage here.
func Open(opts Options) (*Broker, error) {
	switch {
	case opts.URL == "":
		return nil, errors.New("remote: Open requires a url; it is `[broker.remote] url` in config.toml (RUNNER_SPEC §7.4)")
	case opts.TokenFile == "":
		return nil, errors.New("remote: Open requires a token_file: the machine token is a path, never an inline value (RUNNER_SPEC §8)")
	case opts.Store == nil:
		return nil, errors.New("remote: Open requires a store: the resume frame is built from store.NonTerminal, and an inbound run is durable before it is acknowledged")
	}

	switch opts.LogMode {
	case "":
		opts.LogMode = LogsAlways
	case LogsAlways, LogsOnFailure:
	default:
		return nil, fmt.Errorf("remote: agent.remote_logs is %q; it must be %q or %q (RUNNER_SPEC §7.4)",
			opts.LogMode, LogsAlways, LogsOnFailure)
	}

	if opts.CommandBuffer <= 0 {
		opts.CommandBuffer = DefaultCommandBuffer
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = DefaultRequestTimeout
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if opts.IDTokenTimeout <= 0 {
		opts.IDTokenTimeout = DefaultIDTokenTimeout
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = DefaultPingInterval
	}
	if opts.HelloWait <= 0 {
		opts.HelloWait = DefaultHelloWait
	}
	if opts.MaxBufferBytes <= 0 {
		opts.MaxBufferBytes = DefaultMaxBufferBytes
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.sleep == nil {
		opts.sleep = realSleep
	}
	if opts.jitter == nil {
		opts.jitter = randomJitter
	}
	if opts.now == nil {
		opts.now = time.Now
	}

	b := &Broker{
		url:            opts.URL,
		tokenFile:      opts.TokenFile,
		st:             opts.Store,
		artifacts:      opts.Artifacts,
		setup:          opts.Setup,
		selfUpdate:     opts.SelfUpdate,
		streams:        make(chan struct{}, MaxArtifactStreams),
		queueTTL:       opts.QueueTTL,
		mode:           opts.LogMode,
		maxBuffer:      opts.MaxBufferBytes,
		backoff:        opts.Backoff.orDefault(),
		reqTimeout:     opts.RequestTimeout,
		handshake:      opts.HandshakeTimeout,
		idTokenTimeout: opts.IDTokenTimeout,
		pingEvery:      opts.PingInterval,
		silence:        2 * opts.PingInterval,
		clock:          opts.Clock,
		helloWait:      opts.HelloWait,
		log:            opts.Logger,
		sleep:          opts.sleep,
		jitter:         opts.jitter,
		connected:      opts.connected,
		now:            opts.now,
		cmds:           make(chan protocol.Command, opts.CommandBuffer),
		done:           make(chan struct{}),
		machineID:      opts.MachineID,
		session:        closedChan(),
		heard:          closedChan(),
		resumed:        closedChan(),
		beaten:         closedChan(),
		waiters:        map[string]*waiter{},
		sinks:          map[string]*sink{},
		pending:        map[string][]protocol.Update{},
		owedRing:       make(chan struct{}, 1),
		writer:         make(chan struct{}, 1),
	}

	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.life = ctx

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.supervise(ctx)
	}()
	return b, nil
}

// lifetime is a context that ends when the broker closes.
func (b *Broker) lifetime() context.Context { return b.life }

// Close stops reconnecting, drops the connection, and releases every goroutine.
//
// Idempotent, per amendment A19: graceful shutdown and a deferred close both
// run on the normal path, and a second Close reporting a failure would mask
// the first error that mattered.
func (b *Broker) Close() error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		close(b.done)
		conn := b.conn
		b.conn, b.live = nil, nil
		b.mu.Unlock()

		b.cancel()
		if conn != nil {
			_ = conn.CloseNow()
		}
		b.wg.Wait()
	})
	return nil
}

// Connected reports whether a session is live right now.
//
// Not part of [broker.Broker]: it is what the `broker_up{broker="remote"}`
// gauge in §20 publishes, and what `latem doctor` would ask.
func (b *Broker) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn != nil
}

// Revoked reports whether the control plane refused the machine token. A
// revoked broker has stopped reconnecting and will not resume without a new
// token and a restart.
func (b *Broker) Revoked() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.revoked
}

// MachineID is the identifier the control plane last claimed for this machine,
// or the configured one if it has never said. `latem register` persists it into
// `[machine] id`.
func (b *Broker) MachineID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.machineID
}

// Commands yields commands from the control plane, including the backlog the
// server replays in answer to the resume frame.
//
// One consumer at a time, for the same reason as the local broker: two
// consumers would split the stream between them and a cancel would reach
// whichever half was not executing the run.
//
// The channel closes on ctx cancellation or on [Broker.Close], and on nothing
// else. A partition, a revoked token, and a control plane that has never been
// reachable all leave it open and empty, because the interface says a dropped
// connection is not an error the caller sees — and because an agent whose
// command loop exited when the network blipped would need a restart to notice
// the network came back.
func (b *Broker) Commands(ctx context.Context) (<-chan protocol.Command, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errors.New("remote: Commands on a closed broker")
	}
	if b.consumed {
		b.mu.Unlock()
		return nil, errors.New("remote: Commands already has a consumer; the remote broker serves one agent")
	}
	b.consumed = true
	b.wg.Add(1)
	b.mu.Unlock()

	out := make(chan protocol.Command)
	go func() {
		defer b.wg.Done()
		defer close(out)
		defer func() {
			b.mu.Lock()
			b.consumed = false
			b.mu.Unlock()
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case <-b.done:
				return
			case cmd := <-b.cmds:
				select {
				case out <- cmd:
				case <-ctx.Done():
					return
				case <-b.done:
					return
				}
			}
		}
	}()
	return out, nil
}

// Claim asks the control plane for exclusive ownership of a run.
//
// The atomicity the interface demands belongs to the far side here, not to
// this process: the control plane is the only thing that can see every machine
// racing for the same run, which is the whole reason the method exists. A
// refusal comes back as an [protocol.Ack] with OK false and is translated to
// [broker.ErrAlreadyClaimed] — an ordinary outcome, not a failure.
//
// A transport error is NOT a refusal. Losing the connection mid-claim means the
// answer is unknown, and reporting "somebody else has it" for "I could not ask"
// would silently idle a machine that could have taken the work.
func (b *Broker) Claim(ctx context.Context, runID string) error {
	if err := protocol.ValidateID(runID); err != nil {
		return fmt.Errorf("remote: Claim: %w", err)
	}
	ack, err := b.request(ctx, frame{Kind: kindClaim, Claim: &claimRequest{RunID: runID}})
	if err != nil {
		return fmt.Errorf("remote: Claim %s: %w", runID, err)
	}
	if !ack.OK {
		return fmt.Errorf("%w: %s", broker.ErrAlreadyClaimed, ackReason(ack))
	}
	return nil
}

// Report publishes a state transition, and remembers it if it could not be
// delivered.
//
// The remembering is the point, and it is what makes "reports the correct
// terminal state on reconnect" true rather than aspirational. A run that
// finishes during a partition cannot be reported when it finishes; the
// transition is durable in sqlite, and this transport keeps its own copy so
// that the reconnect replays it in order — see [Broker.replayReports].
//
// A delivered update is marked reported under [store.BrokerRemote], which is
// what takes the run out of this transport's replay set across a restart.
// Before amendment A28 there was one reported_state for the machine and the
// local broker set it the moment a transition was persisted, so this transport
// could neither record a delivery nor discover an outstanding one.
//
// Updates are idempotent by (run id, state) per §7.2, so replaying one the
// server already has is free.
func (b *Broker) Report(ctx context.Context, runID string, u protocol.Update) error {
	if err := protocol.ValidateID(runID); err != nil {
		return fmt.Errorf("remote: Report: %w", err)
	}
	if !u.State.Valid() {
		return fmt.Errorf("remote: Report %s: unknown state %q", runID, u.State)
	}
	if b.isLocal(ctx, runID) {
		// A control plane has never heard of a run latem try made, and would
		// answer each update "unknown run" — a mutation for nothing (A76). Its
		// state is recorded as delivered, since there is nothing to deliver,
		// which is what keeps store.Unreported from handing it back at every
		// reconnect.
		b.markReported(ctx, runID, u.State)
		return nil
	}

	// A terminal state decides what happens to an on_failure buffer, and it has
	// to decide it whether or not the report reaches the far side: the run is
	// over either way, and a buffer nobody resolves is 50 MB held until
	// shutdown.
	if u.State.IsTerminal() {
		b.resolveSink(ctx, runID, u.State)
		b.mu.Lock()
		delete(b.delivered, runID)
		b.mu.Unlock()
	}

	ack, err := b.sendUpdate(ctx, runID, u)
	if err != nil {
		// No answer: the link failed, the request timed out, or the control
		// plane threw while handling it and sent nothing back, which is what
		// its gateway does with an exception. None of those is an answer, so
		// the transition stays owed (A119).
		b.rememberReport(runID, u)
		return fmt.Errorf("remote: Report %s %s: %w", runID, u.State, err)
	}
	b.settle(ctx, runID, u.State, ack)
	if !ack.OK {
		return fmt.Errorf("remote: Report %s %s %w: %s", runID, u.State, errRefused, ackReason(ack))
	}
	return nil
}

// errRefused marks a transition the control plane answered with a refusal.
// It is an answer, so the transition is settled and not sent again; every
// other error from a report leaves it owed (A119).
var errRefused = errors.New("refused")

// settle records that the control plane answered one transition, whichever
// way it answered.
//
// An acceptance is a delivery. A refusal — `ok: false`, an unknown run, an
// update it could not read — is the far side's considered answer, and it is
// settled the same way: before A119 a refusal was kept out of broker_state, so
// store.Unreported handed it back on every reconnect for the life of the
// machine and, once owed transitions were retried while connected, it would
// have been retried for ever. What is never settled is a request nobody
// answered, a server exception among them: see [Broker.Report].
func (b *Broker) settle(ctx context.Context, runID string, state protocol.RunState, ack protocol.Ack) {
	b.forgetReport(runID, state)
	b.markReported(ctx, runID, state)
	if !ack.OK {
		b.log.Warn("the control plane refused a transition; it will not be sent again",
			"run_id", runID, "state", state, "reason", ackReason(ack))
	}
}

// ReportPlan sends a plan's answer and waits for the control plane to accept
// it (A52). Nothing remembers it on failure: a plan is cheap to make again,
// and the control plane, which is waiting for it, is the one that knows to.
func (b *Broker) ReportPlan(ctx context.Context, p protocol.PlanResult) error {
	if err := protocol.ValidateID(p.ID); err != nil {
		return fmt.Errorf("remote: ReportPlan: %w", err)
	}
	p = b.planForPeer(p)
	ack, err := b.request(ctx, frame{Kind: kindPlan, Plan: &p})
	switch {
	case err != nil:
		return fmt.Errorf("remote: ReportPlan %s: %w", p.ID, err)
	case !ack.OK:
		return fmt.Errorf("remote: ReportPlan %s refused: %s", p.ID, ackReason(ack))
	}
	return nil
}

// isLocal reports a run latem try made (A76), which this transport carries
// none of. A run the store cannot find is not one: whatever the caller does
// with it next says so.
func (b *Broker) isLocal(ctx context.Context, runID string) bool {
	run, err := b.st.Get(ctx, runID)
	return err == nil && run.IsLocal()
}

// discardSink is a local run's log sink here: the frames are the log file's
// and the local transport's, and a control plane would refuse every batch.
type discardSink struct{}

func (discardSink) Write(context.Context, []protocol.LogFrame) error { return nil }
func (discardSink) Acked() uint64                                    { return 0 }
func (discardSink) Close(context.Context) error                      { return nil }

// markReported records a delivery in broker_state under this transport's key.
//
// Best effort on purpose. A failed write leaves the run in
// store.Unreported(remote) and the next connection replays a transition the
// server already has, which §7.2 makes free; refusing the Report because a
// bookkeeping row would not write would turn a successful delivery into a
// failure the caller retries.
func (b *Broker) markReported(ctx context.Context, runID string, state protocol.RunState) {
	if err := b.st.MarkReported(ctx, store.BrokerRemote, runID, state); err != nil {
		b.log.Debug("could not record a delivered transition",
			"run_id", runID, "state", state, "err", err)
	}
}

// Logs returns the sequenced sink for one run.
//
// The run is looked up first, so a sink for an id that does not exist fails
// here rather than on the first batch of a build that has already started
// producing output. That lookup is local — the store, not the network — because
// a control plane that is unreachable must not be able to stop a build from
// logging.
func (b *Broker) Logs(ctx context.Context, runID string) (broker.LogSink, error) {
	if err := protocol.ValidateID(runID); err != nil {
		return nil, fmt.Errorf("remote: Logs: %w", err)
	}
	run, err := b.st.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.IsLocal() {
		return discardSink{}, nil
	}
	// This transport's own resume point, not the machine's (amendment A28). The
	// local broker is streaming the same run to the same disk and its row is
	// arbitrarily far ahead; starting here from that number would skip every
	// frame the control plane has not been sent.
	acked, err := b.st.LastAckedSeq(ctx, store.BrokerRemote, run.ID)
	if err != nil {
		return nil, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("remote: Logs on a closed broker")
	}
	if s, ok := b.sinks[runID]; ok {
		// Closed, and kept for what is still to be acknowledged: the run waited
		// in the queue, and this is its next attempt (A133).
		s.reopen()
		// A second sink for one run would be a second sequence of acks against
		// one resume point, and the lower of the two would win at the next
		// reconnect — losing exactly the frames covering the outage.
		return s, nil
	}
	s := newSink(b, run.ID, acked)
	b.sinks[runID] = s
	return s, nil
}

// Heartbeat publishes liveness and capacity (§20).
//
// It returns nil when there is nothing to send — no connection, or a revoked
// token — and that is deliberate. The agent beats every fifteen seconds and
// logs a warning for every error; during the ten-minute partition this package
// exists to survive that is forty identical lines burying the one line the
// reconnect loop already wrote about the outage. The health value is kept, so
// the next successful connection publishes the current state immediately
// rather than up to fifteen seconds later.
func (b *Broker) Heartbeat(ctx context.Context, h protocol.MachineHealth) error {
	b.mu.Lock()
	b.health = h
	b.hasHB = true
	b.mu.Unlock()

	err := b.sendHealth(ctx)
	if errors.Is(err, ErrDisconnected) || errors.Is(err, ErrRevoked) {
		return nil
	}
	return err
}

// resolveSink tells a run's sink what the run's outcome was.
//
// Under [LogsOnFailure] this is the decision the whole mode turns on: a failing
// terminal state flushes the buffer, a succeeded one discards it. Under
// [LogsAlways] the frames have already gone, and this only releases whatever is
// still unacknowledged once it drains.
func (b *Broker) resolveSink(ctx context.Context, runID string, state protocol.RunState) {
	b.mu.Lock()
	s := b.sinks[runID]
	b.mu.Unlock()
	if s == nil {
		return
	}
	s.decide(ctx, state)
}

// dropSink removes a sink that has nothing left to deliver. It is called by the
// sink itself, which is the only thing that knows when that is true.
//
// It is asked again under b.mu, which [Broker.Logs] holds as it opens a sink
// for a run's next attempt: that one is not finished any more.
func (b *Broker) dropSink(s *sink) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.finished() {
		delete(b.sinks, s.runID)
	}
}

// liveSinks returns the sinks that still hold frames, for the reconnect flush.
func (b *Broker) liveSinks() []*sink {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*sink, 0, len(b.sinks))
	for _, s := range b.sinks {
		out = append(out, s)
	}
	return out
}

// sinkFor returns the live sink for a run, or nil.
func (b *Broker) sinkFor(runID string) *sink {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sinks[runID]
}

func closedChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// ackReason renders a refusal for a human without inventing text the far side
// did not send.
func ackReason(a protocol.Ack) string {
	switch {
	case a.Error != "" && a.Code != "":
		return fmt.Sprintf("%s (%s)", a.Error, a.Code)
	case a.Error != "":
		return a.Error
	case a.Code != "":
		return string(a.Code)
	default:
		return "the control plane refused without saying why"
	}
}

// authHeader builds the handshake headers. The token is read on every dial so a
// rotation takes effect at the next reconnect.
func (b *Broker) authHeader() (http.Header, error) {
	token, err := ReadToken(b.tokenFile)
	if err != nil {
		return nil, err
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set("Latem-Protocol-Version", protocol.Version)
	return h, nil
}

// SpeaksRequires reports whether the control plane's last hello said 2.2 or
// later, so that a plan's requires and a heartbeat's toolchains reach it
// (A61). An older one decodes a plan strictly and would refuse the whole of
// it over a field it does not know.
func (b *Broker) SpeaksRequires() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 2)
}

// planForPeer is p without the fields a control plane has not said it knows.
// A copy: the caller's slices are not written.
func (b *Broker) planForPeer(p protocol.PlanResult) protocol.PlanResult {
	requires, placement, artifacts := b.SpeaksRequires(), b.speaksPlacement(), b.SpeaksArtifacts()
	if requires && placement && artifacts {
		return p
	}
	workflows := slices.Clone(p.Workflows)
	for i := range workflows {
		jobs := slices.Clone(workflows[i].Jobs)
		for j := range jobs {
			if !requires {
				jobs[j].Requires = nil
			}
			if !placement {
				jobs[j].RunsOn, jobs[j].ReadsVars = nil, nil
			}
			if !artifacts {
				// The plan was made without them for such a control plane
				// (A84); this is the decoder's strictness, not the agent's.
				jobs[j].ArtifactsFrom = nil
			}
		}
		workflows[i].Jobs = jobs
	}
	p.Workflows = workflows
	return p
}

// SpeaksCalls reports whether the control plane said 2.8, so schedules a
// called workflow's jobs, keyed by job path, and sends them only to agents
// that say 2.8 (A82). An older one refuses a plan with a "/" in a key, and the
// whole plan with it.
func (b *Broker) SpeaksCalls() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 8)
}

// SpeaksArtifacts reports whether the control plane said 2.9, so places a job
// that downloads another job's artifacts on the machine that ran that job, and
// sends it only to an agent that says 2.9 (A84). An older one would put it
// anywhere, and on any other machine its download finds nothing.
func (b *Broker) SpeaksArtifacts() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 9)
}

// speaksCapacity reports whether the control plane said 2.3, so takes a
// heartbeat's capacity (A63).
func (b *Broker) speaksCapacity() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 3)
}

// speaksPlacement reports whether the control plane said 2.4, so resolves a
// job's runs_on on each machine, and compares what machines say of its vars
// (A68).
func (b *Broker) speaksPlacement() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 4)
}

// speaksReadiness reports whether the control plane said 2.5, so takes a
// heartbeat's readiness (A70).
func (b *Broker) speaksReadiness() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 5)
}

// speaksTools reports whether the control plane said 2.12, so takes a
// heartbeat's tools (A125).
func (b *Broker) speaksTools() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 12)
}

// speaksSetup reports whether the control plane said 2.14, so takes a
// heartbeat's install_tools and an update's tools (A124).
func (b *Broker) speaksSetup() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 14)
}

// speaksSelfUpdate reports whether the control plane said 2.19, so takes a
// heartbeat's self_update (A136).
func (b *Broker) speaksSelfUpdate() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return protocol.SupportsSelfUpdate(b.peerVersion)
}

// speaksReleases reports whether the control plane said 2.16, so takes a
// heartbeat's release_key and each repository's release_refs (A129).
func (b *Broker) speaksReleases() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return versionAtLeast(b.peerVersion, 2, 16)
}

// sendHealth sends the last beat's health, and what the clock says as it is
// written. It is the last one's and not its caller's: of two that wait for the
// link, neither may say again what the other has changed.
func (b *Broker) sendHealth(ctx context.Context) error {
	if err := b.awaitTurn(ctx, kindHeartbeat); err != nil {
		return err
	}
	return b.sendBuilt(ctx, nil, kindHeartbeat, func(version string) (frame, error) {
		b.mu.Lock()
		h := b.health
		b.mu.Unlock()
		h = b.healthForPeer(h, version)
		if b.clock != nil && versionAtLeast(version, 2, 17) {
			now, started := b.clock()
			h.Now, h.StartedAt = now.UTC(), started.UTC()
		}
		return frame{Kind: kindHeartbeat, Heartbeat: &h}, nil
	})
}

// sendUpdate sends one transition and waits for its answer. A run's end takes
// along what this machine's disk says of its release and its first step
// (A132): from the store each time, so that one sent again after a restart
// says the same.
func (b *Broker) sendUpdate(ctx context.Context, runID string, u protocol.Update) (protocol.Ack, error) {
	var (
		facts    store.RunFacts
		factsErr error
	)
	if u.State.IsTerminal() {
		if facts, factsErr = b.st.Facts(ctx, runID); errors.Is(factsErr, store.ErrNotFound) {
			factsErr = nil
		}
	}
	return b.requestBuilt(ctx, kindUpdate, func(version string) (frame, error) {
		u := b.updateForPeer(u)
		u.ReleaseUsed, u.Began = nil, nil
		if u.State.IsTerminal() {
			b.mu.Lock()
			silent := version == "" && versionAtLeast(b.peerVersion, 2, 17)
			b.mu.Unlock()
			switch {
			case silent:
				// It took them on its last connection, and has said nothing on
				// this one. An end that is answered isn't sent again, so it waits.
				return frame{}, errors.New("remote: the control plane has not said hello on this connection")
			case versionAtLeast(version, 2, 17) && factsErr != nil:
				return frame{}, fmt.Errorf("remote: reading what the end of %s says: %w", runID, factsErr)
			case versionAtLeast(version, 2, 17):
				u.ReleaseUsed, u.Began = facts.ReleaseUsed, facts.Began
			}
		}
		return frame{Kind: kindUpdate, Update: &updateFrame{RunID: runID, Update: u}}, nil
	}, nil)
}

// turn is what has to have happened on the current connection before a frame
// of kind goes out on it, nil for nothing. b.mu is held.
//
// A control plane that says 2.17 knows this machine's list from the first
// heartbeat (A132, PROTOCOL.md §4.5). So the resume goes first, then that, and
// then everything else but an ack. One that has said
// nothing on this connection is taken for what it said on the last.
func (b *Broker) turn(kind frameKind) <-chan struct{} {
	if kind == kindResume || kind == kindAck {
		return nil
	}
	if !isClosed(b.heard) {
		return b.heard
	}
	speaks := b.sessionVersion
	if speaks == "" {
		speaks = b.peerVersion
	}
	switch {
	case !versionAtLeast(speaks, 2, 17):
	case kind == kindHeartbeat && !isClosed(b.resumed):
		return b.resumed
	case kind != kindHeartbeat && !isClosed(b.beaten):
		return b.beaten
	}
	return nil
}

// awaitTurn waits until a frame of kind may go out on the current connection.
// A caller without a connection isn't held up.
func (b *Broker) awaitTurn(ctx context.Context, kind frameKind) error {
	for {
		b.mu.Lock()
		turn, session := b.turn(kind), b.session
		b.mu.Unlock()
		if turn == nil {
			return nil
		}
		select {
		case <-turn:
		case <-session:
			return nil
		case <-b.done:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("remote: waiting to send a %s frame on a new connection: %w", kind, ctx.Err())
		}
	}
}

// itsTurn reports whether a frame that can't wait may go out now.
func (b *Broker) itsTurn(kind frameKind) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn != nil && b.turn(kind) == nil
}

// healthForPeer is h without what the control plane has not said it takes.
// version is what this very connection's hello said: 2.17's fields go by it
// and not by the last connection's, since the control plane compares them from
// beat to beat.
func (b *Broker) healthForPeer(h protocol.MachineHealth, version string) protocol.MachineHealth {
	h.Now, h.StartedAt = time.Time{}, time.Time{}
	if !versionAtLeast(version, 2, 17) {
		h.Repos = slices.Clone(h.Repos)
		for i := range h.Repos {
			h.Repos[i].ReleaseEnvironments = nil
		}
	}
	if !b.SpeaksRequires() {
		h.Toolchains = nil
	}
	// 2.3's capacity, likewise: a 2.2 control plane decodes heartbeats as
	// strictly as plans.
	if !b.speaksCapacity() {
		h.Capacity = nil
	}
	// And 2.4's aliases and digests. A copy: the caller's slice is not written.
	if !b.speaksPlacement() {
		h.LabelAliases = nil
		h.Repos = slices.Clone(h.Repos)
		for i := range h.Repos {
			h.Repos[i].Vars = nil
		}
	}
	// And 2.5's readiness, which a 2.4 control plane would refuse the whole
	// heartbeat over.
	if !b.speaksReadiness() {
		h.Readiness = nil
	}
	// And 2.12's tools.
	if !b.speaksTools() {
		h.Tools = nil
	}
	if !b.speaksSetup() {
		h.InstallTools = nil
	}
	// And 2.19's updates.
	if !b.speaksSelfUpdate() {
		h.SelfUpdate = nil
	}
	// And 2.16's releases, copied for the reason the digests are.
	if !b.speaksReleases() {
		h.ReleaseKey, h.ReleaseOrigin = "", ""
		h.Repos = slices.Clone(h.Repos)
		for i := range h.Repos {
			h.Repos[i].ReleaseRefs = nil
		}
	}
	return h
}

// updateForPeer is u without what an older control plane does not know: it
// decodes an update strictly, and would refuse the whole of it (2.13, A127;
// 2.14, A124; 2.15, A128; 2.18, A134).
func (b *Broker) updateForPeer(u protocol.Update) protocol.Update {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !versionAtLeast(b.peerVersion, 2, 13) {
		u.Versions = nil
	}
	if !versionAtLeast(b.peerVersion, 2, 14) {
		u.Tools = nil
	}
	if !versionAtLeast(b.peerVersion, 2, 15) {
		u.Installs = nil
	}
	if !versionAtLeast(b.peerVersion, 2, 18) {
		u.Usage = nil
	}
	return u
}

// versionAtLeast compares a "major.minor" protocol version.
func versionAtLeast(v string, major, minor int) bool {
	majText, minText, ok := strings.Cut(v, ".")
	if !ok {
		return false
	}
	m, err1 := strconv.Atoi(majText)
	n, err2 := strconv.Atoi(minText)
	if err1 != nil || err2 != nil {
		return false
	}
	return m > major || (m == major && n >= minor)
}
