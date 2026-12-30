package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
)

// checkReleases says, for each repository with release_refs, which they are,
// whose signature lets one deploy, and what is missing before any can (A129).
// Nothing for a machine that has none.
//
// Missing is a warning: the branches still build, and every deploy of one is
// held or refused, which is the safe side of not being set up.
func (d *doctor) checkReleases() []check {
	if d.cfg == nil {
		return nil
	}
	var out []check
	for _, k := range releaseRepos(d.cfg) {
		out = append(out, checkReleaseRefs(d.cfg, k))
	}
	return out
}

func checkReleaseRefs(cfg *config.Config, key string) check {
	repo := cfg.Repos[key]
	c := pass("repo."+key+".release_refs", "release refs / "+key, releaseLine(cfg, key))

	if over := registry.ReleaseRefsOver(repo.AllowedRefs, repo.ReleaseRefs); len(over) > 0 {
		c.Level = levelWarn
		c = c.withNotes(fmt.Sprintf("release_refs takes in %s, which allowed_refs names. release_refs wins, so its jobs are held "+
			"like a fix's branch, and none deploys until you sign it.", strings.Join(over, ", "))).
			withManual("make the patterns match an agent's branches alone: latem repo release-refs " + key + " '<pattern>'")
	}
	for _, m := range releaseMissing(cfg, key) {
		c.Level = levelWarn
		c.Detail += "; " + m.what
		if m.command {
			c.Fix = append(c.Fix, m.fix)
		} else {
			c = c.withManual(m.fix)
		}
	}
	return c
}

// releaseLine is a repository's release_refs and the key that lets one deploy.
func releaseLine(cfg *config.Config, key string) string {
	line := strings.Join(cfg.Repos[key].ReleaseRefs, ", ")
	if f := cfg.ReleaseKey.Fingerprint(); f != "" {
		line += " — signed by " + f
	}
	return line
}

// setupReleases says the same in setup, which never asks about any of it.
func setupReleases(out io.Writer, cfg *config.Config) {
	for _, k := range releaseRepos(cfg) {
		printf(out, "  %s: release refs %s\n", k, releaseLine(cfg, k))
		for _, m := range releaseMissing(cfg, k) {
			printf(out, "    no release can run yet: %s. %s\n", m.what, m.fix)
		}
	}
}
