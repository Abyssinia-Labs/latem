// Package idtoken is the agent's loopback endpoint for job identity tokens
// (RUNNER_SPEC A121, LAT-42).
//
// A workflow job with `id-token: write`, from a control plane, on the native
// executor, gets two variables: ACTIONS_ID_TOKEN_REQUEST_URL, which points
// here, and ACTIONS_ID_TOKEN_REQUEST_TOKEN, a secret of its own. An action
// such as google-github-actions/auth calls the URL with `&audience=` appended
// and the secret as a bearer token, exactly as it calls GitHub's; the agent
// asks its control plane for a token on the connection it already has, and
// hands back what it was given.
//
// # INV-1
//
// One listener per agent, on 127.0.0.1 and a port the kernel picks, started
// when the first job that may ask begins and not before. It is checked as
// loopback after it is bound, as the metrics endpoint is: an inbound surface
// on a machine that holds signing certificates is not one to be wrong about.
//
// # The secret picks the job
//
// A request names no run. Each job has its own 256-bit secret, compared in
// constant time against every job's, and forgotten when the job ends: another
// job on the machine cannot ask as this one, and a job that has finished
// cannot ask at all (401).
//
// # INV-4
//
// A token is registered with the job's redactor before the response that
// carries it is written, and held in memory only, for as long as the job
// runs, so its artifact upload can refuse a file that holds it. The job's log
// gets one line per request — the audience, the decision, the token's jti and
// expiry — and never the token.
package idtoken

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/metrics"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// The variables a job that may ask is given, by the names actions read.
const (
	URLVar   = "ACTIONS_ID_TOKEN_REQUEST_URL"
	TokenVar = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
)

// Path is the endpoint's one path. The URL a job is given carries
// `?api-version=1` already, because actions append `&audience=`.
const Path = "/id-token"

// secretBytes is a request secret's length before encoding: 256 bits.
const secretBytes = 32

// Issuer is what asks a control plane for a token: the remote broker. An
// error that has a DenialCode method is the control plane's refusal; any
// other is no answer.
type Issuer interface {
	IDToken(ctx context.Context, runID, audience string) (token string, expires time.Time, err error)
	// Delivered reports whether the issuer's control plane sent the run to
	// this agent. [Server.Open] refuses any other: a run a local client
	// queued has nobody to vouch for it, whatever origin it claims.
	Delivered(runID string) bool
}

// ErrNotDelivered is [Server.Open] for a run the control plane did not send.
var ErrNotDelivered = errors.New("idtoken: the control plane did not send this run to this agent")

// denial is an [Issuer] error that refuses.
type denial interface {
	error
	DenialCode() protocol.ErrorCode
}

// Options configures a [Server].
type Options struct {
	// Issuer asks the control plane. Nil answers every request 503.
	Issuer Issuer
	// Addr is where to listen. Empty is 127.0.0.1:0; anything that is not
	// loopback is refused (INV-1). It exists for a test.
	Addr string
	// Logger receives the agent's own narration, never a token. Nil discards.
	Logger *slog.Logger
}

// Server is the endpoint, and the record of which jobs may use it.
type Server struct {
	issuer Issuer
	addr   string
	log    *slog.Logger

	mu      sync.Mutex
	ln      net.Listener
	srv     *http.Server
	served  chan error
	closed  bool
	tickets map[*Ticket]struct{}
}

// New builds an endpoint. Nothing listens until the first [Server.Open].
func New(opts Options) *Server {
	addr := opts.Addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Server{issuer: opts.Issuer, addr: addr, log: log, tickets: map[*Ticket]struct{}{}}
}

// Job is what a job tells the endpoint about itself.
type Job struct {
	// RunID is the run a token is asked for.
	RunID string
	// Note writes one line to the job's log.
	Note func(format string, args ...any)
	// Register adds a value to the job's redactor. It is called with the
	// request secret before Open returns and with each token before the token
	// is handed over.
	Register func(value []byte)
}

// Ticket is one job's standing with the endpoint: its secret, and the tokens
// it has been given. It ends with [Ticket.Close].
type Ticket struct {
	s      *Server
	url    string
	secret []byte
	job    Job

	// ctx ends when the job does, and with it any request still out to the
	// control plane for this job: a job that has ended gets no token signed,
	// audited or counted for it.
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	issued [][]byte
	closed bool
}

// Open makes a secret for a job and starts the listener if it is not running
// yet. The secret is registered with the job's redactor before Open returns.
func (s *Server) Open(job Job) (*Ticket, error) {
	if err := protocol.ValidateID(job.RunID); err != nil {
		return nil, err
	}
	if s.issuer == nil || !s.issuer.Delivered(job.RunID) {
		return nil, ErrNotDelivered
	}
	addr, err := s.listen()
	if err != nil {
		return nil, err
	}
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("idtoken: making a request secret: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &Ticket{
		s:      s,
		url:    "http://" + addr + Path + "?api-version=1",
		secret: []byte(hex.EncodeToString(raw)),
		job:    job,
		ctx:    ctx,
		cancel: cancel,
	}
	if job.Register != nil {
		job.Register(t.secret)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		cancel()
		return nil, errors.New("idtoken: the endpoint is closed")
	}
	s.tickets[t] = struct{}{}
	return t, nil
}

