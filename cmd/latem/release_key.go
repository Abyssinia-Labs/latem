package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/release"
)

// The passkey this machine takes releases from (A129): [release_key]. Pinning
// one gives whoever holds it the power to deploy here, so a person does it at
// a terminal and nothing else does. Taking it away needs nobody.

const releaseKeySetCommand = "latem release-key set"

// holderCanDeploy is what a person is told before a key is pinned.
const holderCanDeploy = "Whoever holds this passkey can deploy on this machine: a branch in release_refs, and to release_environments.\n"

func newReleaseKeyCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "release-key",
		Short: "Pin the passkey whose signature lets a job deploy",
		Long: `Pin the passkey whose signature lets a job deploy (A129, A132).

A release is one job that you signed with your passkey, on Gatherd's page. This
machine checks the signature itself, against the key that is pinned here. Until
one is pinned it refuses every release.

Two settings of a repository make a job need one:

  latem repo release-refs           branches an agent writes: their jobs run the
                                    way a pull request's do, and a release is
                                    the one way to deploy one without coming to
                                    this terminal
  latem repo release-environments   environments that no job at all deploys to
                                    without a release, main's included`,
		Args: noArgs,
		RunE: func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cmd.AddCommand(newReleaseKeySetCommand(), newReleaseKeyShowCommand(), newReleaseKeyRemoveCommand())
	return cmd
}

func newReleaseKeySetCommand() *cobra.Command {
	origin := release.DefaultOrigin
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Pin your passkey's public key on this machine",
		Long: `Pin your passkey's public key on this machine.

Copy the public key from Gatherd, where the passkey was made, and not from
anywhere else: whoever holds the key pinned here can deploy on this machine.
This asks for it, shows its fingerprint, and writes [release_key] to
config.toml once you have compared the two and typed the first four characters.

It pins one key. Pinning another replaces it, and a release signed by the
first is then refused.

Exit codes:
  0  pinned
  1  not pinned: it is no passkey's key, or the characters did not match. Or it
     is in config.toml, and the running agent did not take it or did not say:
     the message says which
  2  usage
  4  there is no terminal. A person has to do this`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runReleaseKeySet(cmd, origin) },
	}
	cmd.Flags().StringVar(&origin, "origin", origin, "the page the passkey signs on")
	return cmd
}

func runReleaseKeySet(cmd *cobra.Command, origin string) error {
	command := releaseKeySetCommand
	if origin != release.DefaultOrigin {
		command += " --origin " + origin
	}
	in, out, err := terminalOrExit(cmd, "pinning a passkey", command)
	if err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	// The questions are on the terminal, and what came of them on stderr, as
	// `latem approve` has it.
	w := cmd.ErrOrStderr()
	p := &prompter{in: bufio.NewReader(in), out: out}
	printf(out, holderCanDeploy+
		"Copy its public key from Gatherd, and from nowhere else.\n\n")
	text, err := p.ask("public key: ")
	if err != nil {
		return err
	}
	if text == "" {
		return errors.New("nothing was pinned: there was no key")
	}
	key, err := release.ParseKey(text, origin)
	if err != nil {
		return fmt.Errorf("nothing was pinned: %w", err)
	}

	printf(out, "\n  fingerprint  %s\n  signs on     %s\n", key.Fingerprint(), key.Origin())
	next := config.ReleaseKey{PublicKey: text, Origin: origin}
	paths := config.DerivePaths(configDir())
	// What this says of the pinned key, and what was answered to it, is about
	// the one that was there when it asked.
	edit := func(change func(body string, want *config.Config) string) (*config.Config, error) {
		return editReleaseSettings(paths, func(body string, now, want *config.Config) (string, error) {
			if now.ReleaseKey != cfg.ReleaseKey {
				return "", errors.New("nothing was pinned: the pinned passkey changed while this asked. Type this again")
			}
			return change(body, want), nil
		})
	}
	switch was := cfg.ReleaseKey; {
	case was == next:
		have, err := edit(func(body string, _ *config.Config) string { return body })
		if err != nil {
			return err
		}
		printf(w, "it is pinned already; nothing was changed\n")
		_, err = applyReleaseKey(w, paths, have.ReleaseSettings())
		return err
	case was != (config.ReleaseKey{}):
		printf(out, "  replaces     %s, on %s\n", was.Fingerprint(), shownName(was.Origin))
	}

	compared, err := fingerprintCompared(in, out, key)
	if err != nil {
		return err
	}
	if !compared {
		return errors.New("nothing was pinned: that is not how this key's fingerprint begins")
	}

	wrote, err := edit(func(body string, want *config.Config) string {
		want.ReleaseKey = next
		return pinReleaseKey(body, next)
	})
	if err != nil {
		return err
	}
	printf(w, "pinned %s in %s\n", key.Fingerprint(), paths.File)
	if len(releaseRepos(wrote)) == 0 && len(lockedRepos(wrote)) == 0 {
		printf(w, "no repository needs a release yet; `latem repo release-refs` and `latem repo release-environments` say what does\n")
	}
	_, err = applyReleaseKey(w, paths, wrote.ReleaseSettings())
	return err
}

