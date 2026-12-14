package idtoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

const audience = "https://broker.example/testflight"

// issuer is a control plane that answers every request with a token naming
// the run it was asked for, or with err. It sent every run but those in
// notSent. With hold set, it answers nothing until the question is withdrawn,
// and reports how it was withdrawn on gaveUp.
type issuer struct {
	mu      sync.Mutex
	asked   []protocol.IDTokenRequest
	err     error
	notSent map[string]bool
	hold    bool
	gaveUp  chan error
}

func (f *issuer) Delivered(runID string) bool { return !f.notSent[runID] }

func (f *issuer) IDToken(ctx context.Context, runID, aud string) (string, time.Time, error) {
	f.mu.Lock()
	f.asked = append(f.asked, protocol.IDTokenRequest{RunID: runID, Audience: aud})
	hold, err := f.hold, f.err
	f.mu.Unlock()
	if hold {
		<-ctx.Done()
		f.gaveUp <- ctx.Err()
		return "", time.Time{}, ctx.Err()
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return jwt("jti-"+runID, aud), time.Now().Add(5 * time.Minute), nil
}

func (f *issuer) requests() []protocol.IDTokenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]protocol.IDTokenRequest(nil), f.asked...)
}

type denied struct{ code protocol.ErrorCode }

func (d denied) Error() string                  { return "denied " + string(d.code) }
func (d denied) DenialCode() protocol.ErrorCode { return d.code }

func jwt(jti, aud string) string {
	enc := base64.RawURLEncoding
	claims, _ := json.Marshal(map[string]string{"jti": jti, "aud": aud})
	return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString(claims) + "." + enc.EncodeToString([]byte("sig"))
}