// Env is the two variables the job's steps get.
func (t *Ticket) Env() map[string]string {
	return map[string]string{URLVar: t.url, TokenVar: string(t.secret)}
}

// Forbidden is what no artifact of the job may contain: its request secret
// and every token issued to it (A121). They are copies, so a scan that
// overlaps [Ticket.Close] still looks for the values and not for the zeroes
// Close leaves behind. Nil once the job has ended.
func (t *Ticket) Forbidden() [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	out := make([][]byte, 0, len(t.issued)+1)
	out = append(out, bytes.Clone(t.secret))
	for _, v := range t.issued {
		out = append(out, bytes.Clone(v))
	}
	return out
}

// Close forgets the job: its secret answers 401 from now on, and the tokens it
// was given are dropped. Idempotent.
func (t *Ticket) Close() {
	t.s.mu.Lock()
	delete(t.s.tickets, t)
	t.s.mu.Unlock()
	t.cancel()

	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	clear(t.secret)
	for _, v := range t.issued {
		clear(v)
	}
	t.issued = nil
}

// Addr is where the endpoint listens, or "" before the first job that may ask.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Start binds the listener now rather than at the first job. Open calls it;
// it is exported for the INV-1 test, which looks for the socket.
func (s *Server) Start() (string, error) { return s.listen() }

// listen binds the listener once, on loopback, and returns its address.
func (s *Server) listen() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return "", errors.New("idtoken: the endpoint is closed")
	case s.ln != nil:
		return s.ln.Addr().String(), nil
	}
	if err := metrics.CheckLoopback(s.addr); err != nil {
		return "", fmt.Errorf("idtoken: %w", err)
	}
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return "", fmt.Errorf("idtoken: listening on %s: %w", s.addr, err)
	}
	// Again, on what was bound: the check above was of a name.
	if err := metrics.CheckLoopback(ln.Addr().String()); err != nil {
		_ = ln.Close()
		return "", fmt.Errorf("idtoken: %w", err)
	}
	s.ln = ln
	s.srv = &http.Server{
		Handler: s,
		// A request is a header and a query from a process on this machine,
		// and an answer that waits at most for one round trip to the control
		// plane. The bounds are there so a stuck client cannot hold a
		// goroutine for the life of the agent.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	s.served = make(chan error, 1)
	go func(srv *http.Server, ln net.Listener, served chan<- error) {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		served <- err
	}(s.srv, ln, s.served)
	s.log.Info("identity token endpoint listening", "addr", ln.Addr().String())
	return ln.Addr().String(), nil
}

// Close stops listening and forgets every job. Idempotent.
func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	srv, served := s.srv, s.served
	tickets := make([]*Ticket, 0, len(s.tickets))
	for t := range s.tickets {
		tickets = append(tickets, t)
	}
	s.mu.Unlock()

	for _, t := range tickets {
		t.Close()
	}
	if srv == nil {
		return nil
	}
	if err := srv.Shutdown(ctx); err != nil {
		return err
	}
	return <-served
}

// lookup finds the job a presented secret belongs to. Every job's secret is
// compared, in constant time, whichever matches: how long the answer takes
// says nothing about how close a guess was, or which job it was close to.
func (s *Server) lookup(presented string) *Ticket {
	if presented == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found *Ticket
	p := []byte(presented)
	for t := range s.tickets {
		if subtle.ConstantTimeCompare(p, t.secret) == 1 {
			found = t
		}
	}
	return found
}

// ServeHTTP answers one request: 200 {"value": token}, 401 for a secret no
// running job holds, 403 {"message"} for a denial, 503 when the control plane
// cannot answer.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != Path {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found; the endpoint is " + Path})
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use GET"})
		return
	}
	t := s.lookup(bearer(r.Header.Get("Authorization")))
	if t == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": fmt.Sprintf(
			"%s: the request token is not a running job's on this machine; it works only for the job "+
				"it was given to, and only while that job runs", protocol.ErrIDTokenUnknownJob)})
		return
	}
	t.serve(w, r)
}

func (t *Ticket) serve(w http.ResponseWriter, r *http.Request) {
	audiences := r.URL.Query()["audience"]
	audience := ""
	if len(audiences) == 1 {
		audience = audiences[0]
	}
	if len(audiences) > 1 {
		t.deny(w, audience, protocol.ErrIDTokenAudience,
			fmt.Sprintf("the request names %d audiences, and a token is for one", len(audiences)))
		return
	}
	if err := protocol.ValidateAudience(audience); err != nil {
		why := strings.TrimPrefix(err.Error(), "protocol: ")
		t.deny(w, audience, protocol.ErrIDTokenAudience, why+"; ask with &audience=<the verifier's audience>")
		return
	}
	// The control plane is asked only for a job still running, and the
	// question ends when either the step stops waiting or the job ends.
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": fmt.Sprintf(
			"%s: the job has ended", protocol.ErrIDTokenUnknownJob)})
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(t.ctx, cancel)()

	token, expires, err := t.s.issuer.IDToken(ctx, t.job.RunID, audience)
	if err != nil {
		var d denial
		if errors.As(err, &d) && d.DenialCode().IDTokenDenial() {
			t.deny(w, audience, d.DenialCode(), "")
			return
		}
		if t.ctx.Err() != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": fmt.Sprintf(
				"%s: the job ended before the control plane answered", protocol.ErrIDTokenUnknownJob)})
			return
		}
		t.unavailable(w, audience, err.Error())
		return
	}
	if !t.grant(audience, token, expires) {
		// The job ended while the control plane was answering. Its log is
		// closed and its secret is spent; the token goes nowhere.
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": fmt.Sprintf(
			"%s: the job ended before the token arrived", protocol.ErrIDTokenUnknownJob)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"value": token})
}

