package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// A name is deleted for everyone who shares it on the runner: a person who
// thinks a cache is corrupt should not have to know how many there are.
func TestCacheRm_DeletesTheNameForEveryGroupOnTheRunner(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	branches := seedCache(t, dir, "ios", "bun")
	pulls := seedFile(t, dir, "caches", ".pulls", "ios", "app", "bun")
	other := seedFile(t, dir, "caches", ".pulls", "ios", "app", "gradle")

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
	assertEmptied(t, branches)
	assertEmptied(t, pulls)
	if !exists(filepath.Join(other, "contents")) {
		t.Error("it deleted another cache too")
	}
	for _, want := range []string{"shared by branches and tags", "shared by pull requests of app"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("it does not say %q:\n%s", want, stdout)
		}
	}
}

// The three things an earlier latem left on the host go, and what is in use
// stays. Asking again finds nothing.
func TestCacheRmOld_DeletesWhatNoJobUsesAndNothingElse(t *testing.T) {
	dir := cacheConfigDir(t, "ios")
	old := []string{
		seedFile(t, dir, "caches", "ios", "bun"),
		seedFile(t, dir, "toolcache", "ios", "node"),
		seedFile(t, dir, "warm", "app", "ios", "test"),
	}
	used := []string{
		seedCache(t, dir, "ios", "bun"),
		seedFile(t, dir, "caches", ".pulls", "ios", "app", "bun"),
		seedFile(t, dir, "toolcache", ".branches", "ios", "node"),
		seedWarm(t, dir, "app", "ios", "test", time.Now()),
	}

	stdout, _, err := execCommand(t, "cache", "ls")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no job", "no job any more: 2.", "latem cache rm --old"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the listing does not say %q:\n%s", want, stdout)
		}
	}
	for _, path := range old {
		if !exists(path) {
			t.Fatalf("listing deleted %s", path)
		}
	}

	stdout, _, err = execCommand(t, "cache", "rm", "--old")
	if err != nil {
		t.Fatalf("cache rm --old: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "3 removed, 12 B") {
		t.Errorf("it does not say how many it removed:\n%s", stdout)
	}
	for _, path := range old {
		if exists(path) {
			t.Errorf("%s is still there", path)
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
	old := seedFile(t, dir, "caches", "ios", "bun")
	for _, args := range [][]string{{"bun"}, {"--runner", "ios"}} {
		_, _, err := execCommand(t, append([]string{"cache", "rm", "--old"}, args...)...)
		if err == nil || exitCode(err) != ExitUsage {
			t.Errorf("%v: %v, want a usage error", args, err)
		}
	}
	if !exists(old) {
		t.Error("the refused command deleted it anyway")
	}
}
