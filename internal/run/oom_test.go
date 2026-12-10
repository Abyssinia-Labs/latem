package run

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

const gib = int64(1) << 30

// LAT-39: a step the executor says the OOM killer stopped is E_OOM, failed and
// retryable, and the run's error, the step's last line and the run log's last
// line all say out of memory on which machine, at what limit and peak.
func TestExecute_OOMKillIsEOOM(t *testing.T) {
	h := newHarness(t)
	h.cfg.Machine.Name = "macbook"
	h.env.exec = func(_ context.Context, step executor.Step, stdout, _ io.Writer) (int, error) {
		_, _ = io.WriteString(stdout, "compiling\n")
		if step.Name == "build" {
			return 137, nil
		}
		return 0, nil
	}
	h.env.oom = func(step executor.Step) *executor.OOMKill {
		if step.Name != "build" {
			return nil
		}
		return &executor.OOMKill{Limit: 8 * gib, Peak: 7*gib + gib/2}
	}
	o := h.build()

	res := h.run(o, h.request("test"))
	if res.State != protocol.StateFailed || res.ErrorCode != protocol.ErrOOM {
		t.Fatalf("got %s/%s, want failed/E_OOM", res.State, res.ErrorCode)
	}
	if !protocol.ErrOOM.Retryable() {
		t.Error("E_OOM is not retryable")
	}
	if res.ExitCode == nil || *res.ExitCode != 137 {
		t.Errorf("exit code = %v, want 137", res.ExitCode)
	}
	const want = "out of memory on macbook (8 GB limit, peak 7.5 GB)"
	if !strings.HasPrefix(res.ErrorMsg, want) || !strings.Contains(res.ErrorMsg, `step "build"`) {
		t.Errorf("error = %q, want it to begin %q and name the step", res.ErrorMsg, want)
	}

	lines := strings.Split(strings.TrimRight(h.logContents("run1"), "\n"), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, "E_OOM") || !strings.Contains(last, want) {
		t.Errorf("run log's last line = %q, want E_OOM and %q", last, want)
	}
	var stepEnd string
	for _, l := range lines {
		if strings.Contains(l, "build killed after") {
			stepEnd = l
		}
	}
	if !strings.Contains(stepEnd, want) {
		t.Errorf("step's last line = %q, want it to say %q", stepEnd, want)
	}
}

// A 137 without the executor's evidence is any SIGKILL, and stays E_STEP.
func TestExecute_Exit137WithoutEvidenceIsEStep(t *testing.T) {
	h := newHarness(t)
	h.env.exec = func(_ context.Context, step executor.Step, _, _ io.Writer) (int, error) {
		if step.Name == "build" {
			return 137, nil
		}
		return 0, nil
	}
	o := h.build()

	res := h.run(o, h.request("test"))
	if res.ErrorCode != protocol.ErrStep {
		t.Fatalf("code = %s, want E_STEP", res.ErrorCode)
	}
	if strings.Contains(res.ErrorMsg, "out of memory") {
		t.Errorf("error = %q, says memory with no evidence", res.ErrorMsg)
	}
}

func TestOOMText(t *testing.T) {
	for _, tc := range []struct {
		machine string
		k       executor.OOMKill
		want    string
	}{
		{"macbook", executor.OOMKill{Limit: 8 * gib, Peak: 7 * gib}, "out of memory on macbook (8 GB limit, peak 7 GB)"},
		{"macbook", executor.OOMKill{Limit: 8 * gib}, "out of memory on macbook (8 GB limit)"},
		{"desktop", executor.OOMKill{Peak: 3 * gib / 2}, "out of memory on desktop (peak 1.5 GB)"},
		{"", executor.OOMKill{}, "out of memory"},
	} {
		if got := oomText(tc.machine, &tc.k); got != tc.want {
			t.Errorf("oomText(%q, %+v) = %q, want %q", tc.machine, tc.k, got, tc.want)
		}
	}
}
