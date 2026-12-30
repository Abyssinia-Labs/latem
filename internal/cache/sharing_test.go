package cache

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

func at(runner string, group sharing.Group) Place { return Place{Runner: runner, Group: group} }

// sources acquires one cache for each group and returns where each was.
func sources(t *testing.T, l *Local, runner string, groups ...sharing.Group) []string {
	t.Helper()
	var out []string
	for _, g := range groups {
		mounts, err := l.Acquire(context.Background(), at(runner, g), "run-"+g.String(), []Request{{Name: "bun", Target: "/bun"}})
		if err != nil {
			t.Fatalf("%v: %v", g, err)
		}
		out = append(out, mounts[0].Source)
	}
	return out
}

var allGroups = []sharing.Group{
	sharing.ForBranches(), sharing.ForPulls("app"), sharing.ForPulls("site"),
	sharing.ForChanges("app"), sharing.ForChanges("site"),
}

// listed is what List finds, and fails the test when that is nothing.
func listed(t *testing.T, l *Local) []Info {
	t.Helper()
	infos, err := l.List(context.Background())
	if err != nil || len(infos) == 0 {
		t.Fatalf("List = %+v, %v", infos, err)
	}
	return infos
}

// One name on one Docker runner is as many caches as there are groups, and a
// run of one waits for no run of another: all five are held at once here.
func TestAcquire_EachGroupHasACacheOfItsOwnOnADockerRunner(t *testing.T) {
	docker := newFakeDocker()
	l := newLocal(t, t.TempDir(), time.Second, func(o *Options) { o.Docker = docker })
	got := sources(t, l, "docker", allGroups...)
	slices.Sort(got)
	if len(slices.Compact(got)) != len(allGroups) {
		t.Errorf("five groups share: %q", got)
	}
	var groups []sharing.Group
	for _, in := range listed(t, l) {
		groups = append(groups, in.Group)
		if in.LastUsedAt.IsZero() {
			t.Errorf("%v: no last use, so its lock was looked for elsewhere", in.Group)
		}
	}
	for _, g := range allGroups {
		if !slices.Contains(groups, g) {
			t.Errorf("the listing %v is without %v", groups, g)
		}
	}
	if old, err := l.Unused(context.Background()); err != nil || len(old) != 0 {
		t.Errorf("Unused = %+v, %v; every one is in use", old, err)
	}
}

// Runner mac's cache mini-pnpm and runner mac-mini's cache pnpm run together
// the same. They are two volumes with two locks: two runs hold them at once, and
// deleting one leaves the other.
func TestAcquire_NamesThatRunTogetherAreTwoVolumesAndTwoLocks(t *testing.T) {
	ctx := context.Background()
	docker := newFakeDocker()
	l := newLocal(t, t.TempDir(), 100*time.Millisecond, func(o *Options) {
		o.Docker = docker
		o.Runners = map[string]RunnerConfig{"mac": {Executor: ExecutorDocker}, "mac-mini": {Executor: ExecutorDocker}}
	})
	var got []string
	for _, c := range []struct{ runner, name string }{{"mac", "mini-pnpm"}, {"mac-mini", "pnpm"}} {
		mounts, err := l.Acquire(ctx, branches(c.runner), "run-"+c.runner, []Request{{Name: c.name, Target: "/c"}})
		if err != nil {
			t.Fatalf("%s waited for the other runner's run: %v", c.runner, err)
		}
		got = append(got, mounts[0].Source)
	}
	if got[0] == got[1] || len(docker.volumes) != 2 {
		t.Fatalf("two runners' caches are %q", got)
	}
	if err := l.Release(ctx, branches("mac"), "run-mac", []string{"mini-pnpm"}); err != nil {
		t.Fatal(err)
	}
	for _, in := range listed(t, l) {
		if in.Runner == "mac" {
			if err := l.Remove(ctx, in); err != nil {
				t.Errorf("the other runner's run holds its lock: %v", err)
			}
		}
	}
	if !slices.Equal(docker.removed, got[:1]) {
		t.Errorf("removed %q, want %q", docker.removed, got[:1])
	}
}

