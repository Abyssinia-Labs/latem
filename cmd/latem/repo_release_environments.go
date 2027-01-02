package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/logstream"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// The environments that no job deploys to without its owner's release (A132):
// [repos.X] release_environments.

// releaseEnvironmentsMean is what a person is told before one is listed, %s
// being what lists them on the screen.
const releaseEnvironmentsMean = "Every job that names %s will be refused here without your passkey: each push to main,\n" +
	"and `latem run` too. A released job runs on a docker runner, with the secrets stored for its\nenvironment alone.\n"

func newRepoReleaseEnvironmentsCommand() *cobra.Command {
	var off, closing bool
	cmd := &cobra.Command{
		Use:   "release-environments <key|owner/name> <environment>…",
		Short: "Say which environments only your passkey deploys to",
		Long: `Say which environments only your passkey deploys to (A132).

From then on this machine refuses every job of the repository that names one
of them, on any branch and whoever sent it, unless it comes with a release:
that exact job, signed with the passkey ` + "`latem release-key set`" + ` pinned. That is
so for each push to main, and for ` + "`latem run`" + `, ` + "`latem try`" + ` and ` + "`latem approve`" + ` too.
Without a pinned passkey, every such job is refused.

A released job runs on a docker runner and gets the secrets stored for its
environment, and no wider ones. A job that doesn't name the environment isn't
held by this. On a native runner it can read every secret store here.

The names are added to the ones there are. --off takes them away again. Both
ask first, and apply at once. The list holds for every entry in config.toml of
the same repository on GitHub, and an entry without a name there is asked for
one.

A job that has begun goes on. This command names the ones that still run, and
what an earlier job may have left running because its clean-up failed. This
machine looks for that again every minute. Where it can't, because the runner
is gone from config.toml, --close closes it once you have looked yourself.

Exit codes:
  0  written, or closed, or there was nothing to change
  1  nothing was written: the answer was no, or it says why. Or it is written,
     and the running agent did not take it. The message says which
  2  usage
  4  there is no terminal. A person has to do this`,
		Args: rangeArgs(1, 65),
		RunE: func(cmd *cobra.Command, args []string) error {
			names := args[1:]
			switch {
			case closing && (off || len(names) > 0):
				return usageErrorf("--close goes alone: it takes no environments, and no --off")
			case closing:
				return runCloseCleanups(cmd, args[0])
			case len(names) == 0:
				return usageErrorf("give the environments, as the workflow files write them")
			}
			return runRepoReleaseEnvironments(cmd, args[0], names, off)
		},
	}
	cmd.Flags().BoolVar(&off, "off", false, "take these environments off the list")
	cmd.Flags().BoolVar(&closing, "close", false, "say that nothing is left running of the jobs whose clean-up failed")
	return cmd
}

func runRepoReleaseEnvironments(cmd *cobra.Command, arg string, names []string, off bool) error {
	if err := registry.ValidateReleaseEnvironments(names); err != nil {
		return usageErrorf("%v", err)
	}
	in, out, err := terminalOrExit(cmd, "changing release_environments", releaseEnvironmentsCommand(arg, names, off))
	if err != nil {
		return err
	}
	cfg, key, err := loadRepo(arg)
	if err != nil {
		return err
	}
	if off {
		return releaseEnvironmentsOff(cmd, in, out, cfg, key, names)
	}

	w := cmd.ErrOrStderr()
	paths := config.DerivePaths(configDir())
	repo := cfg.Repos[key]
	slug, named := repo.GitHubRepository()
	if !named {
		if slug, err = askGitHubName(in, out, key); err != nil {
			return err
		}
	}
	listed := cfg.ReleaseEnvironmentsOf(slug)
	added := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return onList(listed, n) })
	if len(added) == 0 && named {
		printf(w, "%s has that already; nothing was changed\n", slug)
		return releaseEnvironmentsApplied(cmd, paths, cfg, slug)
	}

	printf(out, "%s, repos.%s\n", slug, key)
	if len(listed) > 0 {
		printf(out, "  needs a release, now  %s\n", strings.Join(listed, ", "))
	}
	if len(added) > 0 {
		printf(out, "  needs a release, new  %s\n", strings.Join(added, ", "))
	}
	printf(out, "\n"+releaseEnvironmentsMean, "one of these")
	if err := confirmWrite(in, out); err != nil {
		return err
	}

	// Another command can have changed the list while this asked, so the names
	// go onto the one that is there now.
	table := []string{"repos", key}
	warning, err := editConfigNow(paths, func(body string, now *config.Config) (string, error) {
		cur, err := sameRepository(now, key, slug, repo)
		if err != nil {
			return "", err
		}
		if _, ok := cur.GitHubRepository(); !ok {
			if body, err = setTableKey(body, table, []string{"repos"}, "github", tomlString(slug)); err != nil {
				return "", err
			}
		}
		listed := now.ReleaseEnvironmentsOf(slug)
		added := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return onList(listed, n) })
		if len(added) == 0 {
			return body, nil
		}
		return addReleaseEnvironments(body, key, cur, added)
	})
	if err != nil {
		return err
	}
	printf(w, "wrote release_environments of repos.%s\n", key)
	if warning != "" {
		printf(w, "%s\n", warning)
	}
	if cfg, err = loadConfig(); err != nil {
		return err
	}
	for _, m := range releaseMissing(cfg, key) {
		printf(w, "no release can run yet: %s\n  %s\n", m.what, m.fix)
	}
	return releaseEnvironmentsApplied(cmd, paths, cfg, slug)
}

