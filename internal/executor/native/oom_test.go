package native

import (
	"os"
	"path/filepath"
	"testing"
)

// cgroupTree lays out a cgroup v2 mount with the agent's service in it, and
// returns the mount, the /proc/self/cgroup file and the /proc/meminfo file.
func cgroupTree(t *testing.T, kills, serviceMax, sliceMax string) (root, self, meminfo string) {
	t.Helper()
	dir := t.TempDir()
	root = filepath.Join(dir, "cgroup")
	service := filepath.Join(root, "system.slice", "latem.service")
	if err := os.MkdirAll(service, 0o750); err != nil {
		t.Fatal(err)
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(service, "memory.events"), "low 0\nhigh 0\nmax 0\noom 0\noom_kill "+kills+"\n")
	write(filepath.Join(service, "memory.max"), serviceMax)
	write(filepath.Join(root, "system.slice", "memory.max"), sliceMax)
	self = filepath.Join(dir, "self-cgroup")
	write(self, "0::/system.slice/latem.service\n")
	meminfo = filepath.Join(dir, "meminfo")
	write(meminfo, "MemTotal:       16777216 kB\n")
	return root, self, meminfo
}

func setKills(t *testing.T, root, kills string) {
	t.Helper()
	p := filepath.Join(root, "system.slice", "latem.service", "memory.events")
	if err := os.WriteFile(p, []byte("oom 1\noom_kill "+kills+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// LAT-39: a kill counted in the agent's cgroup while the step ran is the
// evidence, and the limit is the tightest memory.max above it.
func TestOOMWatch_KillDuringStep(t *testing.T) {
	root, self, meminfo := cgroupTree(t, "2", "max\n", "4294967296\n")
	w := newOOMWatch(root, self, meminfo)
	if k := w.killed(); k != nil {
		t.Fatalf("before any kill: %+v", *k)
	}
	setKills(t, root, "3")
	k := w.killed()
	if k == nil {
		t.Fatal("killed() = nil after the count rose")
	}
	if k.Limit != 4<<30 || k.Peak != 0 {
		t.Errorf("kill = %+v, want the slice's 4 GiB and no peak", *k)
	}
}

func TestOOMWatch_NoLimitIsTheHost(t *testing.T) {
	root, self, meminfo := cgroupTree(t, "0", "max\n", "max\n")
	w := newOOMWatch(root, self, meminfo)
	setKills(t, root, "1")
	k := w.killed()
	if k == nil || k.Limit != 16<<30 {
		t.Fatalf("kill = %v, want the host's 16 GiB", k)
	}
}

// Nothing to read is no evidence, never a kill.
func TestOOMWatch_NoCgroupSeesNothing(t *testing.T) {
	root, _, meminfo := cgroupTree(t, "0", "max\n", "max\n")
	if w := newOOMWatch(root, filepath.Join(t.TempDir(), "missing"), meminfo); w.killed() != nil {
		t.Error("a missing /proc/self/cgroup saw a kill")
	}
	v1 := filepath.Join(t.TempDir(), "v1")
	if err := os.WriteFile(v1, []byte("12:memory:/system.slice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := newOOMWatch(root, v1, meminfo); w.dir != "" {
		t.Errorf("a v1-only host gave a watch on %q", w.dir)
	}
	if (oomWatch{}).killed() != nil {
		t.Error("the zero watch saw a kill")
	}
}
