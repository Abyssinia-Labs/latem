package registry

import (
	"fmt"
	"strings"
)

// Trusts reports whether a normalized ref is one this machine's owner trusts:
// in allowed_refs, and not in release_refs (A129).
//
// It is the one answer to that question. A ref in release_refs is an agent's
// to write, so whatever trust allows is not allowed there, also when a wider
// pattern of allowed_refs matches it: vouching for a checkout (A53), being the
// base of an agent's changes (A91), having a tool installed (A124), and
// getting what a job asks for because it asks.
func (p RepoPolicy) Trusts(normalized string) bool {
	return MatchPolicy(normalized, ExpandPolicy(p.AllowedRefs)) && !p.OnlyReleases(normalized)
}

// OnlyReleases reports whether a normalized ref is in release_refs: its jobs
// may run, held to A129's table, and only the owner's release lets one deploy.
func (p RepoPolicy) OnlyReleases(normalized string) bool {
	return MatchPolicy(normalized, ExpandPolicy(p.ReleaseRefs))
}

// admitted are the patterns of every ref that may run at all without an
// approval, for the two gates that ask only that (4 and 8).
func (p RepoPolicy) admitted() []string {
	return append(ExpandPolicy(p.AllowedRefs), ExpandPolicy(p.ReleaseRefs)...)
}

// ValidateReleaseRefs checks a release_refs list. Only branches and tags can
// be in it: a pull request's refs have rules of their own (A85), which a
// second set would only make harder to follow.
func ValidateReleaseRefs(patterns []string) error {
	for _, p := range patterns {
		if p == "" {
			return fmt.Errorf("release_refs contains an empty pattern")
		}
		if !validGlob(p) {
			return fmt.Errorf("release_refs pattern %q is not a valid glob", p)
		}
		if strings.HasPrefix(p, refsPrefix) && !strings.HasPrefix(p, headsPrefix) && !strings.HasPrefix(p, tagsPrefix) {
			return fmt.Errorf("release_refs pattern %q is not of a branch or a tag; "+
				"a pull request's jobs are held by a rule of their own (A85)", p)
		}
	}
	return nil
}

// ReleaseRefsOver are the plain names in allowed_refs that a release_refs
// pattern takes in, which is hardly ever meant: main would be held too, and
// its deploys would stop.
func ReleaseRefsOver(allowed, release []string) []string {
	p := RepoPolicy{ReleaseRefs: release}
	var out []string
	for i, ref := range ExpandPolicy(allowed) {
		if !strings.ContainsAny(ref, "*?[") && p.OnlyReleases(ref) {
			out = append(out, allowed[i])
		}
	}
	return out
}
