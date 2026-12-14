package remote

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Abyssinia-Labs/latem/internal/idtoken"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// The tests here are A121 end to end on this machine: a step's request at the
// agent's loopback endpoint, the id_token frame it becomes, a control plane
// that answers it, and what the step is handed back.

const googleAudience = "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/latem/providers/latem"

// fakeJWT is shaped like the issuer's token: a header, claims with a jti, and
// a signature nobody here checks.
func fakeJWT(jti, audience string) string {
	enc := base64.RawURLEncoding
	claims, _ := json.Marshal(map[string]any{"jti": jti, "aud": audience, "iss": "https://token.latem.dev"})
	return enc.EncodeToString([]byte(`{"alg":"RS256","kid":"k1"}`)) + "." + enc.EncodeToString(claims) + "." +
		enc.EncodeToString([]byte("not-a-real-signature"))
}

// idTokenHarness is a broker that has heard a hello saying version, and the
// loopback endpoint asking through it.
func idTokenHarness(t *testing.T, version string, mutate func(*harnessOptions)) (*harness, *idtoken.Server) {
	t.Helper()
	h := newHarness(t, func(o *harnessOptions) {
		o.hello = &helloFrame{MachineID: "mch_test", Version: version}
		if mutate != nil {
			mutate(o)
		}
	})
	h.AwaitConnected(t)
	// The session is settled once its resume has arrived; a test that drops
	// the link before then would count resumes from the wrong place.
	h.AwaitResumes(t, 1)
	awaitSessionHello(t, h, version)
	srv := idtoken.New(idtoken.Options{Issuer: h.Broker})
	t.Cleanup(func() { _ = srv.Close(t.Context()) })
	return h, srv
}

// awaitSessionHello waits for the current connection's own hello.
func awaitSessionHello(t *testing.T, h *harness, version string) {
	t.Helper()
	h.CP.Await(t, "the broker to read the hello", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.conn != nil && h.sessionVersion == version
	})
}

// sendRun is the control plane sending a run to this agent, and waiting for
// the agent to accept it: the only way a run comes to be one the control
// plane can vouch for.
func sendRun(t *testing.T, h *harness, runID string) {
	t.Helper()
	h.CP.Command(protocol.NewRunCommand(protocol.RunRequest{
		ID: runID, Repo: "myapp", Job: "deploy", Ref: "main",
		Origin: protocol.Origin{Kind: "push", Actor: "ci"},
	}))
	h.CP.Await(t, "the agent to accept "+runID, func() bool {
		for _, a := range h.CP.CommandAcks() {
			if a.RunID == runID && a.OK {
				return true
			}
		}
		return false
	})
}

// openFor is a job of a run the control plane sent opening its ticket.
func openFor(t *testing.T, h *harness, srv *idtoken.Server, runID string, log *jobLog) *idtoken.Ticket {
	t.Helper()
	if !h.Delivered(runID) {
		sendRun(t, h, runID)
	}
	job := idtoken.Job{RunID: runID}
	if log != nil {
		job.Note, job.Register = log.note, log.register
	}
	tk, err := srv.Open(job)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tk.Close)
	return tk
}

// jobLog is a job's log and redactor, as the endpoint sees them.
type jobLog struct {
	mu         sync.Mutex
	lines      []string
	registered []string
}

func (l *jobLog) note(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *jobLog) register(v []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.registered = append(l.registered, string(v))
}

func (l *jobLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func (l *jobLog) holds(v string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.registered {
		if r == v {
			return true
		}
	}
	return false
}

// ask is what an action does with the two variables: GET the URL with
// &audience= appended and the secret as a bearer token.
func ask(t *testing.T, env map[string]string, audience string) (int, map[string]string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		env[idtoken.URLVar]+"&audience="+url.QueryEscape(audience), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env[idtoken.TokenVar])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var body map[string]string
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatalf("the endpoint answered %d with %q, which is not a JSON object", resp.StatusCode, b)
	}
	return resp.StatusCode, body
}

