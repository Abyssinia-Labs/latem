package protocol

import (
	"fmt"
	"regexp"
	"slices"
)

// Bounds on a [SetupRequest] (A124).
const (
	// MaxSetupTools is how many tools one setup may name.
	MaxSetupTools = 16
	// MaxToolNameBytes bounds one name.
	MaxToolNameBytes = 40
	// MaxSetupRepoBytes bounds the repository it is said to be for.
	MaxSetupRepoBytes = 140
)

// toolNamePattern has no "/", "@", ":", "+", "=", space or capital, and no
// name starts with "-": what matches cannot be an option, a path, a URL, a tap
// or a package specifier, whatever is done with it.
var toolNamePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z][a-z0-9]*)*(-[0-9]{1,4}(\.[0-9]{1,4}){0,2})?$`)

// repoSlugPattern is GitHub's own characters for owner/name.
var repoSlugPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

// SetupRequest asks for tools by the names in the agent's own list (A124).
//
// It has no field for a command, a package, a source, a version apart from the
// name, an option, a path or a runner. The agent looks each name up in the
// list compiled into it and runs that list's own argv, or refuses the whole
// command; and it refuses every one unless a person at the machine's terminal
// has set [agent] install_tools.
type SetupRequest struct {
	// ID becomes a run id, so it is held to [ValidateID]'s class.
	ID string `json:"id"`
	// Tools are 1 to 16 names, none twice: "go", "jdk-17", "rust-1.100.1".
	Tools []string `json:"tools"`
	// Repo is the repository, owner/name, the owner was looking at. Display
	// only: it may be one this machine does not have.
	Repo string `json:"repo,omitempty"`
	// Origin is display only, as a run's is.
	Origin Origin `json:"origin"`
}

// validate checks a setup's shape. Whether a name is on the list is the
// agent's to say, because an older agent has a shorter one.
func (s SetupRequest) validate() error {
	if err := ValidateID(s.ID); err != nil {
		return fmt.Errorf("protocol: setup id: %w", err)
	}
	switch n := len(s.Tools); {
	case n == 0:
		return fmt.Errorf("protocol: setup %s names no tool", s.ID)
	case n > MaxSetupTools:
		return fmt.Errorf("protocol: setup %s names %d tools, limit %d", s.ID, n, MaxSetupTools)
	}
	for i, name := range s.Tools {
		switch {
		case len(name) > MaxToolNameBytes:
			return fmt.Errorf("protocol: setup %s: a tool's name is %d bytes, limit %d", s.ID, len(name), MaxToolNameBytes)
		case !toolNamePattern.MatchString(name):
			return fmt.Errorf("protocol: setup %s: %q is not the name of a tool", s.ID, name)
		case slices.Contains(s.Tools[:i], name):
			return fmt.Errorf("protocol: setup %s names %s twice", s.ID, name)
		}
	}
	if s.Repo != "" && (len(s.Repo) > MaxSetupRepoBytes || !repoSlugPattern.MatchString(s.Repo)) {
		return fmt.Errorf("protocol: setup %s: repo is not an owner/name of at most %d bytes", s.ID, MaxSetupRepoBytes)
	}
	return nil
}

// NewSetupCommand builds a setup command.
func NewSetupCommand(s SetupRequest) Command {
	return Command{Kind: CommandSetup, Setup: &s}
}

// ToolOutcome is what came of one tool of a setup.
type ToolOutcome string

const (
	// ToolInstalled: this setup installed it, and a step finds it.
	ToolInstalled ToolOutcome = "installed"
	// ToolPresent: it was here already, and nothing was run for it.
	ToolPresent ToolOutcome = "present"
	// ToolYours: its next step is a person's, which the run's log says.
	ToolYours ToolOutcome = "yours"
	// ToolFailed: its install failed, was stopped, or left no tool a step finds.
	ToolFailed ToolOutcome = "failed"
	// ToolNotTried: nothing was started for it.
	ToolNotTried ToolOutcome = "not_tried"
)

// ToolResult is one tool a setup asked for, and what came of it. It carries no
// path and no command: those are in the run's log.
type ToolResult struct {
	Name   string      `json:"name"`
	Result ToolOutcome `json:"result"`
	// Version is what the tool says it is, "1.27.5", when it was asked.
	Version string `json:"version,omitempty"`
}
