package docker

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/Abyssinia-Labs/latem/internal/executor"
)

// oomProbeTimeout bounds everything [runEnv.oomOf] asks the daemon. It runs
// after a step has already failed, so the run is waiting on it, and a daemon
// that is slow to answer is a reason to report the plain exit, not to hang.
const oomProbeTimeout = 10 * time.Second

// cgroupMemoryFiles is what the probe reads, from inside the run container,
// where /sys/fs/cgroup is the container's own cgroup: v2's counter and peak,
// then v1's. Only one pair exists on a given host; cat prints what it finds
// and complains about the rest on stderr, which nobody reads.
var cgroupMemoryFiles = []string{
	"/sys/fs/cgroup/memory.events",
	"/sys/fs/cgroup/memory.peak",
	"/sys/fs/cgroup/memory/memory.oom_control",
	"/sys/fs/cgroup/memory/memory.max_usage_in_bytes",
}

// oomProbeArgv is the probe's argv: a constant, run as root so the step
// user's permissions do not decide whether the answer can be read.
func oomProbeArgv() []string { return append([]string{"cat"}, cgroupMemoryFiles...) }

// isOOMProbe reports whether an exec is the probe, for the fake daemon.
func isOOMProbe(cmd []string) bool {
	return len(cmd) > 1 && cmd[0] == "cat" && cmd[1] == cgroupMemoryFiles[0]
}

// oomOf decides whether a step that exited 137 in the run container was
// killed out of memory (LAT-39), and if it was, what the limit and the job's
// peak were. Nil means no evidence of it, and the exit stays E_STEP.
//
// Two sources, in order:
//
//   - The container cgroup's oom_kill counter. A step is an exec in a
//     container that outlives it, so the counter is compared with what it was
//     the last time this asked, and only a kill since then counts. The same
//     read gives the job's peak, which is the container's: everything in it
//     is this job.
//   - When the counter cannot be read — the container is gone because the
//     kill took its first process with it, the image has no cat, the engine
//     shares the host's cgroup namespace — the daemon's State.OOMKilled. It
//     does not reset while the container lives, so it is used only when the
//     counter is not there to say better.
//
// One kill this cannot tell apart: a step that the OOM killer hit without
// killing it (it caught a child and carried on), followed by a later step
// exiting 137 for some other reason. That later step is reported as memory,
// which on a container that has already run out once is the likelier story.
func (e *runEnv) oomOf(ctx context.Context) *executor.OOMKill {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oomProbeTimeout)
	defer cancel()

	var out bytes.Buffer
	// The exit status is ignored on purpose: cat exits 1 for the files of
	// the cgroup version this host does not have, and prints the others.
	_, _ = e.exec(ctx, container.ExecOptions{
		User:         "0",
		Cmd:          oomProbeArgv(),
		AttachStdout: true,
		AttachStderr: true,
	}, &out, io.Discard)

	kills, counted := executor.OOMKillCount(out.Bytes())
	var killed bool
	if counted {
		e.mu.Lock()
		killed = kills > e.oomKills
		e.oomKills = kills
		e.mu.Unlock()
	} else {
		killed = e.oomKilledFlag(ctx, e.containerID)
	}
	if !killed {
		return nil
	}
	return &executor.OOMKill{Limit: e.memoryLimit(ctx), Peak: cgroupPeak(out.Bytes())}
}

// oomKilledFlag is State.OOMKilled for one container, false when it cannot be
// read.
func (e *runEnv) oomKilledFlag(ctx context.Context, id string) bool {
	insp, err := e.api.ContainerInspect(ctx, id)
	if err != nil || insp.ContainerJSONBase == nil || insp.State == nil {
		return false
	}
	return insp.State.OOMKilled
}

// containerStepOOM is [runEnv.oomOf] for a `uses: docker://` step, whose
// container is its own and has exited by now: its State.OOMKilled is about
// this step and nothing else. Its peak cannot be read from a container that
// is no longer running, so it is left unknown.
func (e *runEnv) containerStepOOM(ctx context.Context, id string) *executor.OOMKill {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oomProbeTimeout)
	defer cancel()
	if !e.oomKilledFlag(ctx, id) {
		return nil
	}
	return &executor.OOMKill{Limit: e.memoryLimit(ctx)}
}

// memoryLimit is the memory a job's containers may use: the runner's
// `memory` setting when it has one, else everything the daemon's machine has
// — on Docker Desktop, Colima or OrbStack, the VM's MemTotal, which is the
// number that ran out on an 8 GB MacBook VM. Zero when the daemon will not
// say.
func (e *runEnv) memoryLimit(ctx context.Context) int64 {
	if e.resources.Memory > 0 {
		return e.resources.Memory
	}
	info, err := e.api.Info(ctx)
	if err != nil || info.MemTotal <= 0 {
		return 0
	}
	return info.MemTotal
}

// cgroupPeak finds the peak in the probe's output: the one line that is a bare
// number, memory.peak's or memory.max_usage_in_bytes's. Every other line the
// probe prints is "key value".
func cgroupPeak(out []byte) int64 {
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if _, err := strconv.ParseInt(line, 10, 64); err == nil {
			return executor.CgroupBytes([]byte(line))
		}
	}
	return 0
}
