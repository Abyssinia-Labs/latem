package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
)

// The refs that only a release may deploy (A129): [repos.X] release_refs.

func newRepoReleaseRefsCommand() *cobra.Command {
	var off bool
	cmd := &cobra.Command{
		Use:   "release-refs <key|owner/name> <pattern>…",
		Short: "Say which branches may build here and deploy only what you signed",
		Long: `Say which branches may build here and deploy only what you signed (A129).

For a branch that an agent writes, such as a fix's: "*-incident-fix-*". A job
of it runs on a docker runner when it asks for nothing. One that wants a
secret, an environment, a token that can write or a native runner is held for
` + "`latem approve`" + `, as a pull request's is, unless it comes with a release: that
exact job, signed with the passkey ` + "`latem release-key set`" + ` pinned.

A ref here is never trusted the way one in allowed_refs is, also when it is in
both. The patterns replace the ones there were. --off takes them all away, the
line in config.toml too, which a latem from before A129 would not start with.

Both ask first, --off too: a branch that allowed_refs also matches would be
trusted again.

Exit codes:
  0  written
  1  not written: the answer was no, a pattern takes in a branch such as main
     that allowed_refs names, or without release_refs no ref could run. Or it
     is written, and the running agent did not take it. The message says which
  2  usage
  4  there is no terminal. A person has to do this`,
		Args: rangeArgs(1, 65),
		RunE: func(cmd *cobra.Command, args []string) error {
			patterns := args[1:]
			if off == (len(patterns) > 0) {
				return usageErrorf("give the patterns, or --off to take them all away")
			}
			return runRepoReleaseRefs(cmd, args[0], patterns)
		},
	}
	cmd.Flags().BoolVar(&off, "off", false, "take the repository's release_refs away")
	return cmd
}

// runRepoReleaseRefs writes a repository's release_refs. No patterns is --off.
func runRepoReleaseRefs(cmd *cobra.Command, arg string, patterns []string) error {
	if err := registry.ValidateReleaseRefs(patterns); err != nil {
		return usageErrorf("%v", err)
	}
	in, out, err := terminalOrExit(cmd, "changing release_refs", releaseRefsCommand(arg, patterns))
	if err != nil {
		return err
	}
	key, err := resolveRepoKey(arg)
	if err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	// The question is on the terminal, and what came of it on stderr, as
	// `latem approve` has it.
	w := cmd.ErrOrStderr()
	repo := cfg.Repos[key]
	paths := config.DerivePaths(configDir())
	// An empty list says nothing here, and an older latem does not start with
	// it, so --off takes its line out as well.
	if slices.Equal(repo.ReleaseRefs, patterns) && (len(patterns) > 0 || repo.ReleaseRefs == nil) {
		printf(w, "repos.%s has that already; nothing was changed\n", key)
		return applyReleaseRefs(w, paths)
	}
	if len(patterns) == 0 && len(repo.AllowedRefs) == 0 && !repo.RequireApprovalOtherwise {
		return fmt.Errorf("nothing was written: repos.%[1]s has release_refs alone, and without them none of its refs could "+
			"run, which latem does not start with. Say first, under %[2]s in %[3]s, what holds for its refs then. "+
			"For every job to wait for `latem approve`:\n  require_approval_otherwise = true\n"+
			"Or, for branches that you trust with every secret and the native runner, as main is, and so for none that an agent writes:\n"+
			"  allowed_refs = [\"main\"]\nThen type this again", key, tomlHeader("repos", key), paths.File)
	}
	if over := registry.ReleaseRefsOver(repo.AllowedRefs, patterns); len(over) > 0 {
		return fmt.Errorf("nothing was written: these patterns take in %s, which allowed_refs names, and its deploys would "+
			"stop until you sign each one. Give patterns that match an agent's branches alone", strings.Join(over, ", "))
	}

	printf(out, "repos.%s\n  allowed_refs       %s\n", key, strings.Join(repo.AllowedRefs, ", "))
	if len(repo.ReleaseRefs) > 0 {
		printf(out, "  release_refs, now  %s\n", strings.Join(repo.ReleaseRefs, ", "))
	}
	if len(patterns) > 0 {
		printf(out, "  release_refs, new  %s\n\nJobs of these branches will run here without asking, on a docker runner and\n"+
			"with no secret. To deploy one, you sign that job.\n", strings.Join(patterns, ", "))
	}
	if len(repo.ReleaseRefs) > 0 {
		printf(out, "\nA branch that is no longer in release_refs and that allowed_refs matches is trusted\n"+
			"like main: every secret, and the native runner.\n")
	}
	if err := confirmWrite(in, out); err != nil {
		return err
	}

	table := []string{"repos", key}
	warning, err := editConfigNow(paths, func(body string, now *config.Config) (string, error) {
		// The patterns replace the ones there are, and what was answered is
		// about the entry as it was shown.
		if cur := now.Repos[key]; cur == nil || cur.URL != repo.URL || cur.GitHub != repo.GitHub ||
			!slices.Equal(cur.AllowedRefs, repo.AllowedRefs) || !slices.Equal(cur.ReleaseRefs, repo.ReleaseRefs) ||
			cur.RequireApprovalOtherwise != repo.RequireApprovalOtherwise {
			return "", fmt.Errorf("nothing was written: repos.%s changed while this asked. Type this again", key)
		}
		if len(patterns) > 0 {
			return setTableKey(body, table, []string{"repos"}, "release_refs", tomlStringList(patterns))
		}
		next, found, err := removeTableKey(body, table, "release_refs")
		if err == nil && !found {
			err = fmt.Errorf("there is no release_refs line under [repos.%s] in %s to take out; edit the file by hand", key, paths.File)
		}
		return next, err
	})
	if err != nil {
		return err
	}
	if len(patterns) == 0 {
		printf(w, "repos.%s has no release_refs now\n", key)
	} else {
		printf(w, "wrote release_refs of repos.%s\n", key)
	}
	if warning != "" {
		printf(w, "%s\n", warning)
	}
	if cfg, err = loadConfig(); err != nil {
		return err
	}
	for _, m := range releaseMissing(cfg, key) {
		printf(w, "no release can run yet: %s\n  %s\n", m.what, m.fix)
	}
	return applyReleaseRefs(w, paths)
}

