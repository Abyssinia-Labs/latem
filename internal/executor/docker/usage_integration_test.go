//go:build integration

package docker

import (
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/usage"
)

// A134, on a real daemon: a job that writes a 200 MB file, holds 100 MB of its
// own and keeps one core busy. The file is not its memory, and a container
// step's CPU time is its as well.
func TestIntegration_MeasuresWhatAJobUses(t *testing.T) {
	e := newIntegrationExecutor(t, nil)
	env, _ := prepareRun(t, e, "it-usage", nil)
	var machine usage.Machine
	m := machine.Start(env)

	if code, log := run(t, env, "file", "dd if=/dev/zero of=/tmp/file bs=1M count=200 2>&1 && cat /tmp/file >/dev/null"); code != 0 {
		t.Fatalf("exit %d: %s", code, log)
	}
	// awk holds the string, and burns until 3 seconds of the clock are over.
	if code, log := run(t, env, "hold", `awk 'BEGIN { s = sprintf("%100000000s", "x"); t = systime(); while (systime() - t < 3) n++; print length(s) }'`); code != 0 {
		t.Fatalf("exit %d: %s", code, log)
	}
	before, err := env.(executor.Measurable).Usage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Exec(t.Context(), executor.Step{Name: "container", Container: &executor.Container{Image: testImage,
		Args: []string{"awk", "BEGIN { t = systime(); while (systime() - t < 3) n++ }"}}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	m.Stop()
	u := m.Result()
	if u == nil {
		t.Fatal("not measured")
	}
	t.Logf("%+v", *u)
	if u.MemoryPeakBytes < 90e6 || u.MemoryPeakBytes > 320e6 {
		t.Errorf("held %d MB at its peak, want the 100 to 300 MB of awk and none of the file's 200", u.MemoryPeakBytes/1e6)
	}
	if u.CPUP95 < 0.7 || u.CPUP95 > 3 {
		t.Errorf("%.2f cores at its busiest, want about one", u.CPUP95)
	}
	if u.Samples < 8 || u.CPUs < 1 || u.MemoryTotalBytes < 1<<30 {
		t.Errorf("usage = %+v", *u)
	}
	if inStep := time.Duration(u.CPUMs)*time.Millisecond - before.CPU; inStep < time.Second {
		t.Errorf("the container step's CPU time adds %s, want most of its 2 to 3 seconds", inStep)
	}
}