// A runner whose caches are directories keeps the ones it always had, and has
// none for anybody else.
func TestAcquire_ADirectoryBackedRunnerKeepsOneGroupWhereItWas(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, time.Second)
	was := filepath.Join(root, "caches", "linux", "bun")
	writeSized(t, filepath.Join(was, "pkg"), 3, time.Now())
	if got := sources(t, l, "linux", sharing.ForBranches()); got[0] != was {
		t.Errorf("a branch's cache is at %s, and was at %s", got[0], was)
	}
	if in := listed(t, l); len(in) != 1 || in[0].Unused() || in[0].Group != sharing.ForBranches() {
		t.Errorf("it is listed as %+v", in)
	}
	for _, g := range allGroups[1:] {
		if _, err := l.Acquire(context.Background(), at("linux", g), "r", []Request{{Name: "bun", Target: "/bun"}}); err == nil {
			t.Errorf("%v was given a cache", g)
		}
	}
}

func TestAcquire_RefusesACallerThatDoesNotSayWhoseJobItIs(t *testing.T) {
	docker := newFakeDocker()
	l := newLocal(t, t.TempDir(), time.Second, func(o *Options) { o.Docker = docker })
	for _, runner := range []string{"linux", "docker"} {
		for _, g := range []sharing.Group{{}, sharing.ForPulls(""), sharing.ForPulls("../x"), {Kind: "x"}} {
			if _, err := l.Acquire(context.Background(), at(runner, g), "r", []Request{{Name: "bun", Target: "/bun"}}); err == nil {
				t.Errorf("%s: %+v was given a cache", runner, g)
			}
		}
	}
	if len(docker.volumes) != 0 {
		t.Errorf("volumes were made: %v", docker.volumes)
	}
}

