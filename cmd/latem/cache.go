package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/dockerhost"
	"github.com/Abyssinia-Labs/latem/internal/source"
)

func newCacheCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cache",
		Short: "Inspect and reclaim build caches",
		Long: `Inspect and reclaim build caches.

Caches here are mounted, not archived. Hosted CI needs save and restore
because its machines are ephemeral; yours are not. There is no tarball, no
upload, no size ceiling, and no cache step in the job (RUNNER_SPEC §14) —
a cache is a Docker named volume or a host directory that is still there when
the next run starts.

Caches are scoped per runner, never shared between runners, because two runs
writing one ~/.gradle corrupt each other in ways that surface as intermittent
build failures nobody attributes to caching (§14.3).

On one docker runner, the jobs of branches and tags share theirs. A repository's
pull requests have caches of their own, and so do its runs from changed files.
On a native runner every job shares one set, a pull request's too once it is
approved: such a job can reach all that the agent's user can (RUNNER_SPEC A130).`,
		Args: noArgs,
		RunE: func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cmd.AddCommand(newCacheLsCommand(), newCachePruneCommand(), newCacheRmCommand())
	return cmd
}

func newCacheLsCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List caches and their sizes",
		Long: `List caches and their sizes.

  NAME    RUNNER    SHARED BY    SIZE    LAST USED    SOURCE

SHARED BY is whose jobs use it. "no job" is a cache that none can use any more:
an earlier latem made it for every job on a docker runner, or its runner is not
in config.toml now. ` + "`latem cache rm --old`" + ` deletes them, except folders:
~/.gradle or the like in your home may still be a link to one, and your own tools
use it then.

Docker volumes are listed on a machine without a docker runner too, when its
engine answers. When it doesn't, the listing says that they were not looked at.

SIZE reads "unknown" for a volume whose driver cannot report one. That is not
zero: "unknown" and "empty" lead to opposite eviction decisions, and printing
0 B for a 20 GB volume would make a prune look like it had nothing to do.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			mgr, closeFn, unseen, err := openCacheInventory(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer closeFn()

			infos, err := mgr.List(cmd.Context())
			if err != nil {
				return err
			}
			warm, err := listWarmWorkspaces()
			if err != nil {
				return err
			}
			old := 0
			for _, w := range warm {
				if _, unused := warmUsers(cfg, w); unused {
					old++
				}
			}
			folders := 0
			if len(infos) == 0 {
				if unseen == "" {
					printf(cmd.OutOrStdout(), "no caches yet — they appear the first time a job declares one\n")
				} else {
					printf(cmd.OutOrStdout(), "no caches among the files here — they appear the first time a job declares one\n")
				}
				printWarmWorkspaces(cmd.OutOrStdout(), cfg, warm)
				printOld(cmd.OutOrStdout(), old)
				printUnseen(cmd.OutOrStdout(), unseen)
				return nil
			}
			sort.Slice(infos, func(i, j int) bool {
				if infos[i].Runner != infos[j].Runner {
					return infos[i].Runner < infos[j].Runner
				}
				if infos[i].Name != infos[j].Name {
					return infos[i].Name < infos[j].Name
				}
				return infos[i].Source < infos[j].Source
			})

			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			printf(w, "NAME\tRUNNER\tSHARED BY\tSIZE\tLAST USED\tSOURCE\n")
			var total int64
			for _, in := range infos {
				shared := cacheUsers(cfg, in)
				if in.Unused() && in.IsVolume() {
					old++
				} else if in.Unused() {
					folders++
				}
				if in.SizeBytes > 0 {
					total += in.SizeBytes
				}
				if in.ToolCache {
					printf(w, "(tool cache)\t-\t%s\t%s\t-\t%s\n", shared, formatBytes(in.SizeBytes), in.Source)
					continue
				}
				printf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
					in.Name, in.Runner, shared, formatBytes(in.SizeBytes), formatAge(in.LastUsedAt), in.Source)
			}
			// Flushed before the summary, and the summary written to the
			// underlying writer rather than through the tabwriter. Sent
			// through it, a separator row of empty cells is padded to the
			// table's full width — a line of trailing spaces — and the
			// summary's own empty cells are padded to sit under columns it
			// has no values for.
			if err := w.Flush(); err != nil {
				return err
			}
			printf(cmd.OutOrStdout(), "\n%s, %s\n", countCaches(len(infos)), formatBytes(total))
			printWarmWorkspaces(cmd.OutOrStdout(), cfg, warm)
			printOld(cmd.OutOrStdout(), old)
			printOldFolders(cmd.OutOrStdout(), folders)
			printUnseen(cmd.OutOrStdout(), unseen)
			return nil
		},
	}
}

// listWarmWorkspaces reads the workspaces jobs keep between runs (A90), from
// their own directory, through a manager that writes nothing.
func listWarmWorkspaces() ([]source.WarmInfo, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	reader, err := source.NewReader(source.Config{MirrorDir: cfg.Paths.Mirrors, WarmDir: cfg.Paths.Warm})
	if err != nil {
		// No git on this PATH is doctor's to report; the caches above are
		// still worth showing.
		return nil, nil
	}
	return reader.ListWarm()
}

// printWarmWorkspaces lists warm workspaces under the caches, when there are
// any: they are the other thing on this machine that makes a build fast and
// costs disk.
func printWarmWorkspaces(out io.Writer, cfg *config.Config, warm []source.WarmInfo) {
	if len(warm) == 0 {
		return
	}
	printf(out, "\nwarm workspaces — kept by jobs that say `workspace: warm`\n")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	printf(w, "REPO\tJOB\tRUNNER\tSHARED BY\tSIZE\tLAST USED\tCOMMIT\n")
	var total int64
	for _, in := range warm {
		size := dirBytes(in.Path)
		total += size
		used := formatAge(in.UsedAt)
		if in.InUse {
			used = "in use"
		}
		users, _ := warmUsers(cfg, in)
		printf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%.12s\n", in.Repo, in.Job, in.Runner,
			users, formatBytes(size), used, in.SHA)
	}
	_ = w.Flush()
	printf(out, "\n%d warm, %s\n", len(warm), formatBytes(total))
}

// dirBytes is the apparent size of everything under path. A file that
// vanishes mid-walk, which a running build makes normal, is skipped.
func dirBytes(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// countCaches renders the cache count with a noun that agrees with it. The
// summary used to read "1 caches".
func countCaches(n int) string {
	if n == 1 {
		return "1 cache"
	}
	return fmt.Sprintf("%d caches", n)
}

func newCachePruneCommand() *cobra.Command {
	var (
		aggressive bool
		maxSizeGB  float64
		maxAgeH    int
		warmAgeH   int
	)
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Reclaim disk from caches, workspaces, mirrors, and leaked VMs",
		Long: `Reclaim disk per RUNNER_SPEC §14.4:

  - Docker build layers untouched for a week
  - cache volumes over their ceiling, evicted by access time down to 80%
  - workspaces under work/ older than a day with no live run
  - warm workspaces no run has used for agent.warm_retention (7 days unless
    set), or every one not in use with --aggressive; the next run of that job
    starts cold (A90)
  - git gc on each mirror, skipping any a live run is reading
  - Tart VMs named latem-run-* with no live run — a leaked one carrying an
    Xcode image costs about 90 GB, which is the fastest way to fill a Mac

