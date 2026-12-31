package executor

import (
	"context"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Measurable is an [Env] that can say what its run uses (A134). It is asked
// about once a second while steps run, so an answer has to be cheap, and it
// must never hold up a step.
type Measurable interface {
	// Usage is what the run has used until now and holds at this moment.
	Usage(ctx context.Context) (Usage, error)
	// CPUWait is for how long, since the environment was made, at least one of
	// the run's processes had to wait for a CPU. It is asked once, after the
	// last step. False where the system does not say.
	CPUWait(ctx context.Context) (time.Duration, bool)
}

// Usage is one reading of a run.
type Usage struct {
	Method protocol.UsageMethod
	// At is when it was read, by the clock of whatever read it.
	At time.Time
	// CPU is the CPU time used so far. It only grows.
	CPU time.Duration
	// Memory is what is held now, and HasMemory whether that is known.
	Memory    int64
	HasMemory bool
	// CPUs and MemoryTotal are what the run could have, zero when unknown.
	CPUs        float64
	MemoryTotal int64
	// Simulators are in the numbers, SimulatorsLeftOut are not: they ran before
	// the run did.
	Simulators, SimulatorsLeftOut int
}
