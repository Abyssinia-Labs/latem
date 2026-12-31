package usage

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

const mb = 1 << 20

// at is a look at a job, s seconds in.
func at(s float64, cpu float64, held int64) executor.Usage {
	return executor.Usage{Method: protocol.UsageContainer, At: time.Unix(1000, 0).Add(time.Duration(s * float64(time.Second))),
		CPU: time.Duration(cpu * float64(time.Second)), Memory: held, HasMemory: true, CPUs: 4, MemoryTotal: 8 << 30}
}

func resultOf(looks ...executor.Usage) *protocol.ResourceUsage {
	var s sums
	for _, l := range looks {
		s.add(l)
	}
	return s.result()
}

// A job that is idle for most of its time and busy for a tenth of it: the
// average says one thing and its busiest seconds another.
func TestResult_TheAverageHidesAPeakAndTheBusiestSecondsDoNot(t *testing.T) {
	looks := []executor.Usage{at(0, 7, 5*mb)} // what came before the steps is not theirs
	cpu := 7.0
	for s := 1; s <= 100; s++ {
		held := int64(100 * mb)
		if s <= 10 {
			cpu += 4
			held = 900 * mb
		}
		if s == 50 {
			held = 2000 * mb // one moment
		}
		looks = append(looks, at(float64(s), cpu, held))
	}
	u := resultOf(looks...)
	if u.MeasuredMs != 100_000 || u.Samples != 100 || u.CPUMs != 40_000 || u.CPUP95 != 4 {
		t.Errorf("CPU: %+v", u)
	}
	if u.MemoryPeakBytes != 2000*mb || u.MemoryP95Bytes != 900*mb || u.MemoryTotalBytes != 8<<30 || u.CPUs != 4 {
		t.Errorf("memory: %+v", u)
	}
}

// How often a job is looked at changes with its length and with how busy the
// machine is. Each look counts for the time it stands for.
func TestResult_ALookCountsForItsTime(t *testing.T) {
	looks := []executor.Usage{at(0, 0, 0)}
	for i := 1; i <= 20; i++ { // five seconds at four a second, one core
		looks = append(looks, at(float64(i)/4, float64(i)/4, 800*mb))
	}
	looks = append(looks, at(205, 5+20, 50*mb)) // then a look that came very late
	u := resultOf(looks...)
	if u.MemoryP95Bytes != 50*mb || u.CPUP95 != 0.1 {
		t.Errorf("the first 5 seconds of 205 decide: %+v", u)
	}
	// And a burst shorter than a second is an average over that second.
	u = resultOf(at(0, 0, mb), at(.25, 1, mb), at(.5, 1, mb), at(.75, 1, mb), at(1, 1, mb))
	if u.CPUP95 != 1 {
		t.Errorf("a quarter second of 4 cores reads as %v cores, want 1", u.CPUP95)
	}
}

// A job looked at once or twice has its CPU time, which is a counter's. What
// it held is not known.
func TestResult_AJobThatWasHardlySeenHasNoMemoryFigure(t *testing.T) {
	u := resultOf(at(0, 1, mb), at(.4, 1.3, mb))
	if u == nil || u.CPUMs != 300 || u.MemoryPeakBytes != 0 || u.MemoryP95Bytes != 0 || u.CPUP95 != 0 {
		t.Errorf("two looks: %+v", u)
	}
	if u := resultOf(at(0, 1, mb)); u != nil {
		t.Errorf("one look: %+v", u)
	}
	if u := resultOf(); u != nil {
		t.Errorf("none: %+v", u)
	}
	// One look without memory, and the rest may have missed as much.
	blind := at(2, 2, 0)
	blind.HasMemory = false
	if u := resultOf(at(0, 0, mb), at(1, 1, mb), blind, at(3, 3, mb), at(4, 4, mb)); u.MemoryPeakBytes != 0 || u.CPUMs != 4000 {
		t.Errorf("a look without memory: %+v", u)
	}
}

// fake is an environment that can be measured.
type fake struct {
	executor.Env
	looks atomic.Int64
	err   error
	hang  bool
	wait  time.Duration
}

func (f *fake) Usage(ctx context.Context) (executor.Usage, error) {
	n := f.looks.Add(1)
	if f.hang {
		<-ctx.Done()
		return executor.Usage{}, ctx.Err()
	}
	return executor.Usage{Method: protocol.UsageContainer, At: time.Now(), CPU: time.Duration(n) * time.Millisecond}, f.err
}

func (f *fake) CPUWait(context.Context) (time.Duration, bool) { return f.wait, f.wait > 0 }

func TestMeter_SaysWhichJobsRanBesideIt(t *testing.T) {
	var m Machine
	a := m.Start(&fake{wait: time.Hour})
	time.Sleep(30 * time.Millisecond)
	b, c := m.Start(&fake{}), m.Start(&fake{})
	time.Sleep(30 * time.Millisecond)
	b.Stop()
	c.Stop()
	time.Sleep(200 * time.Millisecond)
	d := m.Start(&fake{}) // after b and c
	u := a.Result()
	if u.Others != 2 || u.SharedMs < 30 || u.SharedMs > u.MeasuredMs-150 {
		t.Errorf("a: %+v", u)
	}
	if u.CPUWaitMs == nil || *u.CPUWaitMs != u.MeasuredMs {
		t.Errorf("a waited longer than it was measured: %+v", u)
	}
	time.Sleep(5 * time.Millisecond)
	if u := d.Result(); u.Others != 1 || u.CPUWaitMs != nil {
		t.Errorf("d: %+v", u)
	}
	e := m.Start(&fake{})
	time.Sleep(5 * time.Millisecond)
	if u := e.Result(); u.Others != 0 || u.SharedMs != 0 {
		t.Errorf("alone: %+v", u)
	}
}

// Measuring never holds a job up: an engine that doesn't answer costs its end
// two seconds, and one that only fails is not asked for ever.
func TestMeter_AnEngineThatCannotAnswerCostsAJobNothing(t *testing.T) {
	var m Machine
	if got := m.Start(struct{ executor.Env }{}); got != nil || got.Result() != nil {
		t.Error("an environment that cannot be measured was")
	}
	started := time.Now()
	h := m.Start(&fake{hang: true})
	h.Stop()
	if d := time.Since(started); d > 500*time.Millisecond {
		t.Errorf("stopping took %s", d)
	}
	if u := h.Result(); u != nil {
		t.Errorf("measured %+v", u)
	}
	if d := time.Since(started); d > lastWait+time.Second {
		t.Errorf("the end of the job waited %s", d)
	}

	f := &fake{err: errors.New("no such container")}
	g := m.Start(f)
	select {
	case <-g.done:
	case <-time.After(10 * time.Second):
		t.Fatal("still asking")
	}
	if u := g.Result(); u != nil || f.looks.Load() != maxFailures {
		t.Errorf("asked %d times: %+v", f.looks.Load(), u)
	}
}
