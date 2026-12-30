package registry

import (
	"slices"
	"testing"
)

func TestRepoPolicy_TrustsNothingInReleaseRefs(t *testing.T) {
	p := RepoPolicy{AllowedRefs: []string{"*", "refs/tags/v*", "refs/pull/*/head"}, ReleaseRefs: []string{"*-fix-*", "refs/tags/v0-*"}}
	for ref, want := range map[string]struct{ trusted, release bool }{
		"refs/heads/main":        {true, false},
		"refs/heads/app-fix-1":   {false, true}, // in both
		"refs/heads/a/b":         {false, false},
		"refs/tags/v1":           {true, false},
		"refs/tags/v0-1":         {false, true},
		"refs/tags/app-fix-1":    {false, false}, // a branch's name is no tag's
		"refs/pull/7/head":       {true, false},  // and held, by A85
		"refs/heads/x-fix-1/sub": {false, false},
	} {
		if p.Trusts(ref) != want.trusted || p.OnlyReleases(ref) != want.release {
			t.Errorf("%s: trusted %v, only releases %v", ref, p.Trusts(ref), p.OnlyReleases(ref))
		}
	}
}

// Both lists let a ref's jobs start, and only allowed_refs trusts them.
func TestAdmitRef_ReleaseRefsAreAdmitted(t *testing.T) {
	p := RepoPolicy{AllowedRefs: []string{"main"}, ReleaseRefs: []string{"*-fix-*"}}
	if d := AdmitRef("run1", "app", "refs/heads/app-fix-1", p, NotApproved); !d.OK() {
		t.Errorf("a ref in release_refs: %+v", d)
	}
	if d := AdmitRef("run1", "app", "refs/heads/other", p, NotApproved); d.OK() {
		t.Error("a ref in neither list was let in")
	}
	if d := AdmitRef("run1", "app", "refs/tags/app-fix-1", p, NotApproved); d.OK() {
		t.Error("a tag named like such a branch was let in")
	}
}

func TestValidateReleaseRefs_TakesBranchesAndTagsAlone(t *testing.T) {
	for _, ok := range []string{"*-incident-fix-*", "agent/*", "refs/heads/fix-*", "refs/tags/rc-*"} {
		if err := ValidateReleaseRefs([]string{ok}); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "fix-[", "refs/pull/*/head", "refs/pull/7/merge", "refs/*", "refs/notes/x"} {
		if err := ValidateReleaseRefs([]string{"fine-*", bad}); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

func TestReleaseRefsOver_NamesThePlainRefsAPatternTakesIn(t *testing.T) {
	allowed := []string{"main", "release/*", "refs/heads/stable", "refs/pull/*/merge"}
	for pattern, want := range map[string][]string{
		"*-fix-*":         nil,
		"*":               {"main", "refs/heads/stable"},
		"refs/heads/main": {"main"},
		"release/*":       nil, // a pattern beside a pattern may be meant
	} {
		if got := ReleaseRefsOver(allowed, []string{pattern}); !slices.Equal(got, want) {
			t.Errorf("%s takes in %q, want %q", pattern, got, want)
		}
	}
}
