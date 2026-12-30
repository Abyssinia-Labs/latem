package executor

import "context"

// ToolQuery is a program whose version is asked, as a step would find it.
type ToolQuery struct {
	Program string
	Args    []string
	// Env is set for this question alone.
	Env map[string]string
	// Dir is where it is asked, a job's workspace: a version manager's shim
	// answers for the directory it is run in, and that is what a step gets.
	Dir string
	// Skip is asked with the program's path before it is run, and leaves it
	// unrun. May be nil.
	Skip func(path string) bool
}

// ToolAnswer is what a step finds: the program's path, "" for none, and the
// first of what it said, "" when it was not run or did not answer.
type ToolAnswer struct {
	Path, Said string
	// Unsure: no path does not mean that there is no such tool. The shell did
	// not answer, or has a function or an alias of that name.
	Unsure bool
}

// ToolAsker is an executor whose steps use the machine's own tools, and which
// can say what they are at this moment (A127). Only native is one: anywhere
// else a job has what its image has. login is whether the job's steps run in a
// login shell (§9), whose profile can put other tools first.
type ToolAsker interface {
	AskTools(ctx context.Context, login bool, queries []ToolQuery) []ToolAnswer
}
