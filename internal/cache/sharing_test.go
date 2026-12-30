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

// One name on one runner is as many caches as there are groups, and a run of
// one waits for no run of another: all five are held at once here.
func TestAcquire_EachGroupHasACacheOfItsOwn(t *testing.T) {
	for _, runner := range []string{"linux", "docker"} {
		t.Run(runner, func(t *testing.T) {
			docker := newFakeDocker()
			l := newLocal(t, t.TempDir(), time.Second, func(o *Options) { o.Docker = docker })
			got := sources(t, l, runner, allGroups...)
			slices.Sort(got)
			if len(slices.Compact(got)) != len(allGroups) {
				t.Errorf("five groups share: %q", got)
			}
			infos, err := l.List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var listed []sharing.Group
			for _, in := range infos {
				listed = append(listed, in.Group)
				if in.LastUsedAt.IsZero() {
					t.Errorf("%v: no last use, so its lock was looked for elsewhere", in.Group)
				}
			}
			for _, g := range allGroups {
				if !slices.Contains(listed, g) {
					t.Errorf("the listing %v is without %v", listed, g)
				}
			}
			if old, err := l.Unused(context.Background()); err != nil || len(old) != 0 {
				t.Errorf("Unused = %+v, %v; every one is in use", old, err)
			}
		})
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

// seedOld leaves what a latem before A130 did: a directory for the native
// runner, and for the Docker one a cache's volume and two tool caches, one of
// them in use by this latem.
func seedOld(t *testing.T, root string, docker *fakeDocker) (dir string) {
	t.Helper()
	dir = filepath.Join(root, "caches", "linux", "bun")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"pkg/blob", lockFileName} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	docker.volumes["latem-cache-docker-bun"] = &VolumeInfo{Name: "latem-cache-docker-bun", Runner: "docker", Cache: "bun", SizeBytes: 5}
	docker.volumes["latem-toolcache-docker-0123456789ab"] = &VolumeInfo{Name: "latem-toolcache-docker-0123456789ab", SizeBytes: 7}
	docker.volumes["latem-toolcache.branches-docker-0123456789ab"] = &VolumeInfo{Name: "latem-toolcache.branches-docker-0123456789ab", SizeBytes: 7}
	return dir
}

// What an earlier latem shared between all jobs is mounted for none, listed as
// old, and deleted only when somebody asks for that.
func TestUnused_AnEarlierLatemsCachesAreMountedByNobodyAndRemovedOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	root, docker := t.TempDir(), newFakeDocker()
	dir := seedOld(t, root, docker)
	l := newLocal(t, root, time.Second, func(o *Options) { o.Docker = docker })

	used := append(sources(t, l, "linux", allGroups...), sources(t, l, "docker", allGroups...)...)
	for _, s := range used {
		if s == dir || s == "latem-cache-docker-bun" {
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
	want := []string{dir, "latem-cache-docker-bun", "latem-toolcache-docker-0123456789ab"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("Unused = %q, want %q: the prune, or using the new ones, deleted some", got, want)
	}

	for _, in := range old {
		if err := l.RemoveUnused(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := l.Unused(ctx); err != nil || len(left) != 0 {
		t.Errorf("still there: %+v, %v", left, err)
	}
	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Errorf("the old runner's directory is still there: %v", err)
	}
	slices.Sort(docker.removed)
	if !slices.Equal(docker.removed, []string{"latem-cache-docker-bun", "latem-toolcache-docker-0123456789ab"}) {
		t.Errorf("volumes removed: %q", docker.removed)
	}
	for _, s := range used {
		if filepath.IsAbs(s) {
			if _, err := os.Stat(s); err != nil {
				t.Errorf("a cache in use went too: %v", err)
			}
		}
	}
}

// A cache in use is not one to clear away, whoever asks.
func TestRemoveUnused_RefusesACacheInUse(t *testing.T) {
	ctx := context.Background()
	l := newLocal(t, t.TempDir(), time.Second)
	sources(t, l, "linux", sharing.ForBranches())
	infos, err := l.List(ctx)
	if err != nil || len(infos) != 1 {
		t.Fatalf("List = %+v, %v", infos, err)
	}
	if err := l.RemoveUnused(ctx, infos[0]); err == nil {
		t.Error("it was removed")
	}
}

// A Docker runner that has become a native one, or has gone from the config,
// still has its old volumes to clear away.
func TestRemoveUnused_WorksForARunnerThatIsAnotherKindNow(t *testing.T) {
	ctx := context.Background()
	docker := newFakeDocker()
	l := newLocal(t, t.TempDir(), time.Second, func(o *Options) { o.Docker = docker })
	docker.volumes["latem-cache-linux-bun"] = &VolumeInfo{Name: "latem-cache-linux-bun", Runner: "linux", Cache: "bun"}
	old, err := l.Unused(ctx)
	if err != nil || len(old) != 1 {
		t.Fatalf("Unused = %+v, %v", old, err)
	}
	if err := l.RemoveUnused(ctx, old[0]); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(docker.removed, []string{"latem-cache-linux-bun"}) {
		t.Errorf("removed %q", docker.removed)
	}
}
