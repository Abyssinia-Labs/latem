package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/release"
)

// `latem release-setup` (A137): `latem release-key set` and `latem repo
// release-environments` as one question and one write, for a command that a
// page puts together and a person pastes. It only ever adds.

func newReleaseSetupCommand() *cobra.Command {
	var publicKey string
	cmd := &cobra.Command{
		Use:   "release-setup <owner/name> <environment> --key <public key>",
		Short: "Pin your passkey and say that an environment deploys only with it",
		Long: `Pin your passkey and say that an environment deploys only with it (A137).

The two settings that make a machine ask for your passkey, in one command. It
carries the passkey's public key, which you copy from Gatherd:

  latem release-key set             the passkey this machine takes releases from
  latem repo release-environments   the environments that no job deploys to
                                    without one

It shows this machine, the repository, the environment and the passkey's
fingerprint, and what else that passkey decides here. It writes both to
config.toml, or neither, once you have compared the fingerprint with the one
Gatherd shows and typed its first four characters. Return alone cancels.

It only adds. Where the passkey is pinned already, it adds the environment.
Where another one is, it changes nothing: ` + "`latem release-key set`" + ` replaces a
passkey. The key is a public one and no secret. For a passkey that signs on
another page than Gatherd's, use the two commands.

Exit codes:
  0  written, or there was nothing to change
  1  nothing was written: the characters did not match, or it says why. Or it
     is written, and the running agent did not take it, did not say, or is
     too old to. The message says which
  2  usage
  4  there is no terminal. A person has to do this

Exit 0 is about config.toml and the release settings of the agent that runs.
Whether the machine is ready for a release is on its page on Latem.`,
		Args: exactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runReleaseSetup(cmd, args[0], args[1], publicKey)
		},
	}
	cmd.Flags().StringVar(&publicKey, "key", "", "the passkey's public key, as Gatherd shows it")
	return cmd
}

// releaseSetup is what one `latem release-setup` is about.
type releaseSetup struct {
	// slug and key are the repository, by its name on GitHub and in the config.
	slug, key   string
	environment string
	passkey     *release.Key
	pin         config.ReleaseKey
	// pinned and listed are what config.toml has of it already.
	pinned, listed bool
}

func runReleaseSetup(cmd *cobra.Command, repository, environment, publicKey string) error {
	slug, err := parseGitHubSlug(repository)
	if err != nil {
		return usageErrorf("%v", err)
	}
	if err := registry.ValidateReleaseEnvironments([]string{environment}); err != nil {
		return usageErrorf("%v", err)
	}
	// What a person reads on the screen has to be the name that is written.
	if strings.ContainsFunc(environment, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return usageErrorf("the environment %+q has a character that does not show", environment)
	}
	if publicKey == "" {
		return usageErrorf("give the passkey's public key with --key, as Gatherd shows it")
	}
	s := releaseSetup{slug: slug, environment: environment,
		pin: config.ReleaseKey{PublicKey: publicKey, Origin: release.DefaultOrigin}}
	if s.passkey, err = s.pin.Key(); err != nil {
		return usageErrorf("--key: %v", err)
	}
	in, out, err := terminalOrExit(cmd, "setting up releases",
		"latem release-setup "+shellWord(slug)+" "+shellWord(environment)+" --key "+publicKey)
	if err != nil {
		return err
	}

	// loadConfig looks at the folder too, and what is asked is about the text
	// that it is compared with before the write.
	if _, err := loadConfig(); err != nil {
		return err
	}
	paths := config.DerivePaths(configDir())
	var cfg *config.Config
	var shown string
	if _, err := editConfigNow(paths, func(body string, now *config.Config) (string, error) {
		shown, cfg = body, now
		return body, nil
	}); err != nil {
		return err
	}
	if err := s.find(cfg); err != nil {
		return err
	}

	w := cmd.ErrOrStderr()
	if s.pinned && s.listed {
		printf(w, "%s: %s needs this passkey already; nothing was changed\n", s.slug, shownName(s.environment))
	} else {
		if err := s.ask(in, out, cfg); err != nil {
			return err
		}
		if cfg, err = editReleaseSettings(paths, func(body string, now, want *config.Config) (string, error) {
			if body != shown {
				return "", errors.New("nothing was written: config.toml changed while this asked. Type this again")
			}
			return s.write(body, now, want)
		}); err != nil {
			return err
		}
		if !s.pinned {
			printf(w, "pinned %s in %s\n", s.passkey.Fingerprint(), paths.File)
		}
		if !s.listed {
			printf(w, "wrote release_environments of repos.%s: %s\n", s.key, shownName(s.environment))
		}
	}
	h, err := askForReleaseSettings(w, paths, cfg.ReleaseSettings(), "")
	if err != nil {
		return err
	}
	switch h {
	case answerTooOld:
		return fmt.Errorf("%s is written, and this agent is too old to confirm it. Restart or update latem, then type this again:\n"+
			"  latem service restart", paths.File)
	case answerGoes:
		printf(w, "this machine goes by it now\n")
	case answerNone:
	}
	// Its runners and its connection are the agent's from when it started, and
	// what Latem has heard is for its own page to say.
	printf(w, "check on Latem that this machine is ready\n")
	return sayWhatIsNotOver(cmd, cfg, s.slug)
}