// addReleaseEnvironments is body, a config.toml, with names added to the list
// of the entry key, which is repo in it.
func addReleaseEnvironments(body, key string, repo *config.Repo, names []string) (string, error) {
	return setTableKey(body, []string{"repos", key}, []string{"repos"}, "release_environments",
		tomlStringList(append(slices.Clone(repo.ReleaseEnvironments), names...)))
}

// releaseEnvironmentsOff takes names out of every entry of the repository, as
// the list holds for them all.
func releaseEnvironmentsOff(cmd *cobra.Command, in, out *os.File, cfg *config.Config, key string, names []string) error {
	w := cmd.ErrOrStderr()
	paths := config.DerivePaths(configDir())
	slug, _ := cfg.Repos[key].GitHubRepository()
	listed := cfg.ReleaseEnvironmentsOf(slug)
	keep := slices.DeleteFunc(slices.Clone(listed), func(n string) bool { return onList(names, n) })
	if len(keep) == len(listed) {
		has := "none"
		if len(listed) > 0 {
			has = strings.Join(listed, ", ")
		}
		printf(w, "none of these needs a release in %s; the ones that do: %s. Nothing was changed\n", repoTitle(slug, key), has)
		return applyReleaseEnvironments(w, paths)
	}

	printf(out, "%s\n  needs a release, now    %s\n", slug, strings.Join(listed, ", "))
	if len(keep) > 0 {
		printf(out, "  needs one after this    %s\n", strings.Join(keep, ", "))
	}
	printf(out, "\nThe others can then be deployed to without your passkey, as this repository's refs are set up,\n"+
		"and with every secret the job may read.\n")
	if err := confirmWrite(in, out); err != nil {
		return err
	}
	warning, err := editConfigNow(paths, func(body string, now *config.Config) (string, error) {
		if _, err := sameRepository(now, key, slug, cfg.Repos[key]); err != nil {
			return "", err
		}
		keep = slices.DeleteFunc(slices.Clone(now.ReleaseEnvironmentsOf(slug)), func(n string) bool { return onList(names, n) })
		for _, k := range entriesOf(now, slug) {
			was := now.Repos[k].ReleaseEnvironments
			left := slices.DeleteFunc(slices.Clone(was), func(n string) bool { return onList(names, n) })
			if len(left) == len(was) {
				continue
			}
			found := true
			var err error
			if len(left) > 0 {
				body, err = setTableKey(body, []string{"repos", k}, []string{"repos"}, "release_environments", tomlStringList(left))
			} else {
				// An older latem does not start with the line, empty or not.
				body, found, err = removeTableKey(body, []string{"repos", k}, "release_environments")
			}
			if err == nil && !found {
				err = fmt.Errorf("there is no release_environments line under %s in %s to take out; edit the file by hand",
					tomlHeader("repos", k), paths.File)
			}
			if err != nil {
				return "", err
			}
		}
		return body, nil
	})
	if err != nil {
		return err
	}
	if len(keep) == 0 {
		printf(w, "%s has no release_environments now\n", slug)
	} else {
		printf(w, "wrote release_environments of %s: %s\n", slug, strings.Join(keep, ", "))
	}
	if warning != "" {
		printf(w, "%s\n", warning)
	}
	return applyReleaseEnvironments(w, paths)
}

