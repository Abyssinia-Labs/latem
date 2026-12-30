package remote

import (
	"context"
	"errors"
	"fmt"

	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Refusal is an inbound command turned down, with the §21 code its ack
// carries.
type Refusal struct {
	Code protocol.ErrorCode
	Msg  string
}

func (r *Refusal) Error() string { return string(r.Code) + ": " + r.Msg }

// handleSetup answers a `setup` (A124). Its shape was read by the decoder; an
// id this machine has is answered as a repeated `run` is, so nothing is
// installed twice; and the rest is the agent's to decide. A refused one has a
// row like any refused run, whose end is reported.
func (b *Broker) handleSetup(ctx context.Context, id string, cmd protocol.Command) {
	runID := cmd.Setup.ID
	err := b.acceptSetup(ctx, *cmd.Setup)
	if err == nil {
		b.vouch(runID)
		b.reply(ctx, id, protocol.Ack{OK: true, RunID: runID})
		if !b.deliver(cmd) {
			b.log.Warn("setup queued but not delivered to the agent; the runner pool will claim it from the queue", "run_id", runID)
		}
		return
	}
	ack := protocol.Ack{RunID: runID, Error: err.Error()}
	var refusal *Refusal
	if errors.As(err, &refusal) {
		ack.Code, ack.Error = refusal.Code, refusal.Msg
	}
	b.reply(ctx, id, ack)
	if refusal != nil {
		select { // its rejected is owed
		case b.owedRing <- struct{}{}:
		default:
		}
	}
}

func (b *Broker) acceptSetup(ctx context.Context, req protocol.SetupRequest) error {
	switch have, err := b.st.Get(ctx, req.ID); {
	case err == nil && have.State.IsTerminal():
		return fmt.Errorf("remote: run %s already finished as %s", req.ID, have.State)
	case err == nil && have.State == protocol.StateQueued:
		// As a repeated run is: on the queue, whatever became of the first
		// time.
		return b.st.Enqueue(ctx, req.ID, 0)
	case err == nil:
		return nil
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	if b.setup == nil {
		return &Refusal{Code: protocol.ErrSetupOff, Msg: "this agent installs no tools"}
	}
	return b.setup(ctx, req)
}
