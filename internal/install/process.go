package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"
)

// Grace is how long an installer's process group has between SIGTERM and
// SIGKILL, as a step's has (§11).
var Grace = 30 * time.Second

// Run runs one install, argv with env as all of its environment, in dir.
//
// It has no terminal and is in a session of its own, so a sudo that asks for
// a password fails instead of prompting. When ctx ends, the whole process
// group is told to stop, killed after [Grace], and gone when Run returns:
// Homebrew does its work in children, and killing `brew` alone would leave
// them at it.
func Run(ctx context.Context, dir string, argv, env []string, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// #nosec G204 -- argv, no shell; every argv is one of internal/tools'
	// list, or a fix of internal/needs built from it.
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir, c.Env = dir, env
	c.Stdout, c.Stderr = w, w
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Something the installer left running may hold its output open.
	c.WaitDelay = 5 * time.Second
	if err := c.Start(); err != nil {
		return err
	}
	group := c.Process.Pid
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil // it exited 0
		}
		return err
	case <-ctx.Done():
	}

	_ = syscall.Kill(-group, syscall.SIGTERM)
	if !gone(group, Grace) {
		_ = syscall.Kill(-group, syscall.SIGKILL)
		gone(group, 5*time.Second)
	}
	<-done
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("stopped: it took too long")
	}
	return fmt.Errorf("stopped: %w", ctx.Err())
}

// gone waits until a process group has no process, for at most d.
func gone(group int, d time.Duration) bool {
	for end := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(-group, 0) != nil {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}
