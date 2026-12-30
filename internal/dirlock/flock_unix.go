//go:build unix

package dirlock

import (
	"errors"
	"os"
	"syscall"
)

// lockFile takes f's exclusive flock, or says that it is held. It doesn't wait,
// so that the caller can stop waiting.
func lockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errHeld
	}
	return err
}
