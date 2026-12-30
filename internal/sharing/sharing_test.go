package sharing

import (
	"strings"
	"testing"
)

// The names are where the separation is: a volume, and the lock named for it,
// is shared by exactly the jobs that arrive at the same one.
func TestVolume_IsNamedAsDocumented(t *testing.T) {
	for _, tc := range []struct {
		group            Group
		what, name, want string
	}{
		{ForBranches(), CacheVolume, "pnpm", "latem-cache.branches-mini-pnpm-"},
		{ForPulls("app"), CacheVolume, "pnpm", "latem-cache.pulls-mini-app-pnpm-"},
		{ForChanges("app"), CacheVolume, "pnpm", "latem-cache.changes-mini-app-pnpm-"},
		{ForBranches(), ToolCacheVolume, "", "latem-toolcache.branches-mini-"},
		{ForPulls("app"), ToolCacheVolume, "", "latem-toolcache.pulls-mini-app-"},
	} {
		got := tc.group.Volume(tc.what, "mini", tc.name)
		digest, ok := strings.CutPrefix(got, tc.want)
		if !ok || len(digest) != 12 || strings.Trim(digest, "0123456789abcdef") != "" {
			t.Errorf("%v: volume %q, want %q and twelve hex digits", tc.group, got, tc.want)
		}
	}
	// A name is what finds last week's cache again.
	if got := ForBranches().Volume(CacheVolume, "mini", "pnpm"); got != "latem-cache.branches-mini-pnpm-3dba7dc74dcd" {
		t.Errorf("the name has changed, and every machine starts cold: %q", got)
	}
}

// Runners, repositories and caches may all have hyphens and dots in their
// names, and a pull request chooses those of its caches. No choice makes two
// caches one, on either side: not another group's, not another runner's.
func TestVolume_NoTwoCachesMeet(t *testing.T) {
	names := []string{"a", "b", "a-b", "b-c", "a-b-c", "c", "branches", "branches-a", "a.b", "pulls-a", "linux", "linux-a", "mini-pnpm", "pnpm"}
	groups := []Group{ForBranches()}
	for _, repo := range names {
		groups = append(groups, ForPulls(repo), ForChanges(repo))
	}
	type which struct {
		g            Group
		runner, name string
	}
	seen := map[string]which{}
	for _, runner := range []string{"linux", "linux-a", "branches-linux", "pulls-linux", "mac", "mac-mini"} {
		for _, g := range groups {
			for _, name := range append(names, "") {
				vol, now := g.Volume(CacheVolume, runner, name), which{g, runner, name}
				if was, ok := seen[vol]; ok {
					t.Fatalf("volume %q is of %+v and of %+v", vol, was, now)
				}
				seen[vol] = now
				if strings.HasPrefix(vol, CacheVolume+"-") {
					t.Errorf("%q reads as an earlier latem's", vol)
				}
			}
		}
	}
	// The pair a person is likely to have: these two read the same but for the
	// digest.
	a := ForBranches().Volume(CacheVolume, "mac", "mini-pnpm")
	b := ForBranches().Volume(CacheVolume, "mac-mini", "pnpm")
	if a == b || a[:len(a)-12] != b[:len(b)-12] {
		t.Errorf("runner mac's mini-pnpm is %q and runner mac-mini's pnpm %q", a, b)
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
