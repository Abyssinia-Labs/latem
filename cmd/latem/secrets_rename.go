package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
)

func newSecretsRenameCommand() *cobra.Command {
	var (
		scope         scopeFlags
		stored, store string
	)
	cmd := &cobra.Command{
		Use:   "rename --stored STORED [--repo R] [--env E] NAME",
		Short: "Say which jobs a stored value is for, without typing it again",
		Long: `Say which jobs a stored value is for, without typing it again.

  latem secrets rename --stored app__MY__KEY --repo app MY__KEY

A store holds a value under one name, made of the repository, the environment
and the secret's name with "__" between them. When one of them has "__" in it
too, or an underscore where they meet, that name can be read in more than one
way. No job is given it, and the refusal names this command (A131).

STORED is the name as the store has it. --repo, --env and NAME say what it is,
as they do for ` + "`latem secrets set`" + `, and it is stored from now on under a name that
is read as that and as nothing else. The workflow does not change.

The value is not shown. The new name has to be free in both stores, and a
command that stops leaves the old one as it was.`,
		Args: exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if stored == "" {
				return usageErrorf("--stored is required: the name as the store has it, which `latem secrets list` shows")
			}
			sc, err := scope.resolve()
			if err != nil {
				return err
			}
			to, err := storedName(args[0], sc)
			if err != nil {
				return err
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			stores, err := newSecretStores(cfg.Paths)
			if err != nil {
				return err
			}
			targets, err := stores.chosen(store)
			if err != nil {
				return err
			}
			if to == stored {
				printf(cmd.OutOrStdout(), "%s is how %s for %s is stored already; nothing was changed\n", stored, args[0], sc)
				return nil
			}
			return renameStored(cmd, cfg, targets, stored, to)
		},
	}
	scope.register(cmd)
	cmd.Flags().StringVar(&stored, "stored", "", "the name as the store has it")
	cmd.Flags().StringVar(&store, "store", "auto", "rename in this store only: keychain or file")
	return cmd
}

// renameStored has each of targets that holds from hold its value as to, or
// changes nothing.
func renameStored(cmd *cobra.Command, cfg *config.Config, targets []secrets.Store, from, to string) error {
	return secrets.Change(cmd.Context(), cfg.Paths.Dir, func() error { return renameLocked(cmd, cfg, targets, from, to) })
}

func renameLocked(cmd *cobra.Command, cfg *config.Config, targets []secrets.Store, from, to string) error {
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	var holders, taken []secrets.Store
	for _, s := range targets {
		names, err := s.Names(ctx)
		if err != nil {
			return err
		}
		if slices.Contains(names, from) {
			holders = append(holders, s)
		}
		if slices.Contains(names, to) {
			taken = append(taken, s)
		}
	}
	_, command := cfg.Secrets.Commands[to]
	switch {
	case len(holders) == 0:
		if _, ok := cfg.Secrets.Commands[from]; ok {
			return fmt.Errorf("%s is under [secrets.commands] in %s; rename it there to %s", from, cfg.Paths.File, to)
		}
		return fmt.Errorf("nothing is stored as %s on this machine; `latem secrets list` shows what is", from)
	case len(taken) > 0:
		// In any of them: the first store that a run asks would answer for both.
		return fmt.Errorf("nothing was changed: the %s has a value as %s already, and only one of the two can be it. "+
			"If that is the one to keep, remove the other:\n%s\nIf not, remove that one, and rename again:\n%s",
			storeWords(taken), to, rmStored(holders, from), rmStored(taken, to))
	case command:
		return fmt.Errorf("nothing was changed: [secrets.commands] in %s has a command for %s already. "+
			"Take out the one that isn't wanted: that line, or\n%s", cfg.Paths.File, to, rmStored(holders, from))
	}
	// The Keychain first: it can be locked, and then nothing has changed yet.
	slices.Reverse(holders)
	for i, s := range holders {
		if err := s.Rename(ctx, from, to); err != nil {
			err = fmt.Errorf("the %s: renaming %s: %w", storeWord(s), from, err)
			if i > 0 {
				err = fmt.Errorf("%w\nThe %s is done, and the same command with `--store %s` finishes it",
					err, storeWords(holders[:i]), s.Name())
			}
			return err
		}
		printf(out, "renamed in the %s: %s\n  is now %s\n", storeWord(s), from, to)
	}
	return nil
}

func storeWords(stores []secrets.Store) string {
	words := make([]string, 0, len(stores))
	for _, s := range stores {
		words = append(words, storeWord(s))
	}
	return strings.Join(words, " and the ")
}

// rmStored is the commands that remove stored from each of stores.
func rmStored(stores []secrets.Store, stored string) string {
	lines := make([]string, 0, len(stores))
	for _, s := range stores {
		lines = append(lines, fmt.Sprintf("  latem secrets rm --store %s --stored %s", s.Name(), stored))
	}
	return strings.Join(lines, "\n")
}
