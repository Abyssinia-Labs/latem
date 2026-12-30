package native

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
)

func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	// #nosec G306 -- a program has to be one to run
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// A127: the machine's tools answer as a step finds them, at this moment, each
// in its own environment and the job's folder.
func TestAskTools(t *testing.T) {
	t.Setenv("LATEM_LEAKS", "yes")
	bin, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	bun := script(t, bin, "bun", `echo "1.4.5 $ONLY_BUN $PWD [$LATEM_LEAKS]"`)
	broken := script(t, bin, "node", `echo 26.4.0; exit 1`)
	skipped := script(t, bin, "python3", `touch "$HOME/ran"`)
	loud := script(t, bin, "ruby", `i=0; while [ $i -lt 2000 ]; do echo "a line of it"; i=$((i+1)); done`)
	e, err := New(Options{EnvFileDir: t.TempDir(), PathPrepend: []string{bin}, Env: map[string]string{"PATH": "/usr/bin:/bin", "HOME": home}})
	if err != nil {
		t.Fatal(err)
	}
	work, err = filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	queries := []executor.ToolQuery{
		{Program: "bun", Args: []string{"--version"}, Env: map[string]string{"ONLY_BUN": "x"}, Dir: work},
		{Program: "node", Args: []string{"--version"}, Dir: work},
		{Program: "no-such-tool-of-latems", Args: []string{"--version"}, Dir: work},
		{Program: "python3", Dir: work, Skip: func(path string) bool { return path == skipped }},
		{Program: "ruby", Dir: work},
	}
	ask := func(login bool) []executor.ToolAnswer { return e.AskTools(t.Context(), login, queries) }
	got := ask(false)
	for i, want := range []executor.ToolAnswer{{Path: bun, Said: "1.4.5 x " + work + " []"}, {Path: broken}, {}, {Path: skipped}} {
		if got[i] != want {
			t.Errorf("%s: %+v, want %+v", queries[i].Program, got[i], want)
		}
	}
	if got[4].Path != loud || len(got[4].Said) == 0 || len(got[4].Said) > toolOutput {
		t.Errorf("a loud tool kept %d bytes", len(got[4].Said))
	}
	if _, err := os.Stat(filepath.Join(home, "ran")); err == nil {
		t.Error("a skipped program was run")
	}

	// The next job asks again.
	script(t, bin, "bun", "echo 1.5.0")
	if got := ask(false); got[0].Said != "1.5.0" {
		t.Errorf("after an upgrade: %+v", got[0])
	}
	// A jobs.yaml step runs in a login shell, where a profile has its say, and
	// may print.
	other := t.TempDir()
	mine := script(t, other, "bun", "echo 9.9.9")
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("echo welcome\nPATH="+other+":$PATH\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ask(true); got[0] != (executor.ToolAnswer{Path: mine, Said: "9.9.9"}) {
		t.Errorf("in a login shell: %+v", got[0])
	}
	if got := ask(false); got[0].Path != bun {
		t.Errorf("in GitHub's shell: %+v", got[0])
	}
}

// A job whose repository has another Node in front starts its actions with
// the one the machine has.
func TestExec_AnActionKeepsTheMachinesNode(t *testing.T) {
	repo, machine := t.TempDir(), t.TempDir()
	script(t, repo, "node", "echo repository")
	own := script(t, machine, "node", "echo machine")
	for want, env := range map[string]map[string]string{"machine\n": {workflow.ActionNodeVar: own}, "repository\n": nil} {
		e, ws := live(t, executor.Spec{PathPrepend: []string{repo}, Env: env}, Options{})
		if err := os.MkdirAll(filepath.Join(ws, "act"), 0o700); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		res, err := e.Exec(t.Context(), executor.Step{Run: workflow.NodeRun, Shell: executor.ShellGitHubBash,
			Env: map[string]string{"GHA_ACTION_DIR": "act", "GHA_ACTION_ENTRY": "index.js"}}, &out, io.Discard)
		if err != nil || res.ExitCode != 0 || out.String() != want {
			t.Errorf("%v, exit %d, %q; want %q", err, res.ExitCode, out.String(), want)
		}
	}
}
