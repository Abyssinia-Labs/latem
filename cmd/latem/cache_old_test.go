package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/volume"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// seedFile makes a file under the config directory, and returns the directory
// it is in.
func seedFile(t *testing.T, configDir string, path ...string) string {
	t.Helper()
	dir := filepath.Join(append([]string{configDir}, path...)...)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "contents"), []byte("warm"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// volumes is a Docker daemon that has volumes and nothing else.
type volumes struct {
	mu    sync.Mutex
	named map[string]*volume.Volume
}

func (v *volumes) add(name string, labels map[string]string) string {
	labels[cache.LabelManaged] = "true"
	v.named[name] = &volume.Volume{Name: name, Labels: labels, UsageData: &volume.UsageData{Size: 4}}
	return name
}

func (v *volumes) has(name string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.named[name] != nil
}

func (v *volumes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		w.Header().Set("Api-Version", "1.47")
	case strings.HasSuffix(r.URL.Path, "/system/df"):
		usage := types.DiskUsage{}
		for _, vol := range v.named {
			usage.Volumes = append(usage.Volumes, vol)
		}
		_ = json.NewEncoder(w).Encode(usage)
	case r.Method == http.MethodDelete && v.named[path.Base(r.URL.Path)] != nil:
		delete(v.named, path.Base(r.URL.Path))
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// addDockerRunner gives the configuration a docker runner named box, and a
// daemon.
func addDockerRunner(t *testing.T, configDir string) *volumes {
	t.Helper()
	sock := filepath.Join(configDir, "docker.sock")
	f, err := os.OpenFile(filepath.Join(configDir, "config.toml"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`
[docker]
host = "unix://` + sock + `"

[[runner]]
name        = "box"
executor    = "docker"
labels      = ["box"]
concurrency = 1

  [runner.docker]
  default_image = "ghcr.io/example/ci:1"
  min_free_gb = 0.001
`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return startEngine(t, sock)
}

// startEngine answers as a Docker daemon at sock.
func startEngine(t *testing.T, sock string) *volumes {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	v := &volumes{named: map[string]*volume.Volume{}}
	srv := &http.Server{Handler: v, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return v
}

func cacheLabels(runner, name string, g sharing.Group) map[string]string {
	return map[string]string{cache.LabelRunner: runner, cache.LabelCache: name,
		cache.LabelFor: string(g.Kind), cache.LabelRepo: g.Repo}
}

// A name is deleted for everyone who shares it on the runner: a person who
// thinks a cache is corrupt should not have to know how many there are.
func TestCacheRm_DeletesTheNameForEveryGroupOnTheRunner(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	docker := addDockerRunner(t, dir)
	vol := func(g sharing.Group, name string) string {
		return docker.add(g.Volume(sharing.CacheVolume, "box", name), cacheLabels("box", name, g))
	}
	branches, pulls := vol(sharing.ForBranches(), "bun"), vol(sharing.ForPulls("app"), "bun")
	other := vol(sharing.ForPulls("app"), "gradle")

	stdout, _, err := execCommand(t, "cache", "ls")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SHARED BY", "branches and tags", "pull requests of app", "3 caches"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the listing does not say %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "--old") {
		t.Errorf("it speaks of old caches where there are none:\n%s", stdout)
	}

	stdout, _, err = execCommand(t, "cache", "rm", "bun")
	if err != nil {
		t.Fatal(err)
	}
	if docker.has(branches) || docker.has(pulls) || !docker.has(other) {
		t.Errorf("left: branches' %t, pull requests' %t, another cache %t; want only the last",
			docker.has(branches), docker.has(pulls), docker.has(other))
	}
	for _, want := range []string{"shared by branches and tags", "shared by pull requests of app"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("it does not say %q:\n%s", want, stdout)
		}
	}
}

// Runner ios was a docker one and box a native one. What each left is listed
// where it is, and deleted there.
func TestCacheRm_DeletesWhatARunnerLeftAsAnotherKind(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	docker := addDockerRunner(t, dir)
	g := sharing.ForBranches()
	vol := docker.add(g.Volume(sharing.CacheVolume, "ios", "bun"), cacheLabels("ios", "bun", g))
	gone := docker.add(g.Volume(sharing.CacheVolume, "sold", "pnpm"), cacheLabels("sold", "pnpm", g))
	was := seedCache(t, dir, "box", "gradle")
	for _, name := range []string{"bun", "gradle", "pnpm"} {
		if stdout, _, err := execCommand(t, "cache", "rm", name); err != nil {
			t.Errorf("cache rm %s: %v\n%s", name, err, stdout)
		}
	}
	if docker.has(vol) || docker.has(gone) || exists(was) {
		t.Errorf("still there: a volume %t, a removed runner's %t, a directory %t", docker.has(vol), docker.has(gone), exists(was))
	}
}

// What an earlier latem left for every job on a docker runner goes, and what is
// in use stays: a native runner's all of it. Asking again finds nothing.
func TestCacheRmOld_DeletesWhatNoJobUsesAndNothingElse(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	docker := addDockerRunner(t, dir)
	g := sharing.ForBranches()
	oldVolumes := []string{
		docker.add("latem-cache-box-bun", map[string]string{cache.LabelRunner: "box", cache.LabelCache: "bun"}),
		docker.add("latem-toolcache-box-0123456789ab", map[string]string{}),
	}
	oldWarm := seedWarm(t, dir, "app", "box", "test", time.Now())
	usedVolumes := []string{
		docker.add(g.Volume(sharing.CacheVolume, "box", "bun"), cacheLabels("box", "bun", g)),
		docker.add(g.Volume(sharing.ToolCacheVolume, "box", "")+"-0123456789ab", map[string]string{}),
	}
	used := []string{
		seedCache(t, dir, "ios", "bun"),
		seedFile(t, dir, "toolcache", "ios", "node"),
		seedWarm(t, dir, "app", "ios", "test", time.Now()),
		seedFile(t, dir, "warm", ".branches", "app", "box", "test"),
	}

	stdout, _, err := execCommand(t, "cache", "ls")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no job", "no job any more: 3.", "latem cache rm --old"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the listing does not say %q:\n%s", want, stdout)
		}
	}
	if !docker.has(oldVolumes[0]) || !docker.has(oldVolumes[1]) || !exists(oldWarm) {
		t.Fatal("listing deleted something")
	}

	stdout, _, err = execCommand(t, "cache", "rm", "--old")
	if err != nil {
		t.Fatalf("cache rm --old: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "3 removed, ") {
		t.Errorf("it does not say how many it removed:\n%s", stdout)
	}
	if docker.has(oldVolumes[0]) || docker.has(oldVolumes[1]) || exists(oldWarm) {
		t.Errorf("left: the cache %t, the tool cache %t, the warm workspace %t",
			docker.has(oldVolumes[0]), docker.has(oldVolumes[1]), exists(oldWarm))
	}
	for _, name := range usedVolumes {
		if !docker.has(name) {
			t.Errorf("volume %s is in use, and gone", name)
		}
	}
	for _, path := range used {
		if !exists(path) {
			t.Errorf("%s is in use, and gone", path)
		}
	}

	stdout, _, err = execCommand(t, "cache", "rm", "--old")
	if err != nil || !strings.Contains(stdout, "nothing old here") {
		t.Errorf("a second time: %v\n%s", err, stdout)
	}
}

// --old is all of them: a name beside it would read as "the old bun".
func TestCacheRmOld_TakesNoNameAndNoRunner(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	docker := addDockerRunner(t, dir)
	old := docker.add("latem-cache-box-bun", map[string]string{cache.LabelRunner: "box", cache.LabelCache: "bun"})
	for _, args := range [][]string{{"bun"}, {"--runner", "box"}} {
		_, _, err := execCommand(t, append([]string{"cache", "rm", "--old"}, args...)...)
		if err == nil || exitCode(err) != ExitUsage {
			t.Errorf("%v: %v, want a usage error", args, err)
		}
	}
	if !docker.has(old) {
		t.Error("the refused command deleted it anyway")
	}
}