Mirrors untouched for 90 days are reported by ` + "`latem doctor`" + ` and never
deleted here: a mirror may be the only local copy of a repository whose origin
has since been renamed, made private, or deleted.

Every sweep runs even if an earlier one failed. Abandoning the four sweeps that
would have freed 60 GB because tart is not installed leaves the machine exactly
as full as it was.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mgr, closeFn, err := openCacheManager()
			if err != nil {
				return err
			}
			defer closeFn()

			opts := cache.PruneOptions{
				Aggressive:      aggressive,
				MaxVolumeBytes:  cache.DefaultMaxVolumeBytes,
				WorkspaceMaxAge: cache.DefaultWorkspaceMaxAge,
			}
			if maxSizeGB > 0 {
				opts.MaxVolumeBytes = int64(maxSizeGB * float64(1<<30))
			}
			if maxAgeH > 0 {
				opts.WorkspaceMaxAge = time.Duration(maxAgeH) * time.Hour
			}

			rep, pruneErr := mgr.Prune(cmd.Context(), opts)
			printPruneReport(cmd.OutOrStdout(), rep)
			warmErr := pruneWarmWorkspaces(cmd.OutOrStdout(), aggressive, warmAgeH)
			// The report is printed before the error is returned. A prune that
			// freed 40 GB and then failed its last sweep has still freed
			// 40 GB, and an operator needs to know which.
			return errors.Join(pruneErr, warmErr)
		},
	}
	cmd.Flags().BoolVar(&aggressive, "aggressive", false,
		"evict caches that would otherwise be kept — what the agent does below a runner's min_free_gb")
	cmd.Flags().Float64Var(&maxSizeGB, "max-size-gb", 0, "per-cache ceiling in GB (default 25)")
	cmd.Flags().IntVar(&maxAgeH, "workspace-max-age-hours", 0, "delete workspaces older than this (default 24)")
	cmd.Flags().IntVar(&warmAgeH, "warm-max-age-hours", 0,
		"delete warm workspaces unused for longer than this (default agent.warm_retention)")
	return cmd
}

