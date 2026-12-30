// Package dirlock has commands that change one file take turns, also when they
// are two processes. Reading the file, deciding by it and writing it are then
// one step for all of them, and of two changes neither is lost.
package dirlock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// errHeld is a lock that another process has.
var errHeld = errors.New("the lock is held")

// Do runs fn while it holds the lock at path, a file that holds nothing. It
// waits as long as wait for whoever has it, and then returns busy. The lock
// goes with the process, however that ends. fn must not take it again.
func Do(ctx context.Context, path string, wait time.Duration, busy error, fn func() error) error {
	// On a new machine this can come before anything else is there.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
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
			return busy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
