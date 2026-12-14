package remote

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// DefaultIDTokenTimeout bounds one identity token request (A121): the frame,
// the control plane's checks, its signature and the ack. A job's step is
// waiting on the loopback endpoint for this answer, and a control plane that
// has not answered in ten seconds is one the step should hear about and ask
// again, not one it should wait thirty for.
const DefaultIDTokenTimeout = 10 * time.Second

// ErrIDTokenUnsupported is a control plane that has not said 2.11 in its hello
// (A121), or has said nothing yet. Nothing is sent: an older control plane
// decodes the envelope strictly and would refuse the frame, and the job would
// wait for an answer that never comes.
var ErrIDTokenUnsupported = errors.New("remote: the control plane does not issue identity tokens (it has not said protocol 2.11)")

// IDTokenDenied is the control plane's refusal of an identity token: an ack
// with ok false and one of the E_ID_TOKEN_* codes (A121). It is final for
// that request, as a token is. An ok false with any other code, or none, is
// not a denial: it is a control plane that could not decide, and comes back
// as a plain error the job may ask again after.
type IDTokenDenied struct {
	Code protocol.ErrorCode
	// Msg is the control plane's own words, if it said any.
	Msg string
}

func (e *IDTokenDenied) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("the control plane denied the identity token: %s (%s)", e.Msg, e.Code)
	}
	return fmt.Sprintf("the control plane denied the identity token (%s)", e.Code)
}

// DenialCode is the E_ID_TOKEN_* code the job is told.
func (e *IDTokenDenied) DenialCode() protocol.ErrorCode { return e.Code }

// vouch records a run this transport queued from a control plane's command.
func (b *Broker) vouch(runID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.delivered == nil {
		b.delivered = map[string]struct{}{}
	}
	b.delivered[runID] = struct{}{}
}

// Delivered reports whether a control plane sent this run to this agent, in
// this process, and it has not ended (A121). A run a local client queued is
// not, whatever origin kind it claimed: only a run the control plane can
// vouch for may ask it for an identity token.
func (b *Broker) Delivered(runID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.delivered[runID]
	return ok
}

// SpeaksIDToken reports whether the current connection's hello said 2.11 or
// later, so takes an id_token frame (A121). It is false between connections
// and before a new connection's hello. [Broker.IDToken] checks again, under
// the lock that picks the connection it sends on.
func (b *Broker) SpeaksIDToken() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn != nil && protocol.SupportsIDToken(b.sessionVersion)
}

// IDToken asks the control plane for an identity token for a job this agent
// is running, for one audience (A121). It returns the token and when it
// expires, an [*IDTokenDenied] for a refusal, or another error when there was
// no answer: [ErrIDTokenUnsupported], [ErrDisconnected], a timeout.
//
// The request is never replayed. It is not remembered for the next
// connection, and an answer lost to a dropped link is an error here, which the
// job hears and asks again: a token is good for minutes, and an old request
// answered late is worth less than a fresh one. The token lives in the ack
// and the return value and nowhere else in this package — no log line, no
// buffer that outlives the call.
func (b *Broker) IDToken(ctx context.Context, runID, audience string) (string, time.Time, error) {
	req := protocol.IDTokenRequest{RunID: runID, Audience: audience}
	if err := req.Validate(); err != nil {
		return "", time.Time{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, b.idTokenTimeout)
	defer cancel()
	ack, err := b.requestIf(ctx, frame{Kind: kindIDToken, IDToken: &req}, protocol.SupportsIDToken)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", time.Time{}, fmt.Errorf("remote: the control plane did not answer an %s frame within %s",
				kindIDToken, b.idTokenTimeout)
		}
		return "", time.Time{}, err
	}
	if !ack.OK {
		if ack.Code.IDTokenDenial() {
			return "", time.Time{}, &IDTokenDenied{Code: ack.Code, Msg: ack.Error}
		}
		// No code, or one that is not about tokens: the control plane could
		// not answer (its own backend unreachable, say), which the step hears
		// as a 503 and may ask again after.
		why := ack.Error
		if why == "" {
			why = "no reason given"
		}
		if ack.Code != "" {
			why += " (" + string(ack.Code) + ")"
		}
		return "", time.Time{}, fmt.Errorf("remote: the control plane could not answer an %s frame: %s", kindIDToken, why)
	}
	if ack.IDToken == "" || ack.ExpiresAt == nil {
		// The ack decoded, so the two fields agree; an acceptance with neither
		// is a control plane that said yes and sent nothing to say it with.
		return "", time.Time{}, errors.New("remote: the control plane accepted an id_token frame and sent no token")
	}
	return ack.IDToken, *ack.ExpiresAt, nil
}
