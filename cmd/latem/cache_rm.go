package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/cache"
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
requests and for its changes runs: all of them are deleted. A cache that is a
folder is emptied, and the folder stays: ~/.gradle or the like in your home may be
a link to it.

It takes the cache's lock exclusively first, so it waits — up to ten
minutes — for every run using the cache to finish, including each of several
runs sharing one (RUNNER_SPEC A117). No run can mount the cache while it is
being deleted.

--old deletes what no job can use any more. That is what a latem before A130
shared between every job on a docker runner: its package caches, tool caches and
warm workspaces. Updating latem deletes none of them, so this is how to get their
disk space back. It is also the warm workspaces of a runner that config.toml no
longer has. What a native runner keeps is in use and stays, and so does anything a
run holds.

It never deletes a cache that is a folder, whosever it was, because your own tools
may use it through a link in your home. Name such a cache to empty it, with
whatever they keep there.

Without a docker runner it still asks the machine's Docker engine for old volumes,
and says so when none answers.`,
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
	mgr, closeFn, unseen, err := openCacheInventory(ctx, cfg)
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
		where, but := "", ""
		if runner != "" {
			where = fmt.Sprintf(" on runner %q", runner)
		}
		if unseen != "" {
			but = "; Docker volumes were not looked at: " + unseen // it may be there
		}
		return fmt.Errorf("no cache named %q%s — `latem cache ls` lists what is there%s", name, where, but)
	case len(runners) > 1:
		return usageErrorf("cache %q exists on %s; name one with --runner", name, strings.Join(runners, ", "))
	}

	printf(out, "waiting for runs using %s to finish…\n", name)
	for _, in := range matches {
		if err := mgr.Remove(ctx, in); err != nil {
			return err
		}
		did := "emptied"
		if in.IsVolume() {
			did = "removed"
		}
		printf(out, "%s %s, shared by %s (%s)\n", did, in.Source, cacheUsers(cfg, in), formatBytes(in.SizeBytes))
	}
	return nil
}

// removeOldCaches deletes what no job can use any more (A130), but no cache that
// is a folder: a native job left a link to it in somebody's home, and their own
// tools go on using it. One that cannot be deleted does not stop the rest.
func removeOldCaches(ctx context.Context, out io.Writer) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	mgr, closeFn, unseen, err := openCacheInventory(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeFn()

	var (
		errs        []error
		count, left int
		folders     int
		total       int64
	)
	gone := func(what string, size int64) {
		count++
		total += max(size, 0)
		printf(out, "removed %s (%s)\n", what, formatBytes(size))
	}

	if unseen != "" && hasDockerRunner(cfg) {
		errs = append(errs, errors.New("this machine has a docker runner, and its volumes could not be listed"))
	}
	old, err := mgr.Unused(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, in := range old {
		if !in.IsVolume() {
			folders++
			continue
		}
		if err := mgr.Remove(ctx, in); err != nil {
			errs = append(errs, err)
			continue
		}
		gone(in.Source, in.SizeBytes)
	}

	if _, statErr := os.Stat(cfg.Paths.Warm); !errors.Is(statErr, os.ErrNotExist) {
		sizes := map[string]int64{}
		warm, err := source.New(source.Config{MirrorDir: cfg.Paths.Mirrors, WorkDir: cfg.Paths.Work, WarmDir: cfg.Paths.Warm})
		if err == nil {
			var removed []source.WarmInfo
			removed, err = warm.RemoveWarm(func(w source.WarmInfo) bool {
				_, unused := warmUsers(cfg, w)
				if unused {
					sizes[w.Path] = dirBytes(w.Path)
				}
				return unused
			})
			for _, w := range removed {
				gone(w.Path, sizes[w.Path])
				delete(sizes, w.Path)
			}
		}
		if err != nil {
			errs = append(errs, err)
		} else {
			for path := range sizes {
				left++
				printf(out, "left %s: a run holds it, or it could not be locked\n", path)
			}
		}
	}

	switch {
	case count > 0:
		printf(out, "\n%d removed, %s\n", count, formatBytes(total))
	case len(errs) > 0 || left+folders > 0: // said already, or below
	case unseen == "":
		printf(out, "nothing old here\n")
	default:
		printf(out, "nothing old among the files here\n")
	}
	printOldFolders(out, folders)
	printUnseen(out, unseen)
	return errors.Join(errs...)
}

// printOld says how to delete what no job uses any more, when there is any.
func printOld(out io.Writer, n int) {
	if n > 0 {
		printf(out, "\nused by no job any more: %d. `latem cache rm --old` deletes them\n", n)
	}
}

// printOldFolders says what to do about folders no job uses, which --old leaves.
func printOldFolders(out io.Writer, n int) {
	if n > 0 {
		printf(out, "\nfolders under caches/ that no job uses any more: %d. `latem cache rm --old` leaves them, because\n"+
			"~/.gradle or the like in your home may still be a link to one. `latem cache rm <name> --runner <runner>`\n"+
			"empties one, with whatever your own tools keep in it\n", n)
	}
}
