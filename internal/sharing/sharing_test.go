package sharing

import (
	"path/filepath"
	"strings"
	"testing"
)

// The names are where the separation is: a volume, a directory or a lock is
// shared by exactly the jobs that arrive at the same one.
func TestNames_AreAsDocumented(t *testing.T) {
	for _, tc := range []struct {
		group       Group
		volume, dir string
	}{
		{Group{}, "latem-cache-mini-pnpm", "mini"},
		{ForBranches(), "latem-cache.branches-mini-pnpm", ".branches/mini"},
		{ForPulls("app"), "latem-cache.pulls-mini-app-pnpm-", ".pulls/mini/app"},
		{ForChanges("app"), "latem-cache.changes-mini-app-pnpm-", ".changes/mini/app"},
	} {
		got := tc.group.Volume(CacheVolume, "mini", "pnpm")
		if tc.group.Repo != "" {
			// And a digest of its parts, which the test below is about.
			if len(got) != len(tc.volume)+8 {
				t.Errorf("%v: volume %q does not end in eight digits", tc.group, got)
			}
			got = got[:len(tc.volume)]
		}
		if got != tc.volume {
			t.Errorf("%v: volume %q, want %q", tc.group, got, tc.volume)
		}
		if got := tc.group.Dir("mini"); got != filepath.FromSlash(tc.dir) {
			t.Errorf("%v: directory %q, want %q", tc.group, got, tc.dir)
		}
	}
	if got := ForBranches().Volume(ToolCacheVolume, "mini", ""); got != "latem-toolcache.branches-mini" {
		t.Errorf("tool cache %q", got)
	}
}

// A pull request chooses the names of its caches, and a person those of runners
// and repositories. No choice makes one group's name another's.
func TestNames_NoTwoGroupsMeet(t *testing.T) {
	names := []string{"a", "b", "a-b", "b-c", "a-b-c", "c", "branches", "branches-a", "a.b", "pulls-a", "linux", "linux-a"}
	groups := []Group{{}, ForBranches()}
	for _, repo := range names {
		groups = append(groups, ForPulls(repo), ForChanges(repo))
	}
	type key struct{ what, place string }
	seen := map[key]Group{}
	for _, runner := range []string{"linux", "linux-a", "branches-linux", "pulls-linux"} {
		for _, g := range groups {
			for _, name := range names {
				for _, k := range []key{
					{"volume", g.Volume(CacheVolume, runner, name)},
					{"directory", filepath.Join(g.Dir(runner), name)},
				} {
					if was, ok := seen[k]; ok && was != g {
						t.Errorf("%s %q is of %v and of %v", k.what, k.place, was, g)
					}
					seen[k] = g
				}
			}
		}
	}
	// Two repositories whose names and caches' run together the same.
	if a, b := ForPulls("a").Volume(CacheVolume, "linux", "b-c"), ForPulls("a-b").Volume(CacheVolume, "linux", "c"); a == b {
		t.Errorf("repositories a and a-b both have %q", a)
	}
}

// A caller that says nobody's gets no cache, and so does one with a repository
// that could lead somewhere else.
func TestValidate_RefusesWhatNoJobMayBeGiven(t *testing.T) {
	for _, g := range []Group{ForBranches(), ForPulls("app"), ForChanges("my.app-2")} {
		if err := g.Validate(); err != nil {
			t.Errorf("%v refused: %v", g, err)
		}
	}
	for _, g := range []Group{
		{}, {Kind: "anything"}, {Kind: Branches, Repo: "app"},
		ForPulls(""), ForPulls(".."), ForPulls("a/b"), ForPulls("a..b"), ForPulls(".app"),
		ForPulls("App"), ForChanges(""), ForChanges(strings.Repeat("a", 65)),
	} {
		if g.Validate() == nil {
			t.Errorf("%+v was accepted", g)
		}
	}
}