func TestIDToken_AStepsRequestAtTheLoopbackEndpointIsGrantedByTheControlPlane(t *testing.T) {
	h, srv := idTokenHarness(t, protocol.Version, nil)
	expires := time.Now().Add(5 * time.Minute).UTC().Truncate(time.Second)
	token := fakeJWT("jti-7f3a", googleAudience)
	h.CP.AnswerIDTokens(func(_ *websocket.Conn, req protocol.IDTokenRequest) (protocol.Ack, bool) {
		return protocol.Ack{OK: true, RunID: req.RunID, IDToken: token, ExpiresAt: &expires}, true
	})

	log := &jobLog{}
	ticket := openFor(t, h, srv, "r_deploy", log)

	status, body := ask(t, ticket.Env(), googleAudience)
	if status != http.StatusOK || body["value"] != token {
		t.Fatalf("got %d %v, want 200 with the control plane's token", status, body)
	}
	got := h.CP.IDTokenRequests()
	if len(got) != 1 || got[0] != (protocol.IDTokenRequest{RunID: "r_deploy", Audience: googleAudience}) {
		t.Errorf("the control plane was asked %+v, want one request for r_deploy and the audience", got)
	}
	if !log.holds(token) || !log.holds(ticket.Env()[idtoken.TokenVar]) {
		t.Error("the token and the request secret are not both registered with the job's redactor")
	}
	line := log.text()
	for _, want := range []string{googleAudience, "granted", "jti-7f3a", expires.Format(time.RFC3339)} {
		if !strings.Contains(line, want) {
			t.Errorf("the job's log line %q does not say %q", line, want)
		}
	}
	if strings.Contains(line, token) {
		t.Error("the job's log line holds the token")
	}
	if addr := srv.Addr(); !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Errorf("the endpoint listens on %q, not loopback (INV-1)", addr)
	}
}

func TestIDToken_EachDenialFromTheControlPlaneReachesTheStepAs403NamingItsCode(t *testing.T) {
	h, srv := idTokenHarness(t, protocol.Version, nil)
	codes := []protocol.ErrorCode{
		protocol.ErrIDTokenAudience, protocol.ErrIDTokenDisabled, protocol.ErrIDTokenMachine,
		protocol.ErrIDTokenNotRunning, protocol.ErrIDTokenNotWorkflow, protocol.ErrIDTokenTenant,
		protocol.ErrIDTokenPermission, protocol.ErrIDTokenFork, protocol.ErrIDTokenEnvironment,
		protocol.ErrIDTokenLimit,
	}
	for _, code := range codes {
		t.Run(string(code), func(t *testing.T) {
			h.CP.AnswerIDTokens(func(_ *websocket.Conn, req protocol.IDTokenRequest) (protocol.Ack, bool) {
				return protocol.Ack{RunID: req.RunID, Code: code}, true
			})
			log := &jobLog{}
			ticket := openFor(t, h, srv, "r_deploy", log)

			status, body := ask(t, ticket.Env(), googleAudience)
			if status != http.StatusForbidden || !strings.Contains(body["message"], string(code)) {
				t.Errorf("got %d %v, want 403 naming %s", status, body, code)
			}
			if !strings.Contains(log.text(), "denied, "+string(code)+": "+idtoken.Advice(code)) {
				t.Errorf("the job's log %q does not name the denial and what to change", log.text())
			}
		})
	}
}

func TestIDToken_AControlPlaneOlderThan2_11IsSentNoFrameAndTheStepGets503(t *testing.T) {
	h, srv := idTokenHarness(t, "2.10", nil)
	log := &jobLog{}
	ticket := openFor(t, h, srv, "r_deploy", log)

	if status, body := ask(t, ticket.Env(), googleAudience); status != http.StatusServiceUnavailable {
		t.Errorf("got %d %v, want 503", status, body)
	}
	if _, _, err := h.IDToken(t.Context(), "r_deploy", googleAudience); !errors.Is(err, ErrIDTokenUnsupported) {
		t.Errorf("IDToken = %v, want ErrIDTokenUnsupported", err)
	}
	// A frame sent after the request would arrive before anything sent after
	// it; a claim is that something, and its ack proves the link drained.
	if err := h.Claim(t.Context(), "r_after"); err != nil {
		t.Fatal(err)
	}
	if got := h.CP.IDTokenRequests(); len(got) != 0 {
		t.Errorf("a 2.10 control plane was sent %d id_token frame(s); it would refuse the envelope", len(got))
	}
	if !strings.Contains(log.text(), "not issued") {
		t.Errorf("the job's log %q does not say the token was not issued", log.text())
	}
}

