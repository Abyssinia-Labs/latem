//go:build linux

package native

// startOOMWatch reads this process's cgroup before a step (LAT-39). A step
// runs in the agent's cgroup, so the agent's is the step's.
func startOOMWatch() oomWatch {
	return newOOMWatch("/sys/fs/cgroup", "/proc/self/cgroup", "/proc/meminfo")
}