func newServer(t *testing.T, iss Issuer) *Server {
	t.Helper()
	s := New(Options{Issuer: iss})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

type log struct {
	mu    sync.Mutex
	lines []string
}

func (l *log) note(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *log) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func open(t *testing.T, s *Server, runID string) (*Ticket, *log) {
	t.Helper()
	l := &log{}
	tk, err := s.Open(Job{RunID: runID, Note: l.note})
	if err != nil {
		t.Fatal(err)
	}
	return tk, l
}

func get(t *testing.T, rawURL, secret string) (int, map[string]string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var body map[string]string
	_ = json.Unmarshal(b, &body)
	return resp.StatusCode, body
}

func withAudience(env map[string]string, aud string) string {
	return env[URLVar] + "&audience=" + url.QueryEscape(aud)
}

func TestServer_NothingListensUntilTheFirstJobThatMayAsk(t *testing.T) {
	s := newServer(t, &issuer{})
	if s.Addr() != "" {
		t.Fatalf("the endpoint listens at %s before any job asked for it", s.Addr())
	}
	tk, _ := open(t, s, "r1")
	defer tk.Close()
	if !strings.HasPrefix(s.Addr(), "127.0.0.1:") {
		t.Errorf("the endpoint listens on %q, not loopback (INV-1)", s.Addr())
	}
	env := tk.Env()
	if want := "http://" + s.Addr() + "/id-token?api-version=1"; env[URLVar] != want {
		t.Errorf("%s = %q, want %q: actions append &audience=", URLVar, env[URLVar], want)
	}
	if len(env[TokenVar]) != 64 {
		t.Errorf("%s is %d characters, want 64: 256 bits, hex", TokenVar, len(env[TokenVar]))
	}
}

func TestServer_AnAddressThatIsNotLoopbackIsRefused(t *testing.T) {
	s := New(Options{Addr: "0.0.0.0:0", Issuer: &issuer{}})
	_, err := s.Open(Job{RunID: "r1"})
	if err == nil {
		t.Fatal("the endpoint bound every interface (INV-1)")
	}
	if errors.Is(err, ErrNotDelivered) {
		t.Fatalf("refused for the wrong reason, so the address was never tried: %v", err)
	}
}

func TestServer_ARunTheControlPlaneDidNotSendGetsNoTicket(t *testing.T) {
	// A local client may queue a run and call its origin anything; only the
	// control plane's own word that it sent the run opens a ticket.
	s := newServer(t, &issuer{notSent: map[string]bool{"r_local": true}})
	if _, err := s.Open(Job{RunID: "r_local"}); !errors.Is(err, ErrNotDelivered) {
		t.Errorf("a run the control plane did not send: %v, want ErrNotDelivered", err)
	}
	if s.Addr() != "" {
		t.Errorf("the endpoint started listening for a run it refused, at %s", s.Addr())
	}
	if _, err := New(Options{}).Open(Job{RunID: "r1"}); !errors.Is(err, ErrNotDelivered) {
		t.Errorf("with no control plane at all: %v, want ErrNotDelivered", err)
	}
}

func TestServer_TwoJobsOnOneAgentEachGetTokensOnlyForThemselves(t *testing.T) {
	iss := &issuer{}
	s := newServer(t, iss)
	a, _ := open(t, s, "r_a")
	defer a.Close()
	b, _ := open(t, s, "r_b")
	defer b.Close()
	if a.Env()[TokenVar] == b.Env()[TokenVar] {
		t.Fatal("two jobs were given the same request secret")
	}

	for _, c := range []struct {
		tk  *Ticket
		run string
	}{{a, "r_a"}, {b, "r_b"}} {
		status, body := get(t, withAudience(c.tk.Env(), audience), c.tk.Env()[TokenVar])
		if status != http.StatusOK || JTI(body["value"]) != "jti-"+c.run {
			t.Errorf("%s's secret got %d %v, want a token for %s", c.run, status, body, c.run)
		}
	}
	got := iss.requests()
	if len(got) != 2 || got[0].RunID != "r_a" || got[1].RunID != "r_b" {
		t.Errorf("the control plane was asked for %+v", got)
	}

	// One job's URL with another's secret is the other's request: the secret
	// picks the job, and the URL names none.
	status, body := get(t, withAudience(a.Env(), audience), b.Env()[TokenVar])
	if status != http.StatusOK || JTI(body["value"]) != "jti-r_b" {
		t.Errorf("job b's secret at job a's URL got %d %v, want b's token", status, body)
	}
	if status, _ := get(t, withAudience(a.Env(), audience), strings.Repeat("0", 64)); status != http.StatusUnauthorized {
		t.Errorf("a secret no job holds got %d, want 401", status)
	}
	if status, _ := get(t, withAudience(a.Env(), audience), ""); status != http.StatusUnauthorized {
		t.Errorf("no secret got %d, want 401", status)
	}
}

func TestServer_ARequestAfterTheJobEndsGets401(t *testing.T) {
	iss := &issuer{}
	s := newServer(t, iss)
	tk, l := open(t, s, "r1")
	env := tk.Env()
	if status, _ := get(t, withAudience(env, audience), env[TokenVar]); status != http.StatusOK {
		t.Fatalf("while the job runs: %d", status)
	}
	held := tk.Forbidden()
	if len(held) != 2 {
		t.Errorf("the job holds %d values to keep out of artifacts, want its secret and its token", len(held))
	}
	tk.Close()
	// What a scan already holds is its own copy: Close zeroes the ticket's,
	// and an artifact of 64 NUL bytes is not the secret.
	if string(held[0]) != env[TokenVar] {
		t.Error("closing the job changed a value an artifact scan was already holding")
	}
	if tk.Forbidden() != nil {
		t.Error("a job that has ended still reports values to look for")
	}
	before := l.text()
	if status, _ := get(t, withAudience(env, audience), env[TokenVar]); status != http.StatusUnauthorized {
		t.Errorf("after the job ended: %d, want 401", status)
	}
	if len(iss.requests()) != 1 {
		t.Error("the control plane was asked for a job that has ended")
	}
	if l.text() != before {
		t.Error("a line was written to the log of a job that has ended")
	}
}

func TestServer_AnAudienceTheAgentCanSeeIsWrongIsDeniedWithoutAsking(t *testing.T) {
	iss := &issuer{}
	s := newServer(t, iss)
	tk, l := open(t, s, "r1")
	defer tk.Close()
	env := tk.Env()
	for name, u := range map[string]string{
		"none":      env[URLVar],
		"empty":     withAudience(env, ""),
		"two":       withAudience(env, audience) + "&audience=other",
		"too long":  withAudience(env, strings.Repeat("a", protocol.MaxAudienceLength+1)),
		"not ASCII": withAudience(env, "https://é.example"),
	} {
		t.Run(name, func(t *testing.T) {
			status, body := get(t, u, env[TokenVar])
			if status != http.StatusForbidden || !strings.Contains(body["message"], string(protocol.ErrIDTokenAudience)) {
				t.Errorf("got %d %v, want 403 naming %s", status, body, protocol.ErrIDTokenAudience)
			}
		})
	}
	if len(iss.requests()) != 0 {
		t.Errorf("the control plane was asked %d times for audiences the agent refuses", len(iss.requests()))
	}
	if !strings.Contains(l.text(), "denied, "+string(protocol.ErrIDTokenAudience)) {
		t.Errorf("the job's log does not say why: %q", l.text())
	}
}

func TestServer_NoAnswerFromTheControlPlaneIs503(t *testing.T) {
	s := newServer(t, &issuer{err: errors.New("remote: not connected to the control plane")})
	tk, l := open(t, s, "r1")
	defer tk.Close()
	status, body := get(t, withAudience(tk.Env(), audience), tk.Env()[TokenVar])
	if status != http.StatusServiceUnavailable || !strings.Contains(body["message"], "not connected") {
		t.Errorf("got %d %v, want 503 saying why", status, body)
	}
	if !strings.Contains(l.text(), "not issued") {
		t.Errorf("the job's log does not say: %q", l.text())
	}
}

func TestServer_ARefusalThatIsNotATokenDenialIs503(t *testing.T) {
	// The control plane's gateway answers ok:false with no code when its own
	// backend is down, and a code from elsewhere in the table says nothing
	// about this token. @actions/core retries a 5xx and gives up on a 403, so
	// neither may be a 403.
	for name, code := range map[string]protocol.ErrorCode{"no code": "", "a code from elsewhere": protocol.ErrExecutor} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t, &issuer{err: denied{code}})
			tk, l := open(t, s, "r1")
			defer tk.Close()
			status, body := get(t, withAudience(tk.Env(), audience), tk.Env()[TokenVar])
			if status != http.StatusServiceUnavailable {
				t.Errorf("got %d %v, want 503", status, body)
			}
			if strings.Contains(l.text(), ": denied,") || !strings.Contains(l.text(), "not issued") {
				t.Errorf("the job's log calls it a denial: %q", l.text())
			}
		})
	}
}

