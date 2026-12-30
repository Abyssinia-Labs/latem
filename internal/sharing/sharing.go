// Package sharing says which jobs share what a job leaves on the machine: its
// package caches, its tool cache and its warm workspace (A130).
//
// Everything that outlives a run and is mounted by a later one is named here,
// so that a volume, a directory and a lock can only be shared by jobs that
// belong together. A pull request's jobs have their own, a branch's and a tag's
// have theirs.
package sharing

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Kind is one sort of job that shares with its own sort only.
type Kind string

const (
	// Unused is what an earlier latem made, when every job on a runner shared
	// with every other. It is listed and removed, and no job mounts it.
	Unused Kind = ""
	// Branches is a branch's or a tag's jobs, of every repository on the
	// runner.
	Branches Kind = "branches"
	// Pulls is one repository's pull requests.
	Pulls Kind = "pulls"
	// Changes is one repository's runs from changed files that are on no ref
	// (A91): an agent wrote them, or may have.
	Changes Kind = "changes"
)

// Kinds are the ones a job can be of.
var Kinds = []Kind{Branches, Pulls, Changes}

// The first part of the names of Docker volumes.
const (
	CacheVolume     = "latem-cache"
	ToolCacheVolume = "latem-toolcache"
)

// Group is the jobs that share. The zero value is [Unused].
type Group struct {
	Kind Kind
	// Repo is the repository's key, for every kind but [Branches].
	Repo string
}

// ForBranches, ForPulls and ForChanges are the groups a job can be in.
func ForBranches() Group           { return Group{Kind: Branches} }
func ForPulls(repo string) Group   { return Group{Kind: Pulls, Repo: repo} }
func ForChanges(repo string) Group { return Group{Kind: Changes, Repo: repo} }

// namePattern is a repository key's (config.nameKeyPattern): the key becomes
// part of a path and of a volume's name.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Validate refuses a group nothing may be mounted for. [Unused] is one, so a
// caller that forgot to say whose job it is gets an error and no cache.
func (g Group) Validate() error {
	switch g.Kind {
	case Branches:
		if g.Repo != "" {
			return fmt.Errorf("sharing: branches share across repositories, and %q was named", g.Repo)
		}
		return nil
	case Pulls, Changes:
		if !namePattern.MatchString(g.Repo) || strings.Contains(g.Repo, "..") {
			return fmt.Errorf("sharing: repository %q must match %s", g.Repo, namePattern)
		}
		return nil
	}
	return fmt.Errorf("sharing: %q is no kind of job that shares", g.Kind)
}

// Dir is the directory of a kind, under whatever holds the things shared. It
// starts with a dot, which no runner, repository or cache name can.
func (k Kind) Dir() string {
	if k == Unused {
		return ""
	}
	return "." + string(k)
}

// Dir is the group's directory for one runner: `<runner>` for [Unused],
// `.branches/<runner>`, `.pulls/<runner>/<repo>` and `.changes/<runner>/<repo>`.
func (g Group) Dir(runner string) string {
	return filepath.Join(g.Kind.Dir(), runner, g.Repo)
}

// Volume names a Docker volume: `<what>.<kind>-<runner>[-<repo>][-<name>]`.
//
// The dot is what keeps the kinds apart, and apart from the volumes of
// [Unused], which have a hyphen there. A pull request chooses its caches'
// names, so with a repository in it the name ends in a digest of its parts:
// repository a's cache b-c and repository a-b's cache c are two volumes.
func (g Group) Volume(what, runner, name string) string {
	parts := []string{runner}
	for _, p := range []string{g.Repo, name} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	joined := strings.Join(parts, "-")
	if g.Kind == Unused {
		return what + "-" + joined
	}
	vol := what + "." + string(g.Kind) + "-" + joined
	if g.Repo != "" {
		sum := sha256.Sum256([]byte(runner + "/" + g.Repo + "/" + name))
		vol += "-" + hex.EncodeToString(sum[:4])
	}
	return vol
}

// String says whose jobs they are, for a log or a table.
func (g Group) String() string {
	switch g.Kind {
	case Branches:
		return "branches and tags"
	case Pulls:
		return "pull requests of " + g.Repo
	case Changes:
		return "changes runs of " + g.Repo
	}
	return "no job"
}
