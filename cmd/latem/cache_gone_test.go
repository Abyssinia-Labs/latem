package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// says runs a command that must succeed, and checks what it prints.
func says(t *testing.T, args []string, want, never []string) {
	t.Helper()
	stdout, _, err := execCommand(t, args...)
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, stdout)
	}
	for _, s := range want {
		if !strings.Contains(stdout, s) {
			t.Errorf("%v does not say %q:\n%s", args, s, stdout)
		}
	}
	for _, s := range never {
		if strings.Contains(stdout, s) {
			t.Errorf("%v says %q:\n%s", args, s, stdout)
		}
	}
}

// A machine that had a docker runner still has its volumes. With no docker
// runner in the config, the engine that answers is asked about them.
func TestCacheRmOld_WithoutADockerRunnerItAsksTheEngineThatAnswers(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	sock := filepath.Join(dir, "engine.sock")
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	docker := startEngine(t, sock)
	old := docker.add("latem-cache-box-bun", map[string]string{cache.LabelRunner: "box", cache.LabelCache: "bun"})
	g := sharing.ForPulls("app")
	since := docker.add(g.Volume(sharing.CacheVolume, "box", "bun"), cacheLabels("box", "bun", g))

	unseen := []string{"not looked at"}
	says(t, []string{"cache", "ls"}, []string{old, "no job any more: 1.",
		"pull requests of app, on a runner that config.toml doesn't have"}, unseen)
	says(t, []string{"cache", "rm", "--old"}, []string{"removed " + old, "1 removed"}, unseen)
	if docker.has(old) || !docker.has(since) {
		t.Errorf("left: the old one %t, one that says whose it is %t", docker.has(old), docker.has(since))
	}
	says(t, []string{"cache", "rm", "bun"}, []string{"removed " + since}, unseen)
}

// With no engine to ask, nobody knows whether there are volumes. The commands
// say that, and call nothing empty.
func TestCache_WithoutAnEngineItSaysThatVolumesWereNotLookedAt(t *testing.T) {
	cacheConfigDir(t, "ios")
	unseen := []string{"Docker volumes were not looked at: no Docker engine answers at unix://", "no-engine.sock"}
	says(t, []string{"cache", "ls"}, unseen, []string{"no caches yet"})
	says(t, []string{"cache", "rm", "--old"}, unseen, []string{"nothing old here"})
	_, _, err := execCommand(t, "cache", "rm", "bun")
	if err == nil || !strings.Contains(err.Error(), "were not looked at") {
		t.Errorf("cache rm of a name it cannot find: %v", err)
	}
}

// No runner builds again in the workspace of one that is gone from the config.
// It is listed as that and removed, but not from under a run. Neither a native
// runner's nor a docker runner's current ones are touched.
func TestCacheRmOld_TakesTheWarmWorkspacesOfARunnerThatIsGone(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	addDockerRunner(t, dir)
	free := seedWarm(t, dir, "app", "sold", "test", time.Now())
	pulls := seedFile(t, dir, "warm", ".pulls", "app", "sold", "test")
	was := seedFile(t, dir, "warm", ".branches", "app", "ios", "test") // when ios was docker
	held := seedWarm(t, dir, "app", "sold", "held", time.Now())
	used := []string{
		seedWarm(t, dir, "app", "ios", "test", time.Now()),
		seedFile(t, dir, "warm", ".changes", "app", "ios", "test"),
		seedFile(t, dir, "warm", ".pulls", "app", "box", "test"),
	}
	lock, err := os.OpenFile(filepath.Join(held, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	says(t, []string{"cache", "ls"}, []string{"no job: its runner is gone", "no job any more: 4.",
		"branches and tags", "changes runs of app", "pull requests of app"}, nil)
	says(t, []string{"cache", "rm", "--old"}, []string{"3 removed", "left " + held}, nil)
	if exists(free) || exists(pulls) || exists(was) || !exists(held) {
		t.Errorf("left: %t, %t, %t; the held one: %t", exists(free), exists(pulls), exists(was), exists(held))
	}
	says(t, []string{"cache", "rm", "--old"}, []string{"left " + held}, []string{"nothing old"})

	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	says(t, []string{"cache", "rm", "--old"}, []string{"1 removed"}, []string{"left "})
	says(t, []string{"cache", "rm", "--old"}, []string{"nothing old here"}, nil)
	for _, path := range used {
		if !exists(path) {
			t.Errorf("%s is in use, and gone", path)
		}
	}
}

// A native job links ~/.gradle to its runner's cache, and the link outlives the
// runner. The person's own Gradle uses that folder and keeps its settings there,
// so --old leaves it, for a runner that is gone and for one that is docker now.
// Asked for by name, it is emptied, and the link still leads to a folder.
func TestCacheRm_AFolderThatTheHomeLinksToIsLeftByOldAndEmptiedByName(t *testing.T) {
	for _, runner := range []string{"sold", "box"} {
		t.Run(runner, func(t *testing.T) {
			dir := cacheConfigDir(t, "ios")
			addDockerRunner(t, dir)
			seedCache(t, dir, "ios", "gradle") // in use, and not to be touched below
			source := seedCache(t, dir, runner, "gradle")
			link := filepath.Join(os.Getenv("HOME"), ".gradle")
			if err := os.Symlink(source, link); err != nil {
				t.Fatal(err)
			}
			settings := filepath.Join(link, "gradle.properties")
			if err := os.WriteFile(settings, []byte("token=x"), 0o600); err != nil {
				t.Fatal(err)
			}

			folder := []string{"no job uses any more: 1.", "latem cache rm <name> --runner <runner>"}
			says(t, []string{"cache", "ls"}, append(folder, source, "no job"), []string{"used by no job any more"})
			says(t, []string{"cache", "rm", "--old"}, folder, []string{"nothing old", "removed "})
			if got, err := os.ReadFile(settings); err != nil || string(got) != "token=x" {
				t.Fatalf("--old took the person's settings: %q, %v", got, err)
			}

			says(t, []string{"cache", "rm", "gradle", "--runner", runner}, []string{"emptied " + source}, nil)
			if exists(settings) {
				t.Error("asked for by name, it was not emptied")
			}
			if info, err := os.Stat(link); err != nil || !info.IsDir() {
				t.Errorf("~/.gradle leads nowhere: %v", err)
			}
			says(t, []string{"cache", "ls"}, []string{"1 cache,"}, []string{source, "no job"})
			if !exists(filepath.Join(dir, "caches", "ios", "gradle", "contents")) {
				t.Error("another runner's cache went too")
			}
		})
	}
}

// A tool cache's volume does not say whose it is, so the listing works it out
// from its name, and says so when it can't. A run's own volume is no cache.
func TestCacheLs_SaysWhoseAToolCacheIs(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	docker := addDockerRunner(t, dir)
	tools := func(g sharing.Group, runner string) {
		docker.add(g.Volume(sharing.ToolCacheVolume, runner, "")+"-0123456789ab", map[string]string{})
	}
	tools(sharing.ForBranches(), "box")
	tools(sharing.ForPulls("app"), "box")
	tools(sharing.ForBranches(), "ios")
	tools(sharing.ForBranches(), "sold")
	docker.add("latem-run-r1", map[string]string{})
	says(t, []string{"cache", "ls"}, []string{"branches and tags, on box", "pull requests of app, on box",
		"branches and tags, when ios was docker", "unknown: no runner here has it", "4 caches"}, []string{"latem-run-r1", "--old"})
}
