package native

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/executor"
)

// oomWatch is a native step's view of the OOM killer (LAT-39).
//
// A native step has no container, so the cgroup it is in is the agent's own:
// on Linux under systemd, the agent's service, whose memory.events counts the
// kills of every process in it and below it — and counts a global OOM kill
// as well as one at the cgroup's limit. The count is read before the step and
// again after an exit of 137; a kill in between is the evidence.
//
// A machine with no cgroup v2 to read — macOS, a Linux on v1 alone — gives no
// watch, and a step killed there by SIGKILL stays E_STEP: a SIGKILL is not by
// itself out of memory, and saying so without evidence would send someone to
// add memory to a machine whose job was killed by hand.
//
// What this cannot do is tell this step's kill from a concurrent job's in the
// same agent: both are in one cgroup. Nor can it give the job's peak, since
// the cgroup's memory.peak is the agent's and every slot's together.
type oomWatch struct {
	// dir is the cgroup's directory under the v2 mount. Empty means no watch.
	dir    string
	root   string
	before int64
	// meminfo is /proc/meminfo, for the limit of a cgroup with none.
	meminfo string
}

// newOOMWatch reads the counter for the cgroup selfCgroup names, as
// /proc/self/cgroup does, under root, the v2 mount. Any part that is missing
// gives the zero watch, which sees nothing.
func newOOMWatch(root, selfCgroup, meminfo string) oomWatch {
	data, err := os.ReadFile(selfCgroup) // #nosec G304 -- a fixed /proc path, or a test's
	if err != nil {
		return oomWatch{}
	}
	rel, ok := unifiedCgroup(data)
	if !ok {
		return oomWatch{}
	}
	dir := filepath.Join(root, filepath.FromSlash(rel))
	n, ok := readOOMKills(dir)
	if !ok {
		return oomWatch{}
	}
	return oomWatch{dir: dir, root: filepath.Clean(root), before: n, meminfo: meminfo}
}

// killed reports the kill, if the counter rose since the watch began.
func (w oomWatch) killed() *executor.OOMKill {
	if w.dir == "" {
		return nil
	}
	n, ok := readOOMKills(w.dir)
	if !ok || n <= w.before {
		return nil
	}
	return &executor.OOMKill{Limit: w.limit()}
}

// limit is the tightest memory.max from the cgroup up to the root, since a
// parent's limit binds its children; else the host's MemTotal; else zero.
func (w oomWatch) limit() int64 {
	var tightest int64
	for dir := w.dir; ; dir = filepath.Dir(dir) {
		// #nosec G304 -- a cgroup directory under the v2 mount
		if data, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
			if n := executor.CgroupBytes(data); n > 0 && (tightest == 0 || n < tightest) {
				tightest = n
			}
		}
		if dir == w.root || filepath.Dir(dir) == dir || !strings.HasPrefix(dir, w.root) {
			break
		}
	}
	if tightest > 0 {
		return tightest
	}
	if data, err := os.ReadFile(w.meminfo); err == nil { // #nosec G304 -- /proc/meminfo, or a test's
		return executor.MemTotal(data)
	}
	return 0
}

func readOOMKills(dir string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "memory.events")) // #nosec G304 G703 -- under the v2 mount
	if err != nil {
		return 0, false
	}
	return executor.OOMKillCount(data)
}

// unifiedCgroup finds the v2 entry, "0::/path", in /proc/self/cgroup's text.
func unifiedCgroup(data []byte) (string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if rel, ok := strings.CutPrefix(sc.Text(), "0::"); ok && strings.HasPrefix(rel, "/") {
			return rel, true
		}
	}
	return "", false
}