// What an earlier latem shared between all jobs of a Docker runner is mounted
// for none, listed as old, and deleted only when somebody asks for that.
func TestUnused_AnEarlierLatemsVolumesAreMountedByNobodyAndRemovedOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	docker := newFakeDocker()
	l := newLocal(t, t.TempDir(), time.Second, func(o *Options) { o.Docker = docker })
	want := []string{"latem-cache-docker-bun", "latem-toolcache-docker-0123456789ab"}
	docker.volumes[want[0]] = &VolumeInfo{Name: want[0], Runner: "docker", Cache: "bun", SizeBytes: 5}
	docker.volumes[want[1]] = &VolumeInfo{Name: want[1], SizeBytes: 7}
	tools := sharing.ForBranches().Volume(sharing.ToolCacheVolume, "docker", "") + "-0123456789ab"
	docker.volumes[tools] = &VolumeInfo{Name: tools, SizeBytes: 7}

	used := append(sources(t, l, "docker", allGroups...), sources(t, l, "linux", sharing.ForBranches())...)
	for _, s := range used {
		if s == want[0] {
			t.Errorf("a job was given the old cache %s", s)
		}
	}
	if _, err := l.Prune(ctx, PruneOptions{}); err != nil {
		t.Fatal(err)
	}

	old, err := l.Unused(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, in := range old {
		got = append(got, in.Source)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("Unused = %q, want %q: the prune, or using the new ones, deleted some", got, want)
	}

	for _, in := range old {
		if err := l.Remove(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(docker.removed)
	if !slices.Equal(docker.removed, want) {
		t.Errorf("volumes removed: %q", docker.removed)
	}
	if len(docker.volumes) != len(allGroups)+1 {
		t.Errorf("a volume in use went too: %v", docker.volumes)
	}
}

// What is listed is deleted where it was found. A runner can have become
// another kind since, in either direction, or have gone from the config.
func TestRemove_DeletesWhatWasListedWhateverItsRunnerIsNow(t *testing.T) {
	kinds := map[string]map[string]RunnerConfig{
		"docker": {"mini": {Executor: ExecutorDocker}}, "native": {"mini": {Executor: ExecutorNative}}, "gone": {},
	}
	for was, now := range map[string]string{"docker": "native", "native": "docker"} {
		for _, now := range []string{now, "gone"} {
			t.Run(was+" to "+now, func(t *testing.T) {
				ctx := context.Background()
				root, docker := t.TempDir(), newFakeDocker()
				of := func(kind string) *Local {
					return newLocal(t, root, time.Second, func(o *Options) { o.Docker, o.Runners = docker, kinds[kind] })
				}
				before := of(was)
				source := sources(t, before, "mini", sharing.ForBranches())[0]
				if err := before.Release(ctx, branches("mini"), "run-"+sharing.ForBranches().String(), []string{"bun"}); err != nil {
					t.Fatal(err)
				}
				if was == "native" {
					writeSized(t, filepath.Join(source, "pkg"), 3, time.Now())
				}
				after := of(now)
				in := listed(t, after)
				if len(in) != 1 || in[0].Source != source {
					t.Fatalf("listed %+v, want %s", in, source)
				}
				if err := after.Remove(ctx, in[0]); err != nil {
					t.Fatal(err)
				}
				_, there := docker.volumes[source]
				if _, err := os.Stat(filepath.Join(source, "pkg")); err == nil || there {
					t.Errorf("%s was said to be removed, and is still there", source)
				}
			})
		}
	}
}

// A directory whose runner is gone from the config is one no job can use, and a
// native runner's is in use.
func TestUnused_ADirectoryWhoseRunnerIsGoneIsOne(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, time.Second)
	for _, runner := range []string{"linux", "sold"} {
		writeSized(t, filepath.Join(root, "caches", runner, "bun", "pkg"), 3, time.Now())
	}
	old, err := l.Unused(context.Background())
	if err != nil || len(old) != 1 || old[0].Runner != "sold" {
		t.Fatalf("Unused = %+v, %v; want the removed runner's alone", old, err)
	}
	if err := l.Remove(context.Background(), old[0]); err != nil {
		t.Fatal(err)
	}
	if in := listed(t, l); len(in) != 1 || in[0].Runner != "linux" {
		t.Errorf("once it is empty, it is still listed: %+v", in)
	}
}

// A run's own volume (A44) is latem's, and is no cache.
func TestList_ARunsOwnVolumeIsNoCache(t *testing.T) {
	docker := newFakeDocker()
	l := newLocal(t, t.TempDir(), time.Second, func(o *Options) { o.Docker = docker })
	docker.volumes["latem-run-1"] = &VolumeInfo{Name: "latem-run-1", SizeBytes: 5}
	if in, err := l.List(context.Background()); err != nil || len(in) != 0 {
		t.Errorf("List = %+v, %v", in, err)
	}
}

// A native job leaves a link in the home of the person whose machine it is, and
// their own tools go on using it. So the directory stays when it is emptied, also
// when no job uses it.
func TestRemove_AnOldDirectoryIsEmptiedAndStays(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, time.Second)
	dir := filepath.Join(root, "caches", "docker", "bun")
	writeSized(t, filepath.Join(dir, "pkg"), 3, time.Now())
	writeSized(t, filepath.Join(dir, lockFileName), 1, time.Now())
	in := listed(t, l)
	if len(in) != 1 || !in[0].Unused() {
		t.Fatalf("a Docker runner's directory is listed as %+v, want one no job uses", in)
	}
	if err := l.Remove(context.Background(), in[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pkg")); !os.IsNotExist(err) {
		t.Errorf("its contents are still there: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("a link to it leads nowhere now: %v", err)
	}
	if in, err := l.List(context.Background()); err != nil || len(in) != 0 {
		t.Errorf("it is empty, and listed as %+v, %v", in, err)
	}
}

// Go's module cache is read-only, directories too. It is evicted like any
// other, and its bytes are counted only once it is gone.
func TestPrune_EvictsAnEntryWhoseDirectoriesAreReadOnly(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, time.Second)
	entry := filepath.Join(root, "caches", "linux", "go-mod", "mod")
	writeSized(t, filepath.Join(entry, "pkg", "file"), 500, time.Now())
	if err := os.Chmod(filepath.Join(entry, "pkg"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(entry, "pkg"), 0o700) })
	report, err := l.Prune(context.Background(), PruneOptions{MaxVolumeBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entry); !os.IsNotExist(err) || report.BytesReclaimed != 500 {
		t.Errorf("reclaimed %d bytes, and the entry is still there: %v", report.BytesReclaimed, err == nil)
	}
}