// grant records a token for the job — registered with its redactor and kept
// for its artifact check — and writes the log line, all before the token is
// handed over. False means the job has ended.
func (t *Ticket) grant(audience, token string, expires time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	held := []byte(token)
	if t.job.Register != nil {
		t.job.Register(held)
	}
	t.issued = append(t.issued, held)
	jti := JTI(token)
	if jti == "" {
		jti = "(none)"
	}
	t.note("identity token for audience %q: granted, jti %s, expires %s",
		audience, jti, expires.UTC().Format(time.RFC3339))
	return true
}

// deny answers 403 and says why in the job's log, naming the code and what to
// change. detail, when set, is the agent's own reason.
func (t *Ticket) deny(w http.ResponseWriter, audience string, code protocol.ErrorCode, detail string) {
	msg := Advice(code)
	if detail != "" {
		msg = detail
	}
	msg = fmt.Sprintf("%s: %s", code, msg)
	t.mu.Lock()
	if !t.closed {
		t.note("identity token for audience %q: denied, %s", audience, msg)
	}
	t.mu.Unlock()
	writeJSON(w, http.StatusForbidden, map[string]string{"message": msg})
}

// unavailable answers 503: there was no answer to give, and the step may ask
// again.
func (t *Ticket) unavailable(w http.ResponseWriter, audience, why string) {
	msg := "the control plane could not be asked: " + why + "; ask again"
	t.mu.Lock()
	if !t.closed {
		t.note("identity token for audience %q: not issued, %s", audience, msg)
	}
	t.mu.Unlock()
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": msg})
}

// note writes to the job's log. Called with t.mu held, so a line is never
// written after Close.
func (t *Ticket) note(format string, args ...any) {
	if t.job.Note != nil {
		t.job.Note(format, args...)
	}
}

// Advice says what to change for each denial: the line a person reads in the
// job's log and the message the step is answered with.
func Advice(code protocol.ErrorCode) string {
	switch code {
	case protocol.ErrIDTokenUnknownJob:
		return "no running job on this machine holds that request token"
	case protocol.ErrIDTokenUnsupported:
		return "only a workflow job from the control plane, on the native executor, may ask for an identity token"
	case protocol.ErrIDTokenAudience:
		return "the audience is not on the repository's identity token allowlist for this job's environment; " +
			"add it in the repository's settings in latem-cloud, or ask for one that is listed"
	case protocol.ErrIDTokenDisabled:
		return "identity tokens are switched off on the control plane, or it has no active signing key"
	case protocol.ErrIDTokenMachine:
		return "the control plane does not accept this machine's token; run `latem register` again"
	case protocol.ErrIDTokenNotRunning:
		return "the control plane does not have this run running on this machine"
	case protocol.ErrIDTokenNotWorkflow:
		return "only a job of the workflow run's current attempt may ask; re-run the whole workflow run"
	case protocol.ErrIDTokenTenant:
		return "the GitHub App installation is missing, or is not this repository's owner's; reinstall it"
	case protocol.ErrIDTokenPermission:
		return "the job does not have id-token: write; add `permissions: id-token: write` to the job or its workflow"
	case protocol.ErrIDTokenFork:
		return "a pull request's job cannot have an identity token (a fork's never, the repository's own not yet), nor a job at a ref that is neither a branch nor a tag; deploy from a push, a tag or a dispatch"
	case protocol.ErrIDTokenEnvironment:
		return "the job's environment no longer allows this ref, or is waiting for an approval it requires"
	case protocol.ErrIDTokenLimit:
		return "the job has had as many identity tokens as one job may; keep one for its five minutes"
	}
	return "the control plane refused"
}

// JTI reads a token's jti claim, without verifying anything: the agent is not
// a verifier, and the claim is for the log line that lets a person match this
// request to the control plane's audit row. "" when there is none to read.
func JTI(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		JTI any `json:"jti"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	s, ok := claims.JTI.(string)
	if !ok || s == "" || len(s) > 128 || strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		// A jti that is not a short printable word is not written to a log.
		return ""
	}
	return s
}

// bearer is the credential of an Authorization header, or "".
func bearer(h string) string {
	scheme, cred, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(cred)
}

func writeJSON(w http.ResponseWriter, status int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
