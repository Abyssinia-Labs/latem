package docker

import (
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

// What a daemon on cgroup v2 says of a container that wrote a 200 MB file and
// holds 0.4 MB: usage, which is memory.current, has the file in it.
const wroteAFile = `{"cpu_stats":{"cpu_usage":{"total_usage":1500000000},"online_cpus":6},
"memory_stats":{"usage":217055232,"limit":12514791424,"stats":{"anon":421888,"file":209715200,"shmem":0,
"kernel_stack":16384,"slab_reclaimable":6000000,"slab_unreclaimable":100000,"sock":0}}}`

// A134: the page cache is not the job's memory.
func TestUsage_MemoryIsWhatTheJobHoldsAndNotItsFiles(t *testing.T) {
	e := &runEnv{api: &fakeAPI{stats: map[string]string{"c1": wroteAFile}}, containerID: "c1"}
	u, err := e.Usage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(421888 + 16384 + 100000); !u.HasMemory || u.Memory != want {
		t.Errorf("holds %d (%v), want %d", u.Memory, u.HasMemory, want)
	}
	if u.CPU != 1500*time.Millisecond || u.CPUs != 6 || u.MemoryTotal != 12514791424 {
		t.Errorf("usage = %+v", u)
	}
	// The runner's own limit is what the job could use, not Docker's cores.
	e.resources = container.Resources{NanoCPUs: 1_500_000_000}
	if u, _ = e.Usage(t.Context()); u.CPUs != 1.5 {
		t.Errorf("of %v cores, want the runner's 1.5", u.CPUs)
	}
}

// A `uses: docker://` step has a container of its own. It counts while it is
// there, and its CPU time stays when it is gone.
func TestUsage_AStepsOwnContainerCounts(t *testing.T) {
	const step = `{"cpu_stats":{"cpu_usage":{"total_usage":4000000000}},"memory_stats":{"stats":{"anon":1000000}}}`
	api := &fakeAPI{stats: map[string]string{"c1": wroteAFile, "s1": step}}
	e := &runEnv{api: api, containerID: "c1", sidecars: []string{"s1"}}
	alone := int64(421888 + 16384 + 100000)
	u, err := e.Usage(t.Context())
	if err != nil || u.CPU != 5500*time.Millisecond || u.Memory != alone+1000000 {
		t.Fatalf("beside its step: %+v, %v", u, err)
	}
	delete(api.stats, "s1") // gone, and still on the list for a moment
	for range 2 {
		if u, err = e.Usage(t.Context()); err != nil || u.CPU != 5500*time.Millisecond || u.Memory != alone {
			t.Errorf("after its step: %+v, %v", u, err)
		}
		e.sidecars = nil
	}
}

// An engine that doesn't break memory down, or a container that isn't there,
// gives no number and not a wrong one.
func TestUsage_NoNumberRatherThanAWrongOne(t *testing.T) {
	e := &runEnv{containerID: "c1", api: &fakeAPI{stats: map[string]string{
		"c1": `{"cpu_stats":{"cpu_usage":{"total_usage":5}},"memory_stats":{"usage":217055232}}`}}}
	if u, err := e.Usage(t.Context()); err != nil || u.HasMemory {
		t.Errorf("without a breakdown: %+v, %v", u, err)
	}
	for name, stats := range map[string]map[string]string{
		"gone": nil, "stopped": {"c1": `{"cpu_stats":{},"memory_stats":{}}`}, "no JSON": {"c1": "<html>"},
	} {
		e.api = &fakeAPI{stats: stats}
		if u, err := e.Usage(t.Context()); err == nil {
			t.Errorf("%s: %+v", name, u)
		}
	}
}

func TestMemoryHeld_CgroupV1(t *testing.T) {
	got, ok := memoryHeld(map[string]uint64{"cache": 1 << 30, "rss": 5, "total_rss": 700, "total_shmem": 30})
	if !ok || got != 730 {
		t.Errorf("held %d, %v", got, ok)
	}
}

func TestCPUWait_IsWhatTheCgroupSaysAndNothingWhereItDoesNot(t *testing.T) {
	const file = "some avg10=12.50 avg60=3.10 avg300=0.70 total=2500000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=99\n"
	api := &fakeAPI{pressure: file}
	e := &runEnv{api: api, containerID: "c1"}
	if w, ok := e.CPUWait(t.Context()); !ok || w != 2500*time.Millisecond {
		t.Errorf("waited %s, %v", w, ok)
	}
	api.pressure = ""
	if w, ok := e.CPUWait(t.Context()); ok {
		t.Errorf("an image that cannot say said %s", w)
	}
	for _, bad := range []string{"some avg10=0", "some total=-1", "some total=99999999999999999999", "full total=5"} {
		if w, ok := pressureTotal([]byte(bad)); ok {
			t.Errorf("%q read as %s", bad, w)
		}
	}
}
