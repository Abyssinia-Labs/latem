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
	// Out takes what the installers print, and Note the lines latem says.
	Out  io.Writer
	Note func(format string, args ...any)
}

// Func serves a [Request]. It returns one result for each tool, in the order
// they were taken, and the error of Allowed or Start, or of ctx, when that ended it.
type Func func(ctx context.Context, r Request) ([]protocol.ToolResult, error)
