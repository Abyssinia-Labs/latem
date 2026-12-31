//go:build darwin || linux

package native

import (
	"io"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// On the real machine: a step's children are found, their CPU time is what the
// system says the step used, and on a Mac the memory is what they hold.
func TestUsage_OfARealStep(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("needs perl")
	}
	env, _ := live(t, executor.Spec{}, Options{})
	var m executor.Measurable = env
	first, err := m.Usage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first.CPU != 0 || first.Memory != 0 || first.Method != protocol.UsageProcesses {
		t.Errorf("before any step: %+v", first)
	}

	// Two processes below the shell: one holds 100 MB, and both use a CPU.
	const burn = `sub cpu { my @t = times; $t[0] + $t[1] } $x = "a" x 100_000_000 if $ARGV[0]; 1 while cpu() < 0.5; sleep 1`
	done := make(chan error, 1)
	go func() {
		_, err := env.Exec(t.Context(), executor.Step{Name: "burn",
			Run: "perl -e '" + burn + "' 1 & perl -e '" + burn + "' 0 & wait"}, io.Discard, io.Discard)
		done <- err
	}()
	var most int64
	for over := false; !over; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			over = true
		case <-time.After(50 * time.Millisecond):
		}
		u, err := m.Usage(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		most = max(most, u.Memory)
	}
	last, err := m.Usage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if last.CPU < time.Second || last.CPU > 3*time.Second {
		t.Errorf("used %s of CPU, want a little more than 1s", last.CPU)
	}
	if known := runtime.GOOS == "darwin"; last.HasMemory != known {
		t.Errorf("memory known: %v", last.HasMemory)
	} else if known && (most < 100e6 || most > 400e6) {
		t.Errorf("held %d MB, want a little more than 100", most/1e6)
	}
}

func BenchmarkUsage(b *testing.B) {
	tr := newTracker(newProcTable())
	for b.Loop() {
		if _, err := tr.look(); err != nil {
			b.Fatal(err)
		}
	}
}
