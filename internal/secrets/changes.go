package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// changesLock is the file in the config directory that is locked while a
// command changes what is stored. It holds nothing.
const changesLock = "secrets.lock"

// changesWait is how long a command waits for another one. Each holds the lock
// for as long as its writes take, and a Keychain that is locked takes the most:
// a command to security(1) ends after [DefaultTimeout].
const changesWait = 2 * DefaultTimeout

// errHeld is a lock that another process has.
var errHeld = errors.New("the lock is held")

// Change runs fn, which changes a [Store], while no other command does for the
// config directory dir (A131). Reading a store, deciding by it and writing it
// are then one step for all of them: two renames to one name cannot both find
// it free, and of two writes to secrets.env neither is lost.
//
// The Keychain is one for all of a user's config directories. Two commands with
// different ones can change it at once, and it still refuses to add an item
// that is there, which is what Rename goes by.
//
// The lock goes with the process, however that ends.
func Change(ctx context.Context, dir string, fn func() error) error {
	return change(ctx, dir, changesWait, fn)
}

func change(ctx context.Context, dir string, wait time.Duration, fn func() error) error {
	// On a new machine a secret can be stored before anything else is there.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, changesLock)
	// #nosec G304 -- in the operator's own config directory.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // and with it the lock

	deadline := time.Now().Add(wait)
	for {
		err := lockFile(f)
		if err == nil {
			return fn()
		}
		if !errors.Is(err, errHeld) {
			return fmt.Errorf("locking %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			return errors.New("another `latem secrets` command is changing the secrets on this machine; " +
				"nothing was changed. Try again when it is done")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