// pruneWarmWorkspaces removes the warm workspaces nobody has used for long
// enough (A90), and prints which. One a run in the agent is building in is
// held by a lock this process cannot take, and is left.
func pruneWarmWorkspaces(out io.Writer, aggressive bool, maxAgeHours int) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(cfg.Paths.Warm); statErr != nil {
		return nil // no job here has ever kept one
	}
	mgr, err := source.New(source.Config{MirrorDir: cfg.Paths.Mirrors, WorkDir: cfg.Paths.Work, WarmDir: cfg.Paths.Warm})
	if err != nil {
		return err
	}
	retention := cfg.Agent.WarmRetention.Duration()
	if maxAgeHours > 0 {
		retention = time.Duration(maxAgeHours) * time.Hour
	}
	cutoff := time.Now().Add(-retention)
	if aggressive {
		cutoff = time.Time{}
	}
	gone, err := mgr.PruneWarm(cutoff)
	if len(gone) > 0 {
		printf(out, "\nwarm workspaces removed (%d)\n", len(gone))
		for _, w := range gone {
			printf(out, "  %s %s on %s, last used %s\n", w.Repo, w.Job, w.Runner, formatAge(w.UsedAt))
		}
	}
	return err
}

func printPruneReport(w io.Writer, rep cache.Report) {
	printf(w, "reclaimed %s\n", formatBytes(rep.BytesReclaimed))
	section := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		printf(w, "\n%s (%d)\n", title, len(items))
		for _, it := range items {
			printf(w, "  %s\n", it)
		}
	}
	section("cache volumes evicted", rep.VolumesEvicted)
	section("workspaces removed", rep.WorkspacesGone)
	section("tart VMs reaped", rep.VMsReaped)
	section("mirrors collected", rep.MirrorsCollected)
}

// openCacheManager builds a cache manager from the agent's config.
//
// The Docker half is optional: a machine with only tart and native runners has
// no daemon and should still be able to list and prune its host-directory
// caches. A nil DockerAPI makes the volume-backed operations fail rather than
// silently substituting a directory no container will ever see.
func openCacheManager() (*cache.Local, func(), error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, nil, err
	}
	if !hasDockerRunner(cfg) {
		return newCacheManager(cfg, nil, func() {})
	}
	// A daemon that is not reachable is doctor's problem to report, not a
	// reason `latem cache prune` should refuse the host directories it can see.
	api, closeAPI, err := openDockerCacheAPI(cfg.Docker.Host)
	if err != nil {
		return newCacheManager(cfg, nil, func() {})
	}
	return newCacheManager(cfg, api, closeAPI)
}

func hasDockerRunner(cfg *config.Config) bool {
	return slices.ContainsFunc(cfg.Runners, func(r *config.Runner) bool { return r.Executor == config.ExecutorDocker })
}

func newCacheManager(cfg *config.Config, api cache.DockerAPI, closeFn func()) (*cache.Local, func(), error) {
	runners := make(map[string]cache.RunnerConfig, len(cfg.Runners))
	for _, r := range cfg.Runners {
		runners[r.Name] = cache.RunnerConfig{Executor: string(r.Executor), MinFreeGB: r.MinFreeGB()}
	}
	mgr, err := cache.New(cache.Options{Root: cfg.Paths.Dir, Runners: runners, Docker: api})
	if err != nil {
		closeFn()
		return nil, nil, err
	}
	return mgr, closeFn, nil
}

func openDockerCacheAPI(host string) (cache.DockerAPI, func(), error) {
	cli, err := dockerhost.NewClient(host)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to the Docker daemon: %w", err)
	}
	return cache.NewDockerAPI(cli), func() { _ = cli.Close() }, nil
}

// formatBytes renders a size for a terminal.
//
// -1 is "unknown" rather than zero, because that is what a non-local volume
// driver reports and the two lead to opposite decisions.
func formatBytes(n int64) string {
	if n < 0 {
		return "unknown"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

func formatAge(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
