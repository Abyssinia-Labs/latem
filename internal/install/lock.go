package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// Lock is the machine's install lock, held.
type Lock struct{ f *os.File }

// poll is how often a held lock is asked for again.
const poll = 250 * time.Millisecond

// ErrBusy: another install had the lock for as long as this one would wait.
var ErrBusy = errors.New("another install is running on this machine")

// Acquire takes the lock at path, waiting for as long as ctx lets it. waiting
// is told once if somebody else holds it. The kernel lets go of it when its
// holder dies, so there is no stale one.
func Acquire(ctx context.Context, path string, waiting func()) (*Lock, error) {
	// #nosec G304 -- <config dir>/install.lock.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("the install lock: %w", err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &Lock{f: f}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("locking %s: %w", path, err)
		}
		if waiting != nil {
			waiting()
			waiting = nil
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("%w: %w", ErrBusy, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// Release gives the lock back. A nil Lock holds nothing.
func (l *Lock) Release() {
	if l != nil && l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}
