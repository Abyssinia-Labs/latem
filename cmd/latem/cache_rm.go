package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/rmtree"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
	"github.com/Abyssinia-Labs/latem/internal/source"
)

func newCacheRmCommand() *cobra.Command {
	var (
		runner string
		old    bool
	)
	cmd := &cobra.Command{
		Use:   "rm <name> | --old",
		Short: "Delete one cache, or every one no job mounts any more",
		Long: `Delete one cache.

Deleting a cache is safe for correctness and expensive for time: the next run
that declares it starts cold. Reach for it when a cache is corrupt — a
half-written Gradle metadata file, a node_modules from a different
architecture — and not to reclaim disk, which is ` + "`latem cache prune`" + `.

A cache name can exist on more than one runner. Pass --runner when it does. On
one runner, it can exist for branches and tags, for each repository's pull
requests and for its changes runs: all of them are deleted.

It takes the cache's lock exclusively first, so it waits — up to ten
minutes — for every run using the cache to finish, including each of several
runs sharing one (RUNNER_SPEC A117). No run can mount the cache while it is
being deleted.

--old deletes what a latem before A130 shared between every job on a runner:
its package caches, tool caches and warm workspaces. No job uses them any more,
and latem never deletes them only for being old, so this is how to get their
disk space back.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if !old {
				return exactArgs(1)(cmd, args)
			}
			if len(args) > 0 || runner != "" {
				return usageErrorf("--old deletes every cache no job mounts any more, and takes no name and no --runner")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if old {
				return removeOldCaches(cmd.Context(), cmd.OutOrStdout())
			}
			return removeCache(cmd.Context(), cmd.OutOrStdout(), args[0], runner)
		},
	}
	cmd.Flags().StringVar(&runner, "runner", "", "the runner whose copy of the cache to delete")
	cmd.Flags().BoolVar(&old, "old", false, "delete what an earlier latem kept and no job uses any more")
	return cmd
}

func removeCache(ctx context.Context, out io.Writer, name, runner string) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	mgr, closeFn, err := openCacheManager()
	if err != nil {
		return err
	}
	defer closeFn()

	infos, err := mgr.List(ctx)
	if err != nil {
		return err
	}
	var matches []cache.Info
	var runners []string
	for _, in := range infos {
		if in.Name == name && !in.ToolCache && (runner == "" || in.Runner == runner) {
			matches = append(matches, in)
			if !slices.Contains(runners, in.Runner) {
				runners = append(runners, in.Runner)
			}
		}
	}
	switch {
	case len(matches) == 0:
		if runner != "" {
			return fmt.Errorf("no cache named %q on runner %q — `latem cache ls` lists what is there", name, runner)
		}
		return fmt.Errorf("no cache named %q — `latem cache ls` lists what is there", name)
	case len(runners) > 1:
		return usageErrorf("cache %q exists on %s; name one with --runner", name, strings.Join(runners, ", "))
	}

	r, ok := cfg.Runner(runners[0])
	if !ok {
		return fmt.Errorf("cache %q belongs to runner %q, which is no longer in config.toml", name, runners[0])
	}
	if r.Executor == config.ExecutorDocker {
		// openCacheManager carries on without a daemon it cannot reach, so
		// that `cache ls` still shows the directories. Here the daemon is the
		// whole job, and its own error says more than "no docker client".
		_, closeAPI, err := openDockerCacheAPI(cfg.Docker.Host)
		if err != nil {
			return err
		}
		closeAPI()
	}

	printf(out, "waiting for runs using %s to finish…\n", name)
	for _, in := range matches {
		if err := mgr.Remove(ctx, in.Place(), in.Name); err != nil {
			return err
		}
		printf(out, "removed %s, shared by %s (%s)\n", in.Source, in.Group, formatBytes(in.SizeBytes))
	}
	return nil
}

// removeOldCaches deletes what a latem before A130 kept for every job on a
// runner. One that cannot be deleted does not stop the rest.
func removeOldCaches(ctx context.Context, out io.Writer) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	mgr, closeFn, err := openCacheManager()
	if err != nil {
		return err
	}
	defer closeFn()

	var (
		errs  []error
		count int
		total int64
	)
	gone := func(what string, size int64) {
		count++
		total += max(size, 0)
		printf(out, "removed %s (%s)\n", what, formatBytes(size))
	}

	if slices.ContainsFunc(cfg.Runners, func(r *config.Runner) bool { return r.Executor == config.ExecutorDocker }) {
		// Without this, a daemon that is not running would read as "nothing
		// old here".
		_, closeAPI, err := openDockerCacheAPI(cfg.Docker.Host)
		if err != nil {
			errs = append(errs, err)
		} else {
			closeAPI()
		}
	}
	old, err := mgr.Unused(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, in := range old {
		if err := mgr.RemoveUnused(ctx, in); err != nil {
			errs = append(errs, err)
			continue
		}
		gone(in.Source, in.SizeBytes)
	}

	// The tool caches of runners on the host: one directory per runner, beside
	// the ones in use, whose names start with a dot.
	entries, err := os.ReadDir(cfg.Paths.ToolCache)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(cfg.Paths.ToolCache, e.Name())
		size := dirBytes(dir)
		if err := rmtree.Remove(dir); err != nil {
			errs = append(errs, err)
			continue
		}
		gone(dir, size)
	}

	if _, statErr := os.Stat(cfg.Paths.Warm); statErr == nil {
		sizes := map[string]int64{}
		if kept, err := listWarmWorkspaces(); err == nil {
			for _, w := range oldWarm(kept) {
				sizes[w.Path] = dirBytes(w.Path)
			}
		}
		warm, err := source.New(source.Config{MirrorDir: cfg.Paths.Mirrors, WorkDir: cfg.Paths.Work, WarmDir: cfg.Paths.Warm})
		if err == nil {
			var removed []source.WarmInfo
			removed, err = warm.RemoveUnusedWarm()
			for _, w := range removed {
				gone(w.Path, sizes[w.Path])
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
	}

	switch {
	case count > 0:
		printf(out, "\n%d removed, %s\n", count, formatBytes(total))
	case len(errs) == 0:
		printf(out, "nothing old here\n")
	}
	return errors.Join(errs...)
}

// oldWarm are the warm workspaces of an earlier latem's.
func oldWarm(warm []source.WarmInfo) []source.WarmInfo {
	return slices.DeleteFunc(slices.Clone(warm), func(w source.WarmInfo) bool { return w.For != sharing.Unused })
}

// printOld says how to delete what no job uses any more, when there is any.
func printOld(out io.Writer, caches int, warm []source.WarmInfo) {
	if n := caches + len(oldWarm(warm)); n > 0 {
		printf(out, "\nkept by an earlier latem and used by no job any more: %d. `latem cache rm --old` deletes them\n", n)
	}
}
