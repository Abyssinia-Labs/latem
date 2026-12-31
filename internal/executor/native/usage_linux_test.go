package native

import (
	"testing"
	"time"
)

func TestParseStat_ANameMayHoldAnything(t *testing.T) {
	p, cpu, ok := parseStat([]byte("4242 (a) b (c) S 17 4240 4240 0 -1 4194560 90 0 0 0 150 25 300 25 20 0 1 0 98765 1000 10\n"))
	if !ok || p != (proc{pid: 4242, ppid: 17, pgid: 4240, start: 98765, name: "a) b (c"}) || cpu != 5*time.Second {
		t.Errorf("read %+v, %s, %v", p, cpu, ok)
	}
	for _, bad := range []string{"", "12", "12 (x", "x (y) S 1", "12 (sh) S 1 2 3"} {
		if p, _, ok := parseStat([]byte(bad)); ok {
			t.Errorf("%q read as %+v", bad, p)
		}
	}
}
