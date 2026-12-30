// Package install is how latem runs an install that nobody at this machine
// typed (A124): the lock that keeps two from running at once, a process that
// is stopped as a whole, an environment made for it with nothing of the
// agent's, and the rules that keep Homebrew from moving what its owner relies
// on.
//
// What is installed, and with which command, is internal/tools' list. This
// package decides neither; it takes an argv and never a shell (INV-3).
package install

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Request asks for tools by the names of internal/tools' list.
//
// It is the whole of what may be asked by something other than a person at
// this machine, and every rule of A124 about such an install is kept by
// whatever serves it. Who may ask, and how often, is the caller's: Start is
// where it says no.
type Request struct {
	// Tools are the names, each on the list.
	Tools []string
	// Allowed is asked before each tool is looked at, and Start right before the first command or download of a tool,
	// with the lock held, and never for one that is here already. An error
	// of either ends the request: that tool and every one after it are not
	// tried.
	Allowed func(ctx context.Context) error
	Start   func(ctx context.Context, tool string) error
	// LockWait is how long to wait for another install to end. Zero is for
	// as long as the tool itself may take.
	LockWait time.Duration

	// Targets are what else an exact version has to be able to compile for,
	// by the tool's name: a Rust toolchain's targets. The store takes only
	// what is named like one.
	Targets map[string][]string
	// Held is asked with the lock held, before anything is asked of a maker
	// or started, and after a wait for another install: whoever asks looks
	// once more. [ErrHere] says the tool is here now, and any other error that
	// this tool is not to be tried, which leaves the others. Nil asks nothing.
	Held func(ctx context.Context, tool string) error
	// Begins is told of each tool before it, and Ended after it, with the lock
	// still held where it was taken. Either may be nil.
	Begins func(tool string)
	Ended  func(Outcome)
	// Out takes what the installers print, and Note the lines latem says.
	Out  io.Writer
	Note func(format string, args ...any)
}

// ErrHere is Held's answer for a tool that needs no install any more.
var ErrHere = errors.New("it is here now")

// Outcome is what came of one tool, with what the log says of it.
type Outcome struct {
	protocol.ToolResult
	// Why it is not here, or is a person's to finish, and Todo the commands
	// for that person to type. A command's own words can be in Why.
	Why  string
	Todo []string
	// Busy: another install ran for the whole of Request.LockWait.
	Busy bool
}

// Func serves a [Request]. It returns one result for each tool, in the order
// they were taken, and the error of Allowed or Start, or of ctx, when that ended it.
type Func func(ctx context.Context, r Request) ([]protocol.ToolResult, error)
