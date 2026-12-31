package native

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// userHZ is how many units of CPU time /proc counts in a second. It is part of
// the kernel's interface and 100 on everything latem is built for, whatever
// the kernel itself ticks at.
const userHZ = 100

// linuxProcs reads /proc. It does not say what memory a process holds: what
// processes share after a fork is counted in full in each of them, so a sum of
// a build's workers can be many times what they hold, and the figure that
// divides it stops each process while it is worked out.
type linuxProcs struct {
	root string
	used map[procKey]time.Duration
}

func newProcTable() procTable { return &linuxProcs{root: "/proc"} }

func (l *linuxProcs) holds() bool { return false }

// now is not asked for on Linux beyond a tracker's start, which only
// simulators are compared with.
func (l *linuxProcs) now() int64 { return 0 }

func (l *linuxProcs) list() ([]proc, error) {
	dirs, err := os.ReadDir(l.root)
	if err != nil {
		return nil, fmt.Errorf("native: listing processes: %w", err)
	}
	out := make([]proc, 0, len(dirs))
	l.used = make(map[procKey]time.Duration, len(dirs))
	for _, d := range dirs {
		if c := d.Name()[0]; c < '0' || c > '9' {
			continue
		}
		data, err := os.ReadFile(filepath.Join(l.root, d.Name(), "stat")) // #nosec G304 -- a process's under /proc
		if err != nil {
			continue // it has ended
		}
		if p, cpu, ok := parseStat(data); ok {
			out = append(out, p)
			l.used[procKey{p.pid, p.start}] = cpu
		}
	}
	return out, nil
}

func (l *linuxProcs) use(p proc) (procUse, bool) {
	cpu, ok := l.used[procKey{p.pid, p.start}]
	return procUse{cpu: cpu}, ok
}

// parseStat reads /proc/<pid>/stat. The name is in parentheses and may hold
// any character, a parenthesis too, so the fields are counted from the last.
func parseStat(data []byte) (proc, time.Duration, bool) {
	open, end := bytes.IndexByte(data, '('), bytes.LastIndexByte(data, ')')
	if open < 1 || end < open {
		return proc{}, 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data[:open])))
	f := strings.Fields(string(data[end+1:]))
	if err != nil || len(f) < 20 {
		return proc{}, 0, false
	}
	ppid, err := strconv.Atoi(f[1])
	pgid, err2 := strconv.Atoi(f[2])
	if err != nil || err2 != nil {
		return proc{}, 0, false
	}
	n := func(i int) int64 { v, _ := strconv.ParseInt(f[i], 10, 64); return v }
	// utime, stime, and cutime and cstime, which are of the children waited for.
	ticks := n(11) + n(12) + n(13) + n(14)
	return proc{pid: pid, ppid: ppid, pgid: pgid, start: n(19), name: string(data[open+1 : end])},
		time.Duration(ticks) * time.Second / userHZ, true
}

// machineMemory is not asked for: see [linuxProcs].
func machineMemory() int64 { return 0 }
