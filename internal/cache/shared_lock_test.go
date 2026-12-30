package cache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A117 tests: a cache can be held shared, by any number of runs at once, and
// eviction still waits for every one of them.

func shared(name string) []Request {
	return []Request{{Name: name, Target: "/cache/" + name, Lock: LockShared}}
}

func exclusive(name string) []Request {
	return []Request{{Name: name, Target: "/cache/" + name, Lock: LockExclusive}}
}

// The ticket's measurement: two jobs that both mount the bun cache ran one
// after the other, the second waiting about two minutes. Shared, the second
// gets in at once — in this agent and from another process alike.
func TestAcquire_TwoRunsMountASharedCacheAtOnce(t *testing.T) {
	root := t.TempDir()
	// A timeout far below the test's patience: a second holder that has to
	// wait for the first fails, rather than passing slowly.
	l := newLocal(t, root, 100*time.Millisecond)
	other := newLocal(t, root, 100*time.Millisecond)
	ctx := context.Background()

	if _, err := l.Acquire(ctx, branches("linux"), "run-a", shared("bun")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Acquire(ctx, branches("linux"), "run-b", shared("bun")); err != nil {
		t.Fatalf("a second run in the same agent waited for a shared cache: %v", err)
	}
	if _, err := other.Acquire(ctx, branches("linux"), "run-c", shared("bun")); err != nil {
		t.Fatalf("a run in another process waited for a shared cache: %v", err)
	}
	if n := l.locks.holders(l.paths.lockPath(branches("linux"), "bun", false)); n != 2 {
		t.Errorf("this agent holds the cache %d times, want 2", n)
	}
}

// Shared is shared with other shared holders only. A run that asks for the
// same cache exclusively — another repository whose jobs.yaml did not say
// shared — still waits for all of them, and they for it.
func TestAcquire_ExclusiveAndSharedExcludeEachOther(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, 100*time.Millisecond)
	other := newLocal(t, root, 100*time.Millisecond)
	ctx := context.Background()

	if _, err := l.Acquire(ctx, branches("linux"), "run-a", shared("pnpm")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Acquire(ctx, branches("linux"), "run-x", exclusive("pnpm")); !errors.Is(err, ErrLockTimeout) {
		t.Errorf("exclusive behind a shared holder, same agent: err = %v, want ErrLockTimeout", err)
	}
	if _, err := other.Acquire(ctx, branches("linux"), "run-y", exclusive("pnpm")); !errors.Is(err, ErrLockTimeout) {
		t.Errorf("exclusive behind a shared holder, other process: err = %v, want ErrLockTimeout", err)
	}
	if err := l.Release(ctx, branches("linux"), "run-a", []string{"pnpm"}); err != nil {
		t.Fatal(err)
	}

	if _, err := l.Acquire(ctx, branches("linux"), "run-x", exclusive("pnpm")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Acquire(ctx, branches("linux"), "run-b", shared("pnpm")); !errors.Is(err, ErrLockTimeout) {
		t.Errorf("shared behind an exclusive holder, same agent: err = %v, want ErrLockTimeout", err)
	}
	if _, err := other.Acquire(ctx, branches("linux"), "run-c", shared("pnpm")); !errors.Is(err, ErrLockTimeout) {
		t.Errorf("shared behind an exclusive holder, other process: err = %v, want ErrLockTimeout", err)
	}
}

// Today's behaviour, asked for by name: an exclusive cache admits one run at a
// time, and the next gets in once the first releases.
func TestAcquire_ExclusiveCacheKeepsOneRunAtATime(t *testing.T) {
	l := newLocal(t, t.TempDir(), 100*time.Millisecond)
	ctx := context.Background()

	for _, reqs := range [][]Request{exclusive("gradle"), {{Name: "gradle", Target: "/cache/gradle"}}} {
		if _, err := l.Acquire(ctx, branches("linux"), "run-a", exclusive("gradle")); err != nil {
			t.Fatal(err)
		}
		// The second request is once the explicit mode and once the zero
		// value, which must mean the same.
		if _, err := l.Acquire(ctx, branches("linux"), "run-b", reqs); !errors.Is(err, ErrLockTimeout) {
			t.Errorf("second run on an exclusive cache: err = %v, want ErrLockTimeout", err)
		}
		if err := l.Release(ctx, branches("linux"), "run-a", []string{"gradle"}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Acquire(ctx, branches("linux"), "run-b", reqs); err != nil {
			t.Fatalf("the cache stayed locked after Release: %v", err)
		}
		if err := l.Release(ctx, branches("linux"), "run-b", []string{"gradle"}); err != nil {
			t.Fatal(err)
		}
	}
}

// A release names its holder. One run releasing twice — teardown after a
// failed Acquire — must not drop the other run's shared hold, or prune would
// evict a cache that run is still reading.
func TestRelease_DropsOnlyItsOwnSharedHold(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, 100*time.Millisecond)
	other := newLocal(t, root, 100*time.Millisecond)
	ctx := context.Background()

	for _, h := range []string{"run-a", "run-b"} {
		if _, err := l.Acquire(ctx, branches("linux"), h, shared("go-mod")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := l.Release(ctx, branches("linux"), "run-b", []string{"go-mod"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.Acquire(ctx, branches("linux"), "run-x", exclusive("go-mod")); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("run-b's releases dropped run-a's hold: err = %v", err)
	}
	if err := l.Release(ctx, branches("linux"), "run-a", []string{"go-mod"}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Acquire(ctx, branches("linux"), "run-x", exclusive("go-mod")); err != nil {
		t.Fatalf("the cache stayed locked after both released: %v", err)
	}
}

// A steady stream of shared runs must not starve one that asks for the cache
// exclusively: once it waits, new shared runs wait behind it.
func TestAcquire_AWaitingExclusiveRunHoldsNewSharedRunsBack(t *testing.T) {
	l := newLocal(t, t.TempDir(), 5*time.Second)
	ctx := context.Background()

	if _, err := l.Acquire(ctx, branches("linux"), "run-a", shared("npm")); err != nil {
		t.Fatal(err)
	}
	gotExclusive := make(chan error, 1)
	go func() {
		_, err := l.Acquire(ctx, branches("linux"), "run-x", exclusive("npm"))
		gotExclusive <- err
	}()
	waitFor(t, func() bool {
		l.locks.mu.Lock()
		defer l.locks.mu.Unlock()
		return l.locks.gate(l.paths.lockPath(branches("linux"), "npm", false)).writersWaiting == 1
	})

	late, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := l.Acquire(late, branches("linux"), "run-b", shared("npm")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a shared run went ahead of a waiting exclusive one: err = %v", err)
	}

	if err := l.Release(ctx, branches("linux"), "run-a", []string{"npm"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-gotExclusive:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the exclusive run did not get the cache after the shared one released it")
	}
}

// An exclusive waiter that gives up must not leave shared runs held back
// behind a waiter that is no longer there.
func TestAcquire_AnExclusiveWaiterThatGivesUpLetsSharedRunsIn(t *testing.T) {
	l := newLocal(t, t.TempDir(), time.Second)
	ctx := context.Background()

	if _, err := l.Acquire(ctx, branches("linux"), "run-a", shared("pip")); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := l.Acquire(short, branches("linux"), "run-x", exclusive("pip")); err == nil {
		t.Fatal("exclusive acquired under a shared holder")
	}
	if _, err := l.Acquire(ctx, branches("linux"), "run-b", shared("pip")); err != nil {
		t.Fatalf("a shared run stayed held back by a waiter that had gone: %v", err)
	}
}

// One request asking for a cache exclusively and another shared, in one
// Acquire, holds it exclusively: the stricter answer cannot corrupt it.
func TestAcquire_MixedModesForOneCacheHoldItExclusively(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, 100*time.Millisecond)
	other := newLocal(t, root, 100*time.Millisecond)
	ctx := context.Background()

	reqs := append(shared("bun"), exclusive("bun")...)
	if _, err := l.Acquire(ctx, branches("linux"), "run-a", reqs); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Acquire(ctx, branches("linux"), "run-b", shared("bun")); !errors.Is(err, ErrLockTimeout) {
		t.Errorf("err = %v, want ErrLockTimeout: the cache should be held exclusively", err)
	}
}

func TestAcquire_RefusesAnUnknownLockMode(t *testing.T) {
	l := newLocal(t, t.TempDir(), time.Second)
	_, err := l.Acquire(context.Background(), branches("linux"), "run-a",
		[]Request{{Name: "bun", Target: "/cache/bun", Lock: "sometimes"}})
	if err == nil {
		t.Fatal("an unknown lock mode was accepted")
	}
}

// Prune takes LOCK_EX, so a cache shared by two runs is evicted only once both
// have let it go: not while both hold it, not while one still does.
func TestPrune_WaitsForEverySharedHolder(t *testing.T) {
	root := t.TempDir()
	agent := newLocal(t, root, time.Second)
	pruner := newLocal(t, root, time.Second)
	ctx := context.Background()

	for _, h := range []string{"run-a", "run-b"} {
		if _, err := agent.Acquire(ctx, branches("linux"), h, shared("bun")); err != nil {
			t.Fatal(err)
		}
	}
	entry := filepath.Join(root, "caches", ".branches", "linux", "bun", "entry")
	writeSized(t, entry, 4000, time.Now().Add(-500*time.Hour))

	prune := func() Report {
		t.Helper()
		// Both the agent's own daily pass and `latem cache prune` from a shell.
		for _, l := range []*Local{agent, pruner} {
			rep, err := l.Prune(ctx, PruneOptions{MaxVolumeBytes: 100})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.VolumesEvicted) > 0 {
				return rep
			}
		}
		return Report{}
	}

	if rep := prune(); len(rep.VolumesEvicted) != 0 {
		t.Fatalf("evicted %v while two runs held it", rep.VolumesEvicted)
	}
	if err := agent.Release(ctx, branches("linux"), "run-a", []string{"bun"}); err != nil {
		t.Fatal(err)
	}
	if rep := prune(); len(rep.VolumesEvicted) != 0 {
		t.Fatalf("evicted %v while one run still held it", rep.VolumesEvicted)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatal("the cache was evicted from under a run")
	}
	if err := agent.Release(ctx, branches("linux"), "run-b", []string{"bun"}); err != nil {
		t.Fatal(err)
	}
	if rep := prune(); len(rep.VolumesEvicted) != 1 {
		t.Fatalf("VolumesEvicted = %v once both had released, want the cache", rep.VolumesEvicted)
	}
	if _, err := os.Stat(entry); !os.IsNotExist(err) {
		t.Error("the entry survived the eviction")
	}
}

// While prune holds a cache, a run that asks for it waits rather than mounting
// it halfway through the deletion.
func TestPrune_HoldsTheLockWhileItEvicts(t *testing.T) {
	root := t.TempDir()
	l := newLocal(t, root, 100*time.Millisecond)
	path := l.paths.lockPath(branches("linux"), "bun", false)

	release, ok, err := l.locks.tryExclusive(path)
	if err != nil || !ok {
		t.Fatalf("tryExclusive = %v, %v", ok, err)
	}
	if _, err := l.Acquire(context.Background(), branches("linux"), "run-a", shared("bun")); !errors.Is(err, ErrLockTimeout) {
		t.Errorf("a run mounted a cache prune was evicting: err = %v", err)
	}
	release()
	if _, err := l.Acquire(context.Background(), branches("linux"), "run-a", shared("bun")); err != nil {
		t.Fatalf("the cache stayed locked after prune let go: %v", err)
	}
	if _, ok, _ := l.locks.tryExclusive(path); ok {
		t.Error("prune took a cache a run holds shared")
	}
}

// `latem cache rm` waits for every run sharing the cache, then deletes it.
func TestRemove_WaitsForEverySharedHolder(t *testing.T) {
	root := t.TempDir()
	agent := newLocal(t, root, 5*time.Second)
	cli := newLocal(t, root, 5*time.Second)
	ctx := context.Background()

	for _, h := range []string{"run-a", "run-b"} {
		if _, err := agent.Acquire(ctx, branches("linux"), h, shared("bun")); err != nil {
			t.Fatal(err)
		}
	}
	entry := filepath.Join(root, "caches", ".branches", "linux", "bun", "entry")
	writeSized(t, entry, 10, time.Now())

	done := make(chan error, 1)
	go func() { done <- cli.Remove(ctx, branches("linux"), "bun") }()

	for _, h := range []string{"run-a", "run-b"} {
		select {
		case err := <-done:
			t.Fatalf("rm finished while %s still held the cache: %v", h, err)
		case <-time.After(150 * time.Millisecond):
		}
		if _, err := os.Stat(entry); err != nil {
			t.Fatalf("rm deleted the cache while %s held it", h)
		}
		if err := agent.Release(ctx, branches("linux"), h, []string{"bun"}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rm did not finish after both runs released")
	}
	if _, err := os.Stat(entry); !os.IsNotExist(err) {
		t.Error("rm left the cache's contents")
	}
}

func TestRemove_TimesOutBehindAHolder(t *testing.T) {
	root := t.TempDir()
	agent := newLocal(t, root, time.Second)
	cli := newLocal(t, root, 100*time.Millisecond)
	ctx := context.Background()

	if _, err := agent.Acquire(ctx, branches("linux"), "run-a", shared("bun")); err != nil {
		t.Fatal(err)
	}
	if err := cli.Remove(ctx, branches("linux"), "bun"); !errors.Is(err, ErrLockTimeout) {
		t.Errorf("err = %v, want ErrLockTimeout", err)
	}
}

func TestRemove_VolumeWaitsAndRemoves(t *testing.T) {
	docker := newFakeDocker()
	l := newLocal(t, t.TempDir(), time.Second, func(o *Options) { o.Docker = docker })
	ctx := context.Background()

	if _, err := l.Acquire(ctx, branches("docker"), "run-a", shared("bun")); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(ctx, branches("docker"), "run-a", []string{"bun"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove(ctx, branches("docker"), "bun"); err != nil {
		t.Fatal(err)
	}
	if _, ok := docker.volumes["latem-cache.branches-docker-bun"]; ok {
		t.Error("the volume is still there")
	}
}

func TestParseLockMode(t *testing.T) {
	for in, want := range map[string]LockMode{"": LockExclusive, "exclusive": LockExclusive, "shared": LockShared} {
		got, err := ParseLockMode(in)
		if err != nil || got != want {
			t.Errorf("ParseLockMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseLockMode("Shared"); err == nil {
		t.Error("ParseLockMode accepted a mode it does not know")
	}
	if !LockMode("").Exclusive() || !LockExclusive.Exclusive() || LockShared.Exclusive() {
		t.Error("Exclusive() is wrong; anything but shared must be exclusive")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition never held")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