func TestServer_AJobThatEndsWhileTheControlPlaneIsAskedWithdrawsTheQuestion(t *testing.T) {
	iss := &issuer{hold: true, gaveUp: make(chan error, 1)}
	s := newServer(t, iss)
	tk, l := open(t, s, "r1")
	env := tk.Env()

	answered := make(chan int, 1)
	go func() {
		status, _ := get(t, withAudience(env, audience), env[TokenVar])
		answered <- status
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(iss.requests()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the control plane was never asked")
		}
		time.Sleep(5 * time.Millisecond)
	}
	before := l.text()
	tk.Close()

	select {
	case err := <-iss.gaveUp:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the question ended with %v, want it withdrawn", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the job ended and the question to the control plane is still out")
	}
	if status := <-answered; status != http.StatusUnauthorized {
		t.Errorf("the step got %d, want 401: its job has ended", status)
	}
	if l.text() != before {
		t.Errorf("a line was written to the log of a job that has ended: %q", l.text())
	}
}

func TestServer_ADenialIs403NamingTheCodeAndWhatToChange(t *testing.T) {
	s := newServer(t, &issuer{err: denied{protocol.ErrIDTokenPermission}})
	tk, l := open(t, s, "r1")
	defer tk.Close()
	status, body := get(t, withAudience(tk.Env(), audience), tk.Env()[TokenVar])
	if status != http.StatusForbidden || !strings.Contains(body["message"], "E_ID_TOKEN_PERMISSION") ||
		!strings.Contains(body["message"], "id-token: write") {
		t.Errorf("got %d %v", status, body)
	}
	if !strings.Contains(l.text(), `audience "`+audience+`": denied, E_ID_TOKEN_PERMISSION`) {
		t.Errorf("the job's log line is %q", l.text())
	}
}

