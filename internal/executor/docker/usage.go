package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

var _ executor.Measurable = (*runEnv)(nil)

// maxStatsBytes bounds one answer of the daemon's. A real one is about 2 KB.
const maxStatsBytes = 1 << 20

// cpuPressureArgv prints how long the container's processes waited for a CPU,
// from its own cgroup. A constant, run as root for the reason the OOM probe is.
var cpuPressureArgv = []string{"cat", "/sys/fs/cgroup/cpu.pressure"}

// isPressureProbe reports whether an exec is the one above, for the fake daemon.
func isPressureProbe(cmd []string) bool { return slices.Equal(cmd, cpuPressureArgv) }

// Usage reads the run's containers from the daemon (A134): its own, and that of
// a `uses: docker://` step while there is one. What such a step does between
// the last reading and its end is not counted, which is a second at most.
//
// The daemon and not an exec in the container: an exec costs sixteen times as
// much, part of it to the job, and needs an image with cat in it.
func (e *runEnv) Usage(ctx context.Context) (executor.Usage, error) {
	e.mu.Lock()
	closed, ids := e.closed, append([]string{e.containerID}, e.sidecars...)
	e.mu.Unlock()
	if closed {
		return executor.Usage{}, errors.New("docker: the environment is closed")
	}
	u := executor.Usage{Method: protocol.UsageContainer, HasMemory: true}
	seen := make(map[string]time.Duration, len(ids))
	for i, id := range ids {
		s, err := e.stats(ctx, id)
		if err != nil {
			if i > 0 {
				continue // a step's container that has just gone, or not started
			}
			return executor.Usage{}, err
		}
		seen[id] = time.Duration(min(s.CPUStats.CPUUsage.TotalUsage, 1<<62)) // #nosec G115 -- bounded
		held, ok := memoryHeld(s.MemoryStats.Stats)
		u.Memory += held
		u.HasMemory = u.HasMemory && ok
		if i == 0 {
			u.CPUs = float64(s.CPUStats.OnlineCPUs)
			u.MemoryTotal = int64(min(s.MemoryStats.Limit, 1<<62)) // #nosec G115 -- bounded
		}
	}
	u.At = time.Now()
	if n := e.resources.NanoCPUs; n > 0 {
		u.CPUs = float64(n) / 1e9
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cpuUsed == nil {
		e.cpuUsed = map[string]time.Duration{}
	}
	for id, used := range seen {
		e.cpuUsed[id] = max(e.cpuUsed[id], used)
	}
	for _, used := range e.cpuUsed {
		u.CPU += used
	}
	return u, nil
}

// stats is one container's numbers as they are now.
func (e *runEnv) stats(ctx context.Context, id string) (container.StatsResponse, error) {
	var s container.StatsResponse
	r, err := e.api.ContainerStatsOneShot(ctx, id)
	if err != nil {
		return s, fmt.Errorf("docker: reading what container %s uses: %w", id, err)
	}
	defer func() { _ = r.Body.Close() }()
	if err := json.NewDecoder(io.LimitReader(r.Body, maxStatsBytes)).Decode(&s); err != nil {
		return s, fmt.Errorf("docker: reading what container %s uses: %w", id, err)
	}
	if s.CPUStats.CPUUsage.TotalUsage == 0 {
		// A container that is not running, or an engine that does not count.
		return s, fmt.Errorf("docker: container %s has no usage", id)
	}
	return s, nil
}

// memoryHeld is what a container's processes hold and cannot be asked to give
// back, from its cgroup's memory.stat: their own memory, what they share
// (which is where files in a tmpfs are), and what the kernel keeps for them.
//
// Not memory.current or memory.peak, which the daemon calls usage: those count
// the page cache. A job that wrote a 200 MB file held 0.4 MB by this and 207
// MB by those. What was swapped out is in neither. False when the engine gives
// no such breakdown.
func memoryHeld(stat map[string]uint64) (int64, bool) {
	keys := []string{"anon", "shmem", "kernel_stack", "slab_unreclaimable", "sock"}
	if _, v2 := stat["anon"]; !v2 {
		if _, v1 := stat["total_rss"]; !v1 {
			return 0, false
		}
		keys = []string{"total_rss", "total_shmem"}
	}
	var held uint64
	for _, k := range keys {
		held += min(stat[k], 1<<50)
	}
	return int64(held), true // #nosec G115 -- five numbers of at most 2^50
}

// CPUWait asks the run container's cgroup for how long at least one of its
// processes waited for a CPU: because others had them, or because the job had
// used up its runner's `cpus`. The daemon's numbers do not have it. False on a
// kernel or in an image that cannot say.
func (e *runEnv) CPUWait(ctx context.Context) (time.Duration, bool) {
	var out bytes.Buffer
	code, err := e.exec(ctx, container.ExecOptions{
		User: "0", Cmd: cpuPressureArgv, AttachStdout: true, AttachStderr: true,
	}, &out, io.Discard)
	if err != nil || code != 0 {
		return 0, false
	}
	return pressureTotal(out.Bytes())
}

// pressureTotal reads the total of a pressure file's "some" line, which is in
// microseconds.
func pressureTotal(text []byte) (time.Duration, bool) {
	sc := bufio.NewScanner(bytes.NewReader(text))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		for _, kv := range f[1:] {
			if v, ok := strings.CutPrefix(kv, "total="); ok {
				us, err := strconv.ParseInt(v, 10, 64)
				if err != nil || us < 0 || us > int64(1<<62/time.Microsecond) {
					return 0, false
				}
				return time.Duration(us) * time.Microsecond, true
			}
		}
	}
	return 0, false
}
