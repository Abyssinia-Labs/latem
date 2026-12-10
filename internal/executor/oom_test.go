package executor

import "testing"

func TestOOMKillCount(t *testing.T) {
	for in, want := range map[string]struct {
		n  int64
		ok bool
	}{
		"low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\noom_group_kill 0\n": {1, true},
		"oom_kill_disable 0\nunder_oom 0\noom_kill 4\n":               {4, true},
		"oom_kill 0\n":                      {0, true},
		"oom_kill_disable 0\nunder_oom 0\n": {0, false}, // a kernel that does not count
		"":                                  {0, false},
		"oom_kill many\n":                   {0, false},
	} {
		n, ok := OOMKillCount([]byte(in))
		if n != want.n || ok != want.ok {
			t.Errorf("OOMKillCount(%q) = %d, %v; want %d, %v", in, n, ok, want.n, want.ok)
		}
	}
}

func TestCgroupBytes(t *testing.T) {
	for in, want := range map[string]int64{
		"8589934592\n":          8 << 30,
		"max\n":                 0,
		"9223372036854771712\n": 0, // v1's "no limit"
		"":                      0,
		"-1":                    0,
	} {
		if got := CgroupBytes([]byte(in)); got != want {
			t.Errorf("CgroupBytes(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestMemTotal(t *testing.T) {
	if got := MemTotal([]byte("MemTotal:        8131244 kB\nMemFree: 1 kB\n")); got != 8131244*1024 {
		t.Errorf("MemTotal = %d", got)
	}
	if got := MemTotal([]byte("MemFree: 1 kB\n")); got != 0 {
		t.Errorf("MemTotal without the line = %d, want 0", got)
	}
}
