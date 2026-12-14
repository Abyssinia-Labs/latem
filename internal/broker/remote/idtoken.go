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
// with ok false, and one of the E_ID_TOKEN_* codes (A121). It is final for
// that request, as a token is.
type IDTokenDenied struct {
	Code protocol.ErrorCode
	// Msg is the control plane's own words, if it said any.
	Msg string
}

func (e *IDTokenDenied) Error() string {
	switch {
	case e.Msg != "" && e.Code != "":
		return fmt.Sprintf("the control plane denied the identity token: %s (%s)", e.Msg, e.Code)
	case e.Code != "":
		return fmt.Sprintf("the control plane denied the identity token (%s)", e.Code)
	case e.Msg != "":
		return "the control plane denied the identity token: " + e.Msg
	}
	return "the control plane denied the identity token without saying why"
}

// DenialCode is the code the job is told. A refusal that named none is
// reported as it came, with an empty code.
func (e *IDTokenDenied) DenialCode() protocol.ErrorCode { return e.Code }

// SpeaksIDToken reports whether the control plane's last hello said 2.11 or
// later, so takes an id_token frame (A121).
func (b *Broker) SpeaksIDToken() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return protocol.SupportsIDToken(b.peerVersion)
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
	if !b.SpeaksIDToken() {
		return "", time.Time{}, ErrIDTokenUnsupported
	}

	ctx, cancel := context.WithTimeout(ctx, b.idTokenTimeout)
	defer cancel()
	ack, err := b.request(ctx, frame{Kind: kindIDToken, IDToken: &req})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", time.Time{}, fmt.Errorf("remote: the control plane did not answer an %s frame within %s",
				kindIDToken, b.idTokenTimeout)
		}
		return "", time.Time{}, err
	}
	if !ack.OK {
		return "", time.Time{}, &IDTokenDenied{Code: ack.Code, Msg: ack.Error}
	}
	if ack.IDToken == "" || ack.ExpiresAt == nil {
		// The ack decoded, so the two fields agree; an acceptance with neither
		// is a control plane that said yes and sent nothing to say it with.
		return "", time.Time{}, errors.New("remote: the control plane accepted an id_token frame and sent no token")
	}
	return ack.IDToken, *ack.ExpiresAt, nil
}