func applyReleaseRefs(w io.Writer, paths config.Paths) error {
	if err := applyConfigChange(w, paths); err != nil {
		return fmt.Errorf("%s is written, and this machine does not go by it yet: until it does, it goes by the release_refs it had.\n%w",
			paths.File, err)
	}
	return nil
}

func releaseRefsCommand(arg string, patterns []string) string {
	if len(patterns) == 0 {
		return "latem repo release-refs " + arg + " --off"
	}
	// Quoted, since a shell would read *-incident-fix-* as file names.
	return "latem repo release-refs " + arg + " '" + strings.Join(patterns, "' '") + "'"
}

// missingForRelease is one thing without which a repository's releases are all
// refused, and what to do about it.
type missingForRelease struct {
	what, fix string
	// command is whether fix can be typed as it is.
	command bool
}

// releaseMissing says what a repository with release_refs or
// release_environments still needs before a release can run. Nothing for a
// repository with neither.
func releaseMissing(cfg *config.Config, key string) []missingForRelease {
	repo := cfg.Repos[key]
	if repo == nil {
		return nil
	}
	if slug, _ := repo.GitHubRepository(); len(repo.ReleaseRefs) == 0 && len(cfg.ReleaseEnvironmentsOf(slug)) == 0 {
		return nil
	}
	var out []missingForRelease
	if cfg.ReleaseKey == (config.ReleaseKey{}) {
		out = append(out, missingForRelease{"no passkey is pinned", releaseKeySetCommand, true})
	}
	if _, ok := repo.GitHubRepository(); !ok {
		out = append(out, missingForRelease{"this machine does not know the repository's name on GitHub",
			`add github = "owner/name" under [repos.` + tomlKey(key) + "] in config.toml", false})
	}
	// Docker alone: a tart runner loads, and nothing runs on one yet (WS-13).
	if !slices.ContainsFunc(cfg.Runners, func(r *config.Runner) bool { return r.Executor == config.ExecutorDocker }) {
		out = append(out, missingForRelease{"no docker runner here, which is what isolates a job", "add a docker [[runner]] to config.toml", false})
	}
	return out
}
