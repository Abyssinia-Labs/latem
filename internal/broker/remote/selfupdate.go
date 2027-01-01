package remote

import (
	"context"
	"errors"
	"fmt"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// handleSelfUpdate answers a `self_update` (A136). Whether this machine obeys
// is the agent's to say, which reads its config.toml. Nothing here outlives the
// connection: an action the ack was lost of is sent again, and doing any of
// them twice is doing it once.
func (b *Broker) handleSelfUpdate(ctx context.Context, id string, req protocol.SelfUpdateRequest) {
	ack := protocol.Ack{OK: true, RunID: req.ID}
	err := error(&Refusal{Code: protocol.ErrUpdateUnavailable, Msg: "this agent does not update itself"})
	if b.selfUpdate != nil {
		err = b.selfUpdate(ctx, req)
	}
	if err != nil {
		ack.OK, ack.Error = false, err.Error()
		var refusal *Refusal
		if errors.As(err, &refusal) {
			ack.Code, ack.Error = refusal.Code, refusal.Msg
		}
	}
	b.reply(ctx, id, ack)
}

// MaySelfUpdate asks the control plane whether this machine may install a
// release it found by itself, or another of its owner's goes first (A136). why
// is the control plane's own words for a no. An error is no answer, and the
// caller asks again later.
//
// A control plane from before 2.19 has no say, and neither has one that refused
// this machine's token: both are a yes, as they were before.
func (b *Broker) MaySelfUpdate(ctx context.Context, version string) (ok bool, why string, err error) {
	ask := protocol.SelfUpdateAsk{Version: version}
	if err := ask.Validate(); err != nil {
		return false, "", err
	}
	b.mu.Lock()
	revoked, conn, heard := b.revoked, b.conn, b.heard
	b.mu.Unlock()
	switch {
	case revoked:
		return true, "", nil
	case conn == nil:
		return false, "", ErrDisconnected
	}
	// Until it has said hello, what it speaks is not known.
	select {
	case <-heard:
	case <-ctx.Done():
		return false, "", ctx.Err()
	}
	b.mu.Lock()
	conn, speaks := b.conn, b.sessionVersion
	b.mu.Unlock()
	switch {
	case conn == nil:
		return false, "", ErrDisconnected
	case !protocol.SupportsSelfUpdate(speaks):
		return true, "", nil
	}
	ack, err := b.requestIf(ctx, frame{Kind: kindSelfUpdate, SelfUpdate: &ask}, protocol.SupportsSelfUpdate)
	switch {
	case err != nil:
		return false, "", fmt.Errorf("remote: asking whether to update: %w", err)
	case ack.OK:
		return true, "", nil
	case ack.Code == protocol.ErrUpdateHeld:
		return false, ack.Error, nil
	default:
		return false, "", fmt.Errorf("remote: asking whether to update: %s", ackReason(ack))
	}
}