// sameRepository is the entry key, if it is still the one of the repository
// slug that the question was about. was is the entry as it was then, which may
// have had no name on GitHub yet.
func sameRepository(now *config.Config, key, slug string, was *config.Repo) (*config.Repo, error) {
	repo := now.Repos[key]
	if repo != nil {
		if is, named := repo.GitHubRepository(); named && strings.EqualFold(is, slug) || sameRepo(repo, was) {
			return repo, nil
		}
	}
	return nil, fmt.Errorf("nothing was written: repos.%s was given to another repository or removed while this asked. Type this again", key)
}

// releaseEnvironmentsApplied has the agent take what is written, and then says
// which jobs from before are not over.
func releaseEnvironmentsApplied(cmd *cobra.Command, paths config.Paths, cfg *config.Config, slug string) error {
	if err := applyReleaseEnvironments(cmd.ErrOrStderr(), paths); err != nil {
		return err
	}
	return sayWhatIsNotOver(cmd, cfg, slug)
}

// sayWhatIsNotOver names the repository's jobs that began before its list
// applied and still run, or may have left something running.
func sayWhatIsNotOver(cmd *cobra.Command, cfg *config.Config, slug string) error {
	w := cmd.ErrOrStderr()
	db, closeDB, err := cleanupsDB(cmd.Context(), cfg)
	if err != nil {
		return fmt.Errorf("it is written and applies, and which jobs still run could not be read: %w", err)
	}
	defer closeDB()
	if db == nil {
		return nil
	}
	going, err := goingRuns(cmd.Context(), db, cfg, slug)
	if err != nil {
		return err
	}
	if len(going) > 0 {
		printf(w, "\nstill running, and begun before this applied:\n")
		for _, r := range going {
			job := r.Job
			if r.Workflow != nil {
				job += " of " + r.Workflow.Workflow
			}
			if r.Runner != "" {
				job += ", on " + r.Runner
			}
			printf(w, "  %s  %s\n", r.ID, job)
		}
		printf(w, "Until these are over, Latem Cloud sends this machine no job of the repository. `latem cancel <id>` stops one.\n")
	}
	open, err := cleanupsOf(cmd.Context(), db, cfg, slug)
	if err != nil {
		return err
	}
	if len(open) > 0 {
		printCleanups(w, open)
		printf(w, "This machine looks again every minute, and Latem Cloud waits for that too. If a runner can't answer any more,\n"+
			"look yourself, and then: latem repo release-environments %s --close\n", slug)
	}
	return nil
}

// runCloseCleanups takes a person's word that nothing is left of the jobs
// whose clean-up failed.
func runCloseCleanups(cmd *cobra.Command, arg string) error {
	in, out, err := terminalOrExit(cmd, "closing a clean-up that failed", "latem repo release-environments "+arg+" --close")
	if err != nil {
		return err
	}
	cfg, key, err := loadRepo(arg)
	if err != nil {
		return err
	}
	w := cmd.ErrOrStderr()
	slug, named := cfg.Repos[key].GitHubRepository()
	if !named {
		return fmt.Errorf("repos.%s has no name on GitHub, so no list of its own to wait for", key)
	}
	db, closeDB, err := cleanupsDB(cmd.Context(), cfg)
	if err != nil {
		return err
	}
	defer closeDB()
	var open []store.OpenCleanup
	if db != nil {
		if open, err = cleanupsOf(cmd.Context(), db, cfg, slug); err != nil {
			return err
		}
	}
	if len(open) == 0 {
		printf(w, "no clean-up is open for %s\n", slug)
		return nil
	}
	printCleanups(out, open)
	printf(out, "\nLook on this machine first: the containers in its docker engines, and the processes of a native runner.\n"+
		"What still runs of these can deploy with what it was given.\n")
	if err := discardTypeAhead(in); err != nil {
		return fmt.Errorf("clearing what was typed ahead: %w", err)
	}
	p := &prompter{in: bufio.NewReader(in), out: out}
	yes, err := p.confirm("\nHave you looked, and is nothing of these left running?", false)
	if err != nil {
		return err
	}
	if !yes {
		return errors.New("nothing was closed: the answer was no")
	}
	ids := make([]string, len(open))
	for i, c := range open {
		ids[i] = c.RunID
	}
	n, err := db.CloseCleanups(cmd.Context(), ids)
	if err != nil {
		return err
	}
	if n < len(ids) {
		return fmt.Errorf("closed %d of %d: the others are gone by themselves, or their job still runs. Type this again to see", n, len(ids))
	}
	printf(w, "closed\n")
	return nil
}

