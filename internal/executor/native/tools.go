package native

import (
	"bytes"
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
)

var _ executor.ToolAsker = (*Executor)(nil)

const (
	// toolTimeout is how long one tool has to say its version. One that takes
	// longer has none, and is used as it is.
	toolTimeout = 10 * time.Second
	// toolOutput is the most of an answer that is kept.
	toolOutput = 4 << 10

	whereMark = "latem-tool:"
	// whereIs prints where a shell finds each of its arguments. The mark tells
	// its lines from what a profile prints.
	whereIs = `for t in "$@"; do printf '\n` + whereMark + `%s\n' "$(command -v -- "$t")"; done`
)

// AskTools implements [executor.ToolAsker]. The shell and the environment are
// a step's without the job's part of it: the runner's own and the machine's.
// What it finds is run directly, by its path and in no shell.
func (e *Executor) AskTools(ctx context.Context, login bool, queries []executor.ToolQuery) []executor.ToolAnswer {
	out := make([]executor.ToolAnswer, len(queries))
	for i := range out {
		out[i].Unsure = true // until the shell has answered
	}
	if e.shellErr != nil || len(queries) == 0 {
		return out
	}
	env := mergeEnv(baseEnv(), runnerLayer(e.opts.Env, e.opts.PathPrepend, ""))
	argv := []string{"--noprofile", "--norc", "-c", whereIs, "latem"}
	if login {
		argv = []string{"-lc", whereIs, "latem"}
	}
	for _, q := range queries {
		argv = append(argv, q.Program)
	}
	said, _ := capture(ctx, os.TempDir(), env, e.shell, argv...)
	at := 0
	for line := range strings.Lines(said) {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), whereMark); ok && at < len(out) {
			// A shell function or an alias has no path, and cannot be asked.
			if filepath.IsAbs(path) {
				out[at].Path = path
			}
			out[at].Unsure = path != "" && !filepath.IsAbs(path)
			at++
		}
	}
	var wg sync.WaitGroup
	for i, q := range queries {
		path := out[i].Path
		if path == "" || q.Skip != nil && q.Skip(path) {
			continue
		}
		wg.Go(func() {
			all := maps.Clone(env)
			maps.Copy(all, q.Env)
			if text, err := capture(ctx, q.Dir, all, path, q.Args...); err == nil {
				out[i].Said = strings.TrimSpace(text)
			}
		})
	}
	wg.Wait()
	return out
}

// capture runs a program for the first of what it prints.
func capture(ctx context.Context, dir string, env map[string]string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	// #nosec G204 -- argv, no shell: the shell this executor was made with and
	// its constant script, or a program of latem's own list where that found it.
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = dir
	c.Env = buildEnviron(os.Environ(), env)
	c.WaitDelay = time.Second
	var buf head
	c.Stdout = &buf
	err := c.Run()
	return buf.kept.String(), err
}

// head keeps the first toolOutput bytes and drops the rest. The buffer is no
// embedded one: its ReadFrom would take everything.
type head struct{ kept bytes.Buffer }

func (h *head) Write(p []byte) (int, error) {
	if room := toolOutput - h.kept.Len(); room > 0 {
		h.kept.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}
