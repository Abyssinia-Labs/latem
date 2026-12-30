package main

import (
	"bufio"
	"errors"
	"fmt"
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
of it runs on an isolated runner when it asks for nothing. One that wants a
secret, an environment, a token that can write or a native runner is held for
` + "`latem approve`" + `, as a pull request's is, unless it comes with a release: that
exact job, signed with the passkey ` + "`latem release-key set`" + ` pinned.

A ref here is never trusted the way one in allowed_refs is, also when it is in
both. The patterns replace the ones there were. --off takes them all away.

Both ask first, --off too: a branch that allowed_refs also matches would be
trusted again.

Exit codes:
  0  written
  1  not written: the answer was no, or a pattern takes in a branch such as
     main that allowed_refs names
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
	if slices.Equal(repo.ReleaseRefs, patterns) {
		printf(w, "repos.%s has that already; nothing was changed\n", key)
		return nil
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
		printf(out, "  release_refs, new  %s\n\nJobs of these branches will run here without asking, on an isolated runner and\n"+
			"with no secret. To deploy one, you sign that job.\n", strings.Join(patterns, ", "))
	}
	if len(repo.ReleaseRefs) > 0 {
		printf(out, "\nA branch that is no longer in release_refs and that allowed_refs matches is trusted\n"+
			"like main: every secret, and the native runner.\n")
	}
	if err := discardTypeAhead(in); err != nil {
		return fmt.Errorf("clearing what was typed ahead: %w", err)
	}
	p := &prompter{in: bufio.NewReader(in), out: out}
	yes, err := p.confirm("\nWrite this to config.toml?", false)
	if err != nil {
		return err
	}
	if !yes {
		return errors.New("nothing was written: the answer was no")
	}

	paths := config.DerivePaths(configDir())
	table := []string{"repos", key}
	warning, err := editConfig(paths, func(body string) (string, error) {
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
	announceConfigChange(w, paths)

	if cfg, err = loadConfig(); err != nil {
		return err
	}
	for _, m := range releaseMissing(cfg, key) {
		printf(w, "no release can run yet: %s\n  %s\n", m.what, m.fix)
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

// releaseMissing says what a repository with release_refs still needs before a
// release can run. Nothing for a repository without.
func releaseMissing(cfg *config.Config, key string) []missingForRelease {
	repo := cfg.Repos[key]
	if repo == nil || len(repo.ReleaseRefs) == 0 {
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
	if !slices.ContainsFunc(cfg.Runners, func(r *config.Runner) bool { return r.Executor != config.ExecutorNative }) {
		out = append(out, missingForRelease{"no runner here isolates a job", "add a docker or a tart [[runner]] to config.toml", false})
	}
	return out
}