func TestServer_TheSecretAndEachTokenAreRegisteredBeforeTheyAreHandedOver(t *testing.T) {
	var mu sync.Mutex
	var registered []string
	// received is set the moment the step sees the first byte of an answer.
	// Registering waits a little and then looks: an endpoint that answered
	// first would have been heard by then.
	var received atomic.Bool
	var early atomic.Bool
	s := newServer(t, &issuer{})
	tk, err := s.Open(Job{RunID: "r1", Register: func(v []byte) {
		time.Sleep(50 * time.Millisecond)
		if received.Load() {
			early.Store(true)
		}
		mu.Lock()
		defer mu.Unlock()
		registered = append(registered, string(v))
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer tk.Close()
	mu.Lock()
	if len(registered) != 1 || registered[0] != tk.Env()[TokenVar] {
		t.Errorf("Open registered %d value(s), want the request secret before it returned", len(registered))
	}
	mu.Unlock()

	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { received.Store(true) }}
	ctx := httptrace.WithClientTrace(t.Context(), trace)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, withAudience(tk.Env(), audience), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tk.Env()[TokenVar])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	_ = resp.Body.Close()

	if !received.Load() {
		t.Fatal("the trace never saw an answer, so proves nothing")
	}
	if early.Load() {
		t.Error("the step had an answer before the token was registered with the job's redactor")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(registered) != 2 || registered[1] != body["value"] {
		t.Error("the token was not registered with the job's redactor")
	}
}

func TestServer_OnlyItsOwnPathAndMethodsAreAnswered(t *testing.T) {
	s := newServer(t, &issuer{})
	tk, _ := open(t, s, "r1")
	defer tk.Close()
	if status, _ := get(t, "http://"+s.Addr()+"/metrics", tk.Env()[TokenVar]); status != http.StatusNotFound {
		t.Errorf("another path: %d", status)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, withAudience(tk.Env(), audience), nil)
	req.Header.Set("Authorization", "Bearer "+tk.Env()[TokenVar])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE: %d", resp.StatusCode)
	}
}

func TestJTI_IsReadFromTheTokenWithoutVerifyingIt(t *testing.T) {
	enc := base64.RawURLEncoding
	for name, c := range map[string]struct{ token, want string }{
		"a token":            {jwt("abc-123", audience), "abc-123"},
		"not three parts":    {"abc.def", ""},
		"not base64":         {"a.%%%.c", ""},
		"no jti":             {"a." + enc.EncodeToString([]byte(`{"aud":"x"}`)) + ".c", ""},
		"a number":           {"a." + enc.EncodeToString([]byte(`{"jti":7}`)) + ".c", ""},
		"a jti with a space": {"a." + enc.EncodeToString([]byte(`{"jti":"a b"}`)) + ".c", ""},
	} {
		if got := JTI(c.token); got != c.want {
			t.Errorf("%s: JTI = %q, want %q", name, got, c.want)
		}
	}
}
