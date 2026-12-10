package executor

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
)

// OOMKillCount reads the oom_kill counter from a cgroup's memory accounting
// (LAT-39): cgroup v2's memory.events, or cgroup v1's memory.oom_control, which
// both carry a line "oom_kill N". It reports false when no such line is there,
// as on a kernel too old to count kills, so that a missing counter is never
// read as "no kill".
//
// The text may be several files run together, as `cat` of them prints it; the
// first oom_kill line wins.
func OOMKillCount(text []byte) (int64, bool) {
	sc := bufio.NewScanner(bytes.NewReader(text))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 || f[0] != "oom_kill" {
			continue
		}
		n, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil || n < 0 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// CgroupBytes reads a cgroup file that holds one byte count, such as
// memory.max, memory.peak or memory.limit_in_bytes. "max", the v2 spelling of
// no limit, and anything that is not a positive number read as zero: unknown,
// which every caller treats as "say nothing".
func CgroupBytes(text []byte) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(string(text)), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	// cgroup v1 spells "no limit" as the largest page-aligned int64, which
	// is not a limit anyone has.
	if n >= 1<<62 {
		return 0
	}
	return n
}

// MemTotal reads MemTotal from /proc/meminfo's text, in bytes, or zero.
func MemTotal(meminfo []byte) int64 {
	sc := bufio.NewScanner(bytes.NewReader(meminfo))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || f[0] != "MemTotal:" {
			continue
		}
		kb, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil || kb <= 0 {
			return 0
		}
		return kb * 1024
	}
	return 0
}