func TestIDToken_ARequestWhoseAnswerIsLostToADroppedLinkFailsAndIsNotReplayed(t *testing.T) {
	h, srv := idTokenHarness(t, protocol.Version, nil)
	h.CP.AnswerIDTokens(func(conn *websocket.Conn, _ protocol.IDTokenRequest) (protocol.Ack, bool) {
		_ = conn.CloseNow() // the link drops between the request and its answer
		return protocol.Ack{}, false
	})
	ticket := openFor(t, h, srv, "r_deploy", nil)

	if status, body := ask(t, ticket.Env(), googleAudience); status != http.StatusServiceUnavailable {
		t.Errorf("got %d %v, want 503: a lost answer is the step's to ask again", status, body)
	}
	// A replay would be the reconnect's own doing, so would be sent by the
	// time the second session has finished connecting; the claim after it,
	// answered, proves the link has carried everything sent before.
	h.AwaitOnConnect(t, 2)
	if err := h.Claim(t.Context(), "r_after"); err != nil {
		t.Fatal(err)
	}
	if got := h.CP.IDTokenRequests(); len(got) != 1 {
		t.Errorf("the control plane saw %d id_token frames; the one whose answer was lost was replayed", len(got))
	}
}

func TestIDToken_AControlPlaneThatDoesNotAnswerInTimeIsAFailureNotAWait(t *testing.T) {
	h, _ := idTokenHarness(t, protocol.Version, func(o *harnessOptions) {
		o.idTokenTimeout = 200 * time.Millisecond
	})
	h.CP.AnswerIDTokens(func(*websocket.Conn, protocol.IDTokenRequest) (protocol.Ack, bool) {
		return protocol.Ack{}, false
	})
	start := time.Now()
	_, _, err := h.IDToken(t.Context(), "r_deploy", googleAudience)
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("IDToken = %v, want a timeout", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("an unanswered request took %s; it is bounded by the id_token timeout", took)
	}
}

func TestIDToken_AnAcceptanceWithNoTokenIsNotATokenGranted(t *testing.T) {
	h, _ := idTokenHarness(t, protocol.Version, nil)
	h.CP.AnswerIDTokens(func(*websocket.Conn, protocol.IDTokenRequest) (protocol.Ack, bool) {
		return protocol.Ack{OK: true}, true
	})
	var denied *IDTokenDenied
	if _, _, err := h.IDToken(t.Context(), "r_deploy", googleAudience); err == nil || errors.As(err, &denied) {
		t.Errorf("IDToken = %v, want an error that is not a denial", err)
	}
}

func TestIDToken_ARefusalWithNoCodeOrAnotherCodeReachesTheStepAs503(t *testing.T) {
	// latem-cloud's gateway answers ok:false with no code when it cannot reach
	// its backend. That is an outage, not a denial: @actions/core asks again
	// after a 5xx and gives up after a 403.
	h, srv := idTokenHarness(t, protocol.Version, nil)
	for name, code := range map[string]protocol.ErrorCode{"no code": "", "a code from elsewhere": protocol.ErrExecutor} {
		t.Run(name, func(t *testing.T) {
			h.CP.AnswerIDTokens(func(_ *websocket.Conn, req protocol.IDTokenRequest) (protocol.Ack, bool) {
				return protocol.Ack{RunID: req.RunID, Code: code, Error: "backend unreachable"}, true
			})
			var denied *IDTokenDenied
			if _, _, err := h.IDToken(t.Context(), "r_deploy", googleAudience); err == nil || errors.As(err, &denied) {
				t.Errorf("IDToken = %v, want an error that is not a denial", err)
			}
			log := &jobLog{}
			ticket := openFor(t, h, srv, "r_deploy", log)
			if status, body := ask(t, ticket.Env(), googleAudience); status != http.StatusServiceUnavailable {
				t.Errorf("got %d %v, want 503", status, body)
			}
			if !strings.Contains(log.text(), "backend unreachable") {
				t.Errorf("the job's log %q does not carry the control plane's words", log.text())
			}
		})
	}
}

