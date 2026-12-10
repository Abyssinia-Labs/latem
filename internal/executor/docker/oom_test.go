package docker

import (
	"bytes"
	"context"
	"strconv"
	"testing"

	"github.com/docker/docker/api/types/container"

	"github.com/Abyssinia-Labs/latem/internal/executor"
)

const gib = int64(1) << 30

// cgroupV2 is what the probe prints on a cgroup v2 host: memory.events, then
// memory.peak. The v1 files are missing there, and cat says so on stderr.
func cgroupV2(kills int, peak int64) string {
	return "low 0\nhigh 0\nmax 12\noom " + itoa(kills) + "\noom_kill " + itoa(kills) +
		"\noom_group_kill 0\n" + itoa64(peak) + "\n"
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

func oomState(killed bool) []container.State {
	return []container.State{{Status: container.StateRunning, Running: true, Pid: 42, OOMKilled: killed}}
}

func execOnce(t *testing.T, env executor.Env) executor.Result {
	t.Helper()
	var log bytes.Buffer
	res, err := env.Exec(context.Background(), executor.Step{Name: "build", Run: "make"}, &log, &log)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	return res
}

// LAT-39: a step killed for memory says so, with the limit and the job's peak,
// and anything else that exits non-zero does not — however the daemon's flag
// is set, since the flag outlives the kill.
func TestExec_OOMDetection(t *testing.T) {
	cases := []struct {
		name      string
		exit      int
		cgroup    string
		oomKilled bool
		memory    string // the runner's limit; empty is none
		wantOOM   bool
		wantLimit int64
		wantPeak  int64
		wantProbe bool
	}{
		{
			name: "137 with a kill counted, VM's memory", exit: 137,
			cgroup: cgroupV2(1, 7*gib), wantOOM: true, wantLimit: 8 * gib, wantPeak: 7 * gib, wantProbe: true,
		},
		{
			name: "137 with a kill counted, runner's limit", exit: 137, memory: "4g",
			cgroup: cgroupV2(1, 4*gib), wantOOM: true, wantLimit: 4 * gib, wantPeak: 4 * gib, wantProbe: true,
		},
		{
			name: "137 on cgroup v1", exit: 137,
			cgroup:  "oom_kill_disable 0\nunder_oom 0\noom_kill 2\n" + itoa64(6*gib) + "\n",
			wantOOM: true, wantLimit: 8 * gib, wantPeak: 6 * gib, wantProbe: true,
		},
		{
			name: "137, no kill counted, flag set from before", exit: 137,
			cgroup: cgroupV2(0, gib), oomKilled: true, wantProbe: true,
		},
		{
			name: "137, counter unreadable, OOMKilled", exit: 137,
			oomKilled: true, wantOOM: true, wantLimit: 8 * gib, wantProbe: true,
		},
		{
			name: "137, counter unreadable, not OOMKilled", exit: 137,
			wantProbe: true,
		},
		{
			name: "exit 1 with OOMKilled set", exit: 1,
			cgroup: cgroupV2(1, gib), oomKilled: true,
		},
		{
			name: "exit 0", exit: 0, cgroup: cgroupV2(1, gib), oomKilled: true,
		},
		{
			name: "143, SIGTERM", exit: 143, cgroup: cgroupV2(1, gib), oomKilled: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeAPI{
				envFileMissing: true,
				execExitCodes:  []int{tc.exit},
				cgroupMemory:   tc.cgroup,
				inspectStates:  oomState(tc.oomKilled),
				memTotal:       8 * gib,
			}
			env := prepared(t, f, executor.Spec{
				RunID: "run-1", Workspace: t.TempDir(),
				Resources: executor.Resources{Memory: tc.memory},
			})

			res := execOnce(t, env)
			if res.ExitCode != tc.exit {
				t.Errorf("exit = %d, want %d", res.ExitCode, tc.exit)
			}
			if got := f.oomProbes > 0; got != tc.wantProbe {
				t.Errorf("probed = %v, want %v", got, tc.wantProbe)
			}
			if !tc.wantOOM {
				if res.OOM != nil {
					t.Fatalf("OOM = %+v, want none", *res.OOM)
				}
				return
			}
			if res.OOM == nil {
				t.Fatal("OOM = nil, want a kill")
			}
			if res.OOM.Limit != tc.wantLimit || res.OOM.Peak != tc.wantPeak {
				t.Errorf("OOM = %+v, want limit %d peak %d", *res.OOM, tc.wantLimit, tc.wantPeak)
			}
		})
	}
}

// The counter is the container's, so a second 137 is a kill only if the count
// rose again. One kill must not make every later SIGKILL memory.
func TestExec_OOMCountsOnlyNewKills(t *testing.T) {
	f := &fakeAPI{
		envFileMissing: true,
		execExitCodes:  []int{137, 137, 137},
		cgroupMemory:   cgroupV2(1, gib),
		inspectStates:  oomState(true),
		memTotal:       8 * gib,
	}
	env := prepared(t, f, executor.Spec{RunID: "run-1", Workspace: t.TempDir()})

	if res := execOnce(t, env); res.OOM == nil {
		t.Fatal("first 137: OOM = nil, want a kill")
	}
	if res := execOnce(t, env); res.OOM != nil {
		t.Errorf("second 137 with the count unchanged: OOM = %+v, want none", *res.OOM)
	}
	f.mu.Lock()
	f.cgroupMemory = cgroupV2(2, gib)
	f.mu.Unlock()
	if res := execOnce(t, env); res.OOM == nil {
		t.Error("third 137 with the count risen: OOM = nil, want a kill")
	}
}

// A `uses: docker://` step has its own container, gone by the time anyone
// could exec in it: its State.OOMKilled is the evidence, and its peak is not
// known.
func TestExec_ContainerStepOOM(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int64
		oomKilled bool
		want      bool
	}{
		{"137 and OOMKilled", 137, true, true},
		{"137, not OOMKilled", 137, false, false},
		{"exit 1, OOMKilled", 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeAPI{waitStatus: tc.status, inspectStates: oomState(tc.oomKilled), memTotal: 8 * gib}
			e, ws := newExecutor(t, f, nil)
			env, err := e.Prepare(context.Background(), executor.Spec{RunID: "r1", Workspace: ws})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			t.Cleanup(func() { _ = env.Close(context.Background()) })

			var out bytes.Buffer
			res, err := env.Exec(context.Background(), lintStep(), &out, &out)
			if err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if got := res.OOM != nil; got != tc.want {
				t.Fatalf("OOM = %v, want %v", res.OOM, tc.want)
			}
			if tc.want && (res.OOM.Limit != 8*gib || res.OOM.Peak != 0) {
				t.Errorf("OOM = %+v, want the VM's 8 GiB and no peak", *res.OOM)
			}
			if f.oomProbes != 0 {
				t.Errorf("probed the run container %d times for a container step", f.oomProbes)
			}
		})
	}
}

func TestCgroupPeak(t *testing.T) {
	for in, want := range map[string]int64{
		cgroupV2(1, 3*gib): 3 * gib,
		"oom_kill 1\n":     0,
		"":                 0,
		"oom_kill_disable 0\nunder_oom 0\noom_kill 0\n9223372036854771712\n": 0,
	} {
		if got := cgroupPeak([]byte(in)); got != want {
			t.Errorf("cgroupPeak(%q) = %d, want %d", in, got, want)
		}
	}
}