// fingerprintCompared asks for the beginning of key's fingerprint, which is on
// the screen by then, and reports whether that is what was typed.
//
// The key was pasted, and a paste can bring a second line. Only what is typed
// after the fingerprint was shown says that somebody compared it.
func fingerprintCompared(in, out *os.File, key *release.Key) (bool, error) {
	if err := discardTypeAhead(in); err != nil {
		return false, fmt.Errorf("clearing what was typed ahead: %w", err)
	}
	p := &prompter{in: bufio.NewReader(in), out: out}
	typed, err := p.ask("\nCompare that with the fingerprint Gatherd shows. If they are the same, type its first four characters: ")
	return err == nil && strings.EqualFold(typed, key.Fingerprint()[:4]), err
}

// pinReleaseKey is body, a config.toml, with key as its [release_key].
func pinReleaseKey(body string, key config.ReleaseKey) string {
	body, _ = removeTables(body, []string{"release_key"})
	return insertAfter(body, []string{"machine"}, tomlHeader("release_key")+"\n"+
		"public_key = "+tomlString(key.PublicKey)+"\n"+
		"origin     = "+tomlString(key.Origin)+"\n")
}

// applyReleaseKey has the running agent read which key is pinned, or not, and
// fails unless it said that it goes by that. want is as in
// [applyReleaseSettings].
func applyReleaseKey(w io.Writer, paths config.Paths, want string) (agentAnswer, error) {
	return applyReleaseSettings(w, paths, want, " If another key was pinned, a release signed with that one may still run here.")
}

func newReleaseKeyShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show the passkey this machine takes releases from",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if cfg.ReleaseKey == (config.ReleaseKey{}) {
				printf(cmd.ErrOrStderr(), "no passkey is pinned, so this machine refuses every release; `%s` pins one\n", releaseKeySetCommand)
				return nil
			}
			printf(out, "fingerprint  %s\nsigns on     %s\npublic key   %s\n",
				cfg.ReleaseKey.Fingerprint(), cfg.ReleaseKey.Origin, cfg.ReleaseKey.PublicKey)
			for _, line := range releaseRules(cfg) {
				printf(out, "%s\n", line)
			}
			return nil
		},
	}
}

func newReleaseKeyRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "remove",
		Short: "Take the pinned passkey away, so that every release is refused",
		Long: `Take the pinned passkey away, so that every release is refused.

This needs no terminal: a permission is never kept from being taken away. The
refs in release_refs stay as they are, and their jobs stay held. So do
release_environments, and every job that names one is refused.

Exit codes:
  0  no passkey is pinned, and the running agent goes by that, or none runs
  1  it is or may be still pinned in config.toml, or it is gone from there and the
     running agent did not take that or did not say. The message says which,
     and what to do`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			paths := config.DerivePaths(configDir())
			removed, want := 0, ""
			var left []int
			warning, err := editConfig(paths, func(body string) (next string, err error) {
				if _, err := config.Parse([]byte(body), config.Options{Dir: paths.Dir}); err != nil {
					// Taking trust away needs no config that loads.
					next, removed, left, err = unpinUnloadable(paths, body)
					if cfg, notYet := config.Parse([]byte(next), config.Options{Dir: paths.Dir}); err == nil && notYet == nil {
						want = cfg.ReleaseSettings()
					}
					return next, err
				}
				return exactly(paths, body, func(_, agreed *config.Config) (string, error) {
					agreed.ReleaseKey = config.ReleaseKey{}
					want = agreed.ReleaseSettings()
					next, removed = removeTables(body, []string{"release_key"})
					// The editor leaves release_key = { … } and release_key.origin.
					if cfg, err := config.Parse([]byte(next), config.Options{Dir: paths.Dir}); err == nil && cfg.ReleaseKey != (config.ReleaseKey{}) {
						return "", fmt.Errorf("%s has release_key in a form latem does not edit, and it is still pinned: take it out by hand", paths.File)
					}
					return next, nil
				})
			})
			if err != nil {
				return err
			}
			if len(left) > 0 {
				return mayStillBePinned(paths, left)
			}
			if removed == 0 {
				printf(out, "no passkey was pinned in %s\n", paths.File)
			} else {
				printf(out, "removed the pinned passkey from %s\n", paths.File)
			}
			if warning != "" {
				printf(out, "\n%s\n", warning)
			}
			// Also when none was there: an agent that refused the first reload
			// still has the key, and this is typed again.
			h, err := applyReleaseKey(out, paths, want)
			if err != nil {
				return err
			}
			if want != "" && h != answerTooOld {
				printf(out, "every release is refused from now on\n")
			}
			return nil
		},
	}
}

// releaseRepos are the repositories that have release_refs.
func releaseRepos(cfg *config.Config) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(cfg.Repos)), func(k string) bool {
		return len(cfg.Repos[k].ReleaseRefs) == 0
	})
}

// lockedRepos are the repositories on GitHub with environments that need a
// release (A132), each by its first entry's key.
func lockedRepos(cfg *config.Config) []string {
	of := cfg.GitHubOf()
	seen := map[string]bool{}
	return slices.DeleteFunc(slices.Sorted(maps.Keys(of)), func(k string) bool {
		slug := of[k]
		was := seen[slug]
		seen[slug] = true
		return was || len(cfg.ReleaseEnvironmentsOf(slug)) == 0
	})
}

// releaseRules is a line for each list of branches or environments that the
// pinned passkey decides here.
func releaseRules(cfg *config.Config) []string {
	var lines []string
	for _, k := range releaseRepos(cfg) {
		lines = append(lines, fmt.Sprintf("repos.%s    %s", k, shownNames(cfg.Repos[k].ReleaseRefs)))
	}
	for _, k := range lockedRepos(cfg) {
		slug, _ := cfg.Repos[k].GitHubRepository()
		lines = append(lines, fmt.Sprintf("%s    environments %s", slug, shownNames(cfg.ReleaseEnvironmentsOf(slug))))
	}
	return lines
}

// terminalOrExit is terminalPair for a command that only a person may run.
func terminalOrExit(cmd *cobra.Command, what, command string) (in, out *os.File, err error) {
	in, out, notOne := terminalPair(cmd)
	if notOne == "" {
		return in, out, nil
	}
	return nil, nil, &ExitError{Code: ExitNoTerminal, Err: fmt.Errorf(
		"%s needs a person at a terminal, and %s (A129).\n\nThe person who runs this machine types, "+
			"in a terminal on it:\n  %s\nAn agent cannot: ask that person to", what, notOne, command)}
}
