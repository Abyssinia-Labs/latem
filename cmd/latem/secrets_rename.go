package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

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

The value is not shown. The old name goes once the new one reads back.`,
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
			return renameStored(cmd, cfg, stores, targets, stored, to)
		},
	}
	scope.register(cmd)
	cmd.Flags().StringVar(&stored, "stored", "", "the name as the store has it")
	cmd.Flags().StringVar(&store, "store", "auto", "rename in this store only: keychain or file")
	return cmd
}

// renameStored has each of targets that holds from hold its value as to.
func renameStored(cmd *cobra.Command, cfg *config.Config, stores secretStores, targets []secrets.Store, from, to string) error {
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	var holders []secrets.Store
	for _, s := range targets {
		names, err := s.Names(ctx)
		if err != nil {
			return err
		}
		if !slices.Contains(names, from) {
			continue
		}
		if slices.Contains(names, to) {
			return fmt.Errorf("nothing was changed: the %s has a value as %s already. If that is the one to keep, "+
				"remove the other:\n  latem secrets rm --store %s --stored %s", storeWord(s), to, s.Name(), from)
		}
		holders = append(holders, s)
	}
	if len(holders) == 0 {
		if _, ok := cfg.Secrets.Commands[from]; ok {
			return fmt.Errorf("%s is under [secrets.commands] in %s; rename it there to %s", from, cfg.Paths.File, to)
		}
		return fmt.Errorf("nothing is stored as %s on this machine; `latem secrets list` shows what is", from)
	}
	for _, s := range holders {
		if err := moveStored(ctx, s, stores.reader(cfg.Paths, s), from, to); err != nil {
			return fmt.Errorf("the %s: %w", storeWord(s), err)
		}
		printf(out, "renamed in the %s: %s\n  is now %s\n", storeWord(s), from, to)
	}
	return nil
}

// moveStored writes the value of from as to, reads it back, and only then
// removes from.
func moveStored(ctx context.Context, s secrets.Store, r secrets.Provider, from, to string) error {
	value, err := r.Resolve(ctx, from)
	if err != nil {
		return fmt.Errorf("reading %s: %w; nothing was changed", from, err)
	}
	defer value.Zero()
	if err := s.Set(ctx, to, value); err != nil {
		return fmt.Errorf("writing %s: %w; %s is as it was", to, err, from)
	}
	back, err := r.Resolve(ctx, to)
	defer back.Zero()
	if err == nil && !bytes.Equal(back, value) {
		err = errors.New("it reads back as another value")
	}
	if err != nil {
		return fmt.Errorf("reading %s back: %w; %s is as it was", to, err, from)
	}
	if _, err := s.Remove(ctx, from); err != nil {
		return fmt.Errorf("%s holds the value now, and removing %s failed: %w", to, from, err)
	}
	return nil
}