// find looks the setup up in cfg, and refuses what this command does not do:
// a repository that isn't there, and another passkey in place of this one.
func (s *releaseSetup) find(cfg *config.Config) error {
	entries := entriesOf(cfg, s.slug)
	if len(entries) == 0 {
		return fmt.Errorf("nothing was written: this machine doesn't build %s. To add it:\n  latem repo add %s\n"+
			"If it is in config.toml under a URL that is not GitHub's, write github = %s there. Then type this again",
			s.slug, shellWord(s.slug), tomlString(s.slug))
	}
	s.key = entries[0]
	s.slug, _ = cfg.Repos[s.key].GitHubRepository()
	s.listed = onList(cfg.ReleaseEnvironmentsOf(s.slug), s.environment)
	// The whole key, as a fingerprint is for a person to compare.
	s.pinned = cfg.ReleaseKey == s.pin
	if was := cfg.ReleaseKey; !s.pinned && was != (config.ReleaseKey{}) {
		return fmt.Errorf("nothing was written: the passkey pinned here is %s, on %s, and this one is %s, on %s. "+
			"This never replaces one.\n`latem release-key show` says what the pinned one decides here. To put this one in its place:\n  %s\n"+
			"Then type this again", was.Fingerprint(), shownName(was.Origin), s.passkey.Fingerprint(), s.passkey.Origin(), releaseKeySetCommand)
	}
	return nil
}

// ask shows what the setup changes here and what else the passkey decides, and
// fails unless the person typed how its fingerprint begins.
func (s *releaseSetup) ask(in, out *os.File, cfg *config.Config) error {
	machine := cfg.Machine.Name
	if machine == "" {
		machine = orDash(defaultMachineName())
	}
	environment := shownName(s.environment)
	if fold := registry.FoldEnvironment(s.environment); fold != strings.ToLower(s.environment) {
		environment += ", compared here as " + fold
	}
	if s.listed {
		environment += " (needs a release already)"
	}
	known := "new here"
	if s.pinned {
		known = "pinned here already"
	}
	printf(out, "  machine      %s\n  repository   %s, repos.%s\n  environment  %s\n\n", machine, s.slug, s.key, environment)
	printf(out, releaseEnvironmentsMean+"\n", "this environment")
	printf(out, holderCanDeploy)
	if rules := releaseRules(cfg); len(rules) == 0 {
		printf(out, "Nothing else here needs a release.\n")
	} else {
		printf(out, "These need a release here already, and this passkey decides them too:\n  %s\n", strings.Join(rules, "\n  "))
	}
	printf(out, "\n  passkey      %s\n  fingerprint  %s\n  signs on     %s\n\n"+
		"Check the machine, the repository and the environment too. Return alone cancels.",
		known, s.passkey.Fingerprint(), s.passkey.Origin())
	compared, err := fingerprintCompared(in, out, s.passkey)
	if err != nil {
		return err
	}
	if !compared {
		return errors.New("nothing was written: that is not how this key's fingerprint begins")
	}
	return nil
}

// write is body, which is now, with both settings in it, and puts them into
// want.
func (s *releaseSetup) write(body string, now, want *config.Config) (string, error) {
	if !s.pinned {
		want.ReleaseKey = s.pin
		body = pinReleaseKey(body, s.pin)
	}
	if s.listed {
		return body, nil
	}
	want.Repos[s.key].ReleaseEnvironments = append(want.Repos[s.key].ReleaseEnvironments, s.environment)
	return addReleaseEnvironments(body, s.key, now.Repos[s.key], []string{s.environment})
}
