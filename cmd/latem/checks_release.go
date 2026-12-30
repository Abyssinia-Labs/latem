package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
)

// checkReleases says, for each repository with release_refs or
// release_environments, which they are, whose signature lets one deploy, and
// what is missing before any can (A129, A132). Nothing for a machine that has
// neither.
//
// Missing is a warning: the branches still build, and every deploy of one is
// held or refused, which is the safe side of not being set up.
func (d *doctor) checkReleases(ctx context.Context) []check {
	if d.cfg == nil {
		return nil
	}
	var out []check
	for _, k := range releaseRepos(d.cfg) {
		out = append(out, checkReleaseRefs(d.cfg, k))
	}
	for _, k := range lockedRepos(d.cfg) {
		out = append(out, checkReleaseEnvironments(ctx, d.cfg, k))
	}
	return out
}

// checkReleaseEnvironments says which environments of a repository need a
// release, and what an earlier job may have left that still counts against
// them.
func checkReleaseEnvironments(ctx context.Context, cfg *config.Config, key string) check {
	slug, _ := cfg.Repos[key].GitHubRepository()
	c := pass("repo."+key+".release_environments", "release environments / "+slug, releaseEnvironmentsLine(cfg, slug))
	c = withMissing(c, cfg, key)

	db, closeDB, err := cleanupsDB(ctx, cfg)
	if err != nil {
		c.Level = levelWarn
		return c.withNotes(fmt.Sprintf("whether earlier jobs left something running could not be read: %v", err))
	}
	defer closeDB()
	if db == nil {
		return c
	}
	open, err := cleanupsOf(ctx, db, cfg, slug)
	switch {
	case err != nil:
		c.Level = levelWarn
		c = c.withNotes(fmt.Sprintf("whether earlier jobs left something running could not be read: %v", err))
	case len(open) > 0:
		c.Level = levelWarn
		var b strings.Builder
		printCleanups(&b, open)
		c = c.withNotes(strings.TrimSpace(b.String())).
			withManual("the agent looks again every minute. If a runner can't answer any more, look yourself, and then: " +
				"latem repo release-environments " + slug + " --close")
	}
	return c
}

func releaseEnvironmentsLine(cfg *config.Config, slug string) string {
	return signedBy(cfg, strings.Join(cfg.ReleaseEnvironmentsOf(slug), ", "))
}

// withMissing adds what a repository still needs before a release can run.
func withMissing(c check, cfg *config.Config, key string) check {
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

func checkReleaseRefs(cfg *config.Config, key string) check {
	repo := cfg.Repos[key]
	c := pass("repo."+key+".release_refs", "release refs / "+key, releaseLine(cfg, key))

	if over := registry.ReleaseRefsOver(repo.AllowedRefs, repo.ReleaseRefs); len(over) > 0 {
		c.Level = levelWarn
		c = c.withNotes(fmt.Sprintf("release_refs takes in %s, which allowed_refs names. release_refs wins, so its jobs are held "+
			"like a fix's branch, and none deploys until you sign it.", strings.Join(over, ", "))).
			withManual("make the patterns match an agent's branches alone: latem repo release-refs " + key + " '<pattern>'")
	}
	return withMissing(c, cfg, key)
}

// releaseLine is a repository's release_refs and the key that lets one deploy.
func releaseLine(cfg *config.Config, key string) string {
	return signedBy(cfg, strings.Join(cfg.Repos[key].ReleaseRefs, ", "))
}

func signedBy(cfg *config.Config, line string) string {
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
	for _, k := range lockedRepos(cfg) {
		slug, _ := cfg.Repos[k].GitHubRepository()
		printf(out, "  %s: release environments %s\n", slug, releaseEnvironmentsLine(cfg, slug))
		for _, m := range releaseMissing(cfg, k) {
			printf(out, "    no release can run yet: %s. %s\n", m.what, m.fix)
		}
	}
}