func printCleanups(w io.Writer, open []store.OpenCleanup) {
	printf(w, "\nmay have left something running:\n")
	for _, c := range open {
		// A runner's own entry stands for jobs that nobody can name.
		what, isRunner := strings.CutPrefix(c.RunID, store.RunnerCleanup(""))
		if isRunner {
			what = "earlier jobs of any repository"
		}
		on := ""
		if c.Runner != "" {
			on = " on " + c.Runner
		}
		printf(w, "  %s%s, %s: %s\n", what, on, c.At.Local().Format("2006-01-02 15:04"), c.What)
	}
}

func askGitHubName(in, out *os.File, key string) (string, error) {
	printf(out, "A release is for a repository as GitHub names it, and repos.%s has no such name.\n", key)
	p := &prompter{in: bufio.NewReader(in), out: out}
	text, err := p.ask("its name on GitHub, owner/name: ")
	if err != nil {
		return "", err
	}
	if text == "" {
		return "", errors.New("nothing was written: there was no name")
	}
	slug, err := parseGitHubSlug(text)
	if err != nil {
		return "", fmt.Errorf("nothing was written: %w", err)
	}
	printf(out, "\n")
	return slug, nil
}

// confirmWrite is the question before config.toml is written, which what was
// typed before it was shown doesn't answer.
func confirmWrite(in, out *os.File) error {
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
	return nil
}

func applyReleaseEnvironments(w io.Writer, paths config.Paths) error {
	if err := applyConfigChange(w, paths); err != nil {
		return fmt.Errorf("%s is written, and this machine does not go by it yet: until it does, it goes by the release_environments it had.\n%w",
			paths.File, err)
	}
	return nil
}

func releaseEnvironmentsCommand(arg string, names []string, off bool) string {
	command := "latem repo release-environments " + arg
	if off {
		command += " --off"
	}
	for _, n := range names {
		command += " " + shellWord(n)
	}
	return command
}

func repoTitle(slug, key string) string {
	if slug == "" {
		return "repos." + key
	}
	return slug
}

// onList is whether list has name, as environments are compared (A132).
func onList(list []string, name string) bool {
	fold := registry.FoldEnvironment(name)
	return slices.ContainsFunc(list, func(n string) bool { return registry.FoldEnvironment(n) == fold })
}

// entriesOf are the entries of one repository on GitHub.
func entriesOf(cfg *config.Config, slug string) []string {
	of := cfg.GitHubOf()
	return slices.DeleteFunc(slices.Sorted(maps.Keys(of)), func(k string) bool { return of[k] != strings.ToLower(slug) })
}

// cleanupsDB opens this machine's database, or returns nil on one that has
// none yet.
func cleanupsDB(ctx context.Context, cfg *config.Config) (*store.DB, func(), error) {
	if _, err := os.Stat(cfg.Paths.DB); errors.Is(err, os.ErrNotExist) {
		return nil, func() {}, nil
	}
	db, err := store.Open(ctx, cfg.Paths.DB, logstream.NewRedactor())
	if err != nil {
		return nil, nil, err
	}
	if err := db.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, func() { _ = db.Close() }, nil
}

// ofRepository is whether the list of the repository slug waits for what ran
// under the key repo and was started for github, "" for any.
func ofRepository(cfg *config.Config, slug, repo, github string) bool {
	return github == "" || github == strings.ToLower(slug) || slices.Contains(entriesOf(cfg, slug), repo)
}

// goingRuns are the repository's jobs that may have begun and are not over.
func goingRuns(ctx context.Context, db *store.DB, cfg *config.Config, slug string) ([]store.Run, error) {
	runs, err := db.NonTerminal(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(runs, func(r store.Run) bool {
		waiting := r.State == protocol.StateQueued || r.State == protocol.StateAwaitingApproval
		return waiting || r.Setup != nil || (r.Began != nil && !*r.Began) || !ofRepository(cfg, slug, r.Repo, r.GitHub)
	}), nil
}

// cleanupsOf are the open ones that the repository's list waits for.
func cleanupsOf(ctx context.Context, db *store.DB, cfg *config.Config, slug string) ([]store.OpenCleanup, error) {
	open, err := db.OpenCleanups(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(open, func(c store.OpenCleanup) bool { return !ofRepository(cfg, slug, c.Repo, c.GitHub) }), nil
}