func TestIDToken_AReconnectToAnOlderControlPlaneIsSentNoFrame(t *testing.T) {
	h, srv := idTokenHarness(t, protocol.Version, nil)
	ticket := openFor(t, h, srv, "r_deploy", nil)

	// The next connection is to a control plane that says 2.10: a rollback,
	// or a load balancer that put this agent on an older replica.
	h.CP.SetHello(&helloFrame{MachineID: "mch_test", Version: "2.10"})
	h.CP.Partition()
	h.CP.Heal()
	h.AwaitOnConnect(t, 2)
	awaitSessionHello(t, h, "2.10")

	if _, _, err := h.IDToken(t.Context(), "r_deploy", googleAudience); !errors.Is(err, ErrIDTokenUnsupported) {
		t.Errorf("IDToken = %v, want ErrIDTokenUnsupported", err)
	}
	if status, body := ask(t, ticket.Env(), googleAudience); status != http.StatusServiceUnavailable {
		t.Errorf("got %d %v, want 503", status, body)
	}
	if err := h.Claim(t.Context(), "r_after"); err != nil {
		t.Fatal(err)
	}
	if got := h.CP.IDTokenRequests(); len(got) != 0 {
		t.Errorf("a 2.10 control plane was sent %d id_token frame(s) after a reconnect", len(got))
	}
}

func TestIDToken_BeforeANewConnectionsHelloTheStepIsAnsweredWithoutAsking(t *testing.T) {
	h, srv := idTokenHarness(t, protocol.Version, func(o *harnessOptions) {
		o.idTokenTimeout = 5 * time.Second
	})
	ticket := openFor(t, h, srv, "r_deploy", nil)

	// The next connection says nothing first. The last hello said 2.11, and
	// what the resume needs of it still stands, but it was another
	// connection's word (PROTOCOL.md §4.10).
	h.CP.SetHello(nil)
	h.CP.Partition()
	h.CP.Heal()
	h.AwaitOnConnect(t, 2)
	h.mu.Lock()
	last := h.peerVersion
	h.mu.Unlock()
	if last != protocol.Version {
		t.Errorf("peerVersion = %q after a reconnect; the other version gates read it", last)
	}

	start := time.Now()
	if _, _, err := h.IDToken(t.Context(), "r_deploy", googleAudience); !errors.Is(err, ErrIDTokenUnsupported) {
		t.Errorf("IDToken = %v, want ErrIDTokenUnsupported", err)
	}
	if status, _ := ask(t, ticket.Env(), googleAudience); status != http.StatusServiceUnavailable {
		t.Errorf("got %d, want 503", status)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("answering took %s; with no hello there is nothing to wait for", took)
	}
	if err := h.Claim(t.Context(), "r_after"); err != nil {
		t.Fatal(err)
	}
	if got := h.CP.IDTokenRequests(); len(got) != 0 {
		t.Errorf("%d id_token frame(s) went out before the connection's hello", len(got))
	}
}

func TestIDToken_OnlyARunTheControlPlaneSentMayOpenATicket(t *testing.T) {
	h, srv := idTokenHarness(t, protocol.Version, nil)

	// A run in the queue that no control plane sent: a local client's, which
	// may claim any origin it likes.
	seedRun(t, h.DB, "r_local", protocol.StateQueued)
	if _, err := srv.Open(idtoken.Job{RunID: "r_local"}); !errors.Is(err, idtoken.ErrNotDelivered) {
		t.Errorf("Open for a run the control plane never sent = %v, want ErrNotDelivered", err)
	}

	sendRun(t, h, "r_sent")
	if !h.Delivered("r_sent") {
		t.Fatal("a run the control plane sent is not vouched for")
	}
	if err := h.Report(t.Context(), "r_sent", protocol.Update{State: protocol.StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	if h.Delivered("r_sent") {
		t.Error("a run that has ended is still vouched for")
	}
}
