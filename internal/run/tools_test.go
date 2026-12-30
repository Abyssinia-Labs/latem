package run

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor/native"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// fakeProgram is a program in dir that says it is version of name.
func fakeProgram(t *testing.T, dir, name, version string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	// #nosec G306 -- a program has to be one to run
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+version+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// aMac is a harness on a native runner whose Homebrew is a folder of its own,
// with the steps really run.
func aMac(t *testing.T) (h *harness, brew string) {
	t.Helper()
	h = newHarness(t)
	h.source.registry = ""
	brew = filepath.Join(h.dir, "brew", "bin")
	h.cfg.Paths.Tools = filepath.Join(h.dir, "tools")
	return h, brew
}

// nativeRunner is a runner whose steps find what the test puts in brew, and
// nothing of the computer that the test runs on: GitHub's have a Go, a Node and
// more in /usr/bin. That folder is replaced by one with the few programs that
// tests' steps use, the shell reads no profile, which would add the computer's
// folders, and no variable says where a tool is.
func (h *harness) nativeRunner(t *testing.T, brew string) {
	t.Helper()
	system := t.TempDir()
	for _, name := range []string{"rm", "sleep", "touch"} {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, filepath.Join(system, name)); err != nil {
			t.Fatal(err)
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(t.TempDir(), "bash")
	script := "#!" + bash + "\nif [ \"$1\" = -lc ]; then shift; set -- --noprofile --norc -c \"$@\"; fi\nexec " + bash + " \"$@\"\n"
	// #nosec G306 -- a program has to be one to run
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"BASH_ENV", "ENV", "JAVA_HOME", "ANDROID_HOME", "ANDROID_SDK_ROOT", "DEVELOPER_DIR", "GOROOT", "GOTOOLCHAIN"} {
		t.Setenv(name, "") // so that it is put back
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	e, err := native.New(native.Options{Shell: shell, EnvFileDir: t.TempDir(), PathPrepend: []string{brew}, Env: map[string]string{"PATH": system}})
	if err != nil {
		t.Fatal(err)
	}
	h.runners = []Runner{{Name: "mac", Labels: []string{"linux"}, Executor: e}}
}

const usesBun = `
on: [workflow_dispatch]
jobs:
  deploy:
    runs-on: [linux]
    steps:
      - run: echo "built with $(bun --version)"
      - run: bun install
`

// job runs one job of a repository with these files at its root, and returns
// its log and what the control plane was told.
func (h *harness) job(t *testing.T, o *Orchestrator, id, body string, files map[string]string) (string, []protocol.ToolVersion) {
	t.Helper()
	h.source.mu.Lock()
	h.source.rootFiles = files
	h.source.mu.Unlock()
	req := h.request("deploy")
	req.ID = id
	r := h.admitAndClaim(o, req)
	h.writeWorkspaceFile(id, ".github/workflows/deploy.yml", body)
	for name, data := range files {
		h.writeWorkspaceFile(id, name, data)
	}
	res, err := o.Execute(t.Context(), r)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	log := h.logContents(id)
	if res.State != protocol.StateSucceeded {
		t.Fatalf("%s/%s (%s)\n%s", res.State, res.ErrorCode, res.ErrorMsg, log)
	}
	// A run does not wait for its reports, so its end says nothing about them.
	var said []protocol.ToolVersion
	waitFor(t, "the running report", func() bool {
		for _, u := range h.broker.updates() {
			if u.runID == id && u.update.State == protocol.StateRunning {
				said = u.update.Versions
				return true
			}
		}
		return false
	})
	return log, said
}

func holds(t *testing.T, log string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(log, w) {
			t.Errorf("the log lacks %q:\n%s", w, log)
		}
	}
}

// LAT-58: a repository that pins Bun 1.3.3 builds with it on a Mac whose
// Homebrew has 1.4.5, another repository on that Mac still gets 1.4.5, a `brew
// upgrade` between two jobs changes neither, and each run says what it used.
func TestExecute_EachRepositoryGetsItsOwnVersion(t *testing.T) {
	h, brew := aMac(t)
	fakeProgram(t, brew, "bun", "1.4.5")
	fakeProgram(t, filepath.Join(h.cfg.Paths.Tools, "bun-1.3.3", "bin"), "bun", "1.3.3")
	h.nativeRunner(t, brew)
	o := h.build()
	pinned := map[string]string{".bun-version": "1.3.3\n"}

	log, said := h.job(t, o, "pinned1", usesBun, pinned)
	holds(t, log, "built with 1.3.3", "Bun 1.3.3, latem's own copy, asked for by .bun-version")
	want := protocol.ToolVersion{Tool: "bun", Used: "1.3.3", From: protocol.FromLatem, Asked: "1.3.3", File: ".bun-version"}
	if !slices.Equal(said, []protocol.ToolVersion{want}) {
		t.Errorf("told %+v, want %+v", said, want)
	}
	log, said = h.job(t, o, "other1", usesBun, nil)
	holds(t, log, "built with 1.4.5", "Bun 1.4.5, the machine's own")
	if want := (protocol.ToolVersion{Tool: "bun", Used: "1.4.5", From: protocol.FromMachine}); !slices.Equal(said, []protocol.ToolVersion{want}) {
		t.Errorf("told %+v, want %+v", said, want)
	}

	fakeProgram(t, brew, "bun", "1.5.0") // brew upgrade
	log, _ = h.job(t, o, "pinned2", usesBun, pinned)
	holds(t, log, "built with 1.3.3", "Bun 1.3.3, latem's own copy")
	// The other repository asks for nothing, so it has what the machine has,
	// and its run says what that is now.
	log, _ = h.job(t, o, "other2", usesBun, nil)
	holds(t, log, "built with 1.5.0", "Bun 1.5.0, the machine's own")
	// One that asks for what Homebrew had gets it still, once latem has it.
	fakeProgram(t, filepath.Join(h.cfg.Paths.Tools, "bun-1.4.5", "bin"), "bun", "1.4.5")
	log, _ = h.job(t, o, "asks", usesBun, map[string]string{"package.json": `{"packageManager":"bun@1.4.5"}`})
	holds(t, log, "built with 1.4.5", "asked for by package.json's packageManager")
}

// It breaks no build: a version that is not here leaves the machine's own,
// and the run says so, with the command.
func TestExecute_AVersionThatIsNotHere(t *testing.T) {
	h, brew := aMac(t)
	fakeProgram(t, brew, "bun", "1.4.5")
	h.nativeRunner(t, brew)
	o := h.build()
	log, said := h.job(t, o, "missing", usesBun, map[string]string{".bun-version": "1.3.3", "package.json": `{"packageManager":"bun@1.3.14"}`})
	holds(t, log, "built with 1.4.5",
		"asked for Bun 1.3.14 (package.json's packageManager), used 1.4.5, the machine's own; `latem setup apply bun-1.3.14` puts it here",
		"package.json's packageManager asks for Bun 1.3.14 and .bun-version for 1.3.3; the first of them decides")
	want := protocol.ToolVersion{Tool: "bun", Used: "1.4.5", From: protocol.FromMachine, Asked: "1.3.14", File: "package.json",
		Differs: true, Install: "bun-1.3.14", OtherFile: ".bun-version", OtherAsked: "1.3.3"}
	if !slices.Equal(said, []protocol.ToolVersion{want}) {
		t.Errorf("told %+v, want %+v", said, want)
	}

	// Text latem cannot read is a file that names no version, and its words
	// are nowhere.
	log, said = h.job(t, o, "odd", usesBun, map[string]string{".bun-version": "1.3.3; touch /tmp/owned"})
	holds(t, log, "built with 1.4.5", ".bun-version names no version latem can read")
	if len(said) != 1 || said[0].Differs || said[0].Asked != "" || strings.Contains(log, "owned") {
		t.Errorf("told %+v\n%s", said, log)
	}
}

// A125's line in config.toml goes on working, and the commit wins over it.
func TestExecute_ConfigTomlAndTheCommit(t *testing.T) {
	h, brew := aMac(t)
	fakeProgram(t, brew, "bun", "1.4.5")
	for _, v := range []string{"1.3.3", "1.3.9"} {
		fakeProgram(t, filepath.Join(h.cfg.Paths.Tools, "bun-"+v, "bin"), "bun", v)
	}
	h.cfg.Repos["app"].Tools = []string{"bun-1.3.9"}
	h.nativeRunner(t, brew)
	o := h.build()
	log, said := h.job(t, o, "config", usesBun, nil)
	holds(t, log, "built with 1.3.9", "Bun 1.3.9, latem's own copy, which config.toml names")
	if len(said) != 1 || said[0].From != protocol.FromConfig {
		t.Errorf("told %+v", said)
	}
	log, _ = h.job(t, o, "commit", usesBun, map[string]string{".bun-version": "1.3.3"})
	holds(t, log, "built with 1.3.3")
	log, _ = h.job(t, o, "stands-in", usesBun, map[string]string{".bun-version": "1.2.0"})
	holds(t, log, "built with 1.3.9", "asked for Bun 1.2.0 (.bun-version), used 1.3.9, latem's own copy, which config.toml names")

	h.cfg.Repos["app"].Tools = []string{"bun-1.1.1"}
	log, _ = h.job(t, o, "gone", usesBun, nil)
	holds(t, log, "built with 1.4.5", "Bun 1.1.1, which config.toml gives this repository, is not on this machine; `latem setup apply bun-1.1.1`")
}

// A job that sets the tool up itself keeps deciding, and a docker runner's
// job has what its image has.
func TestExecute_WhoElseDecides(t *testing.T) {
	h, _ := aMac(t)
	h.exec.name = "native"
	h.runners = []Runner{{Name: "mac", Labels: []string{"linux"}, Executor: h.exec}}
	fakeProgram(t, filepath.Join(h.cfg.Paths.Tools, "bun-1.3.3", "bin"), "bun", "1.3.3")
	pin := map[string]string{".bun-version": "1.3.3"}
	o := h.build()
	h.job(t, o, "plain", usesBun, pin)
	if got := h.env.spec.PathPrepend; len(got) != 1 || !strings.HasSuffix(got[0], "bun-1.3.3/bin") {
		t.Errorf("PathPrepend = %v", got)
	}
	h.exec.name = "docker"
	log, said := h.job(t, o, "docker", usesBun, pin)
	if len(h.env.spec.PathPrepend) != 0 || len(said) != 0 || strings.Contains(log, "1.3.3") {
		t.Errorf("PathPrepend = %v, told %+v", h.env.spec.PathPrepend, said)
	}
}

// A job keeps the exact version it began with, whatever becomes of the line,
// and its actions keep the Node the machine has.
func TestExecute_ALineIsWorkedOutOnce(t *testing.T) {
	h, brew := aMac(t)
	fakeProgram(t, brew, "node", "v26.4.0")
	dir := h.cfg.Paths.Tools
	fakeProgram(t, filepath.Join(dir, "node-22.21.0", "bin"), "node", "v22.21.0")
	if err := os.Symlink("node-22.21.0", filepath.Join(dir, "node-22")); err != nil {
		t.Fatal(err)
	}
	h.nativeRunner(t, brew)
	h.opts.Toolchains = func() *system.Toolchains { return &system.Toolchains{Tools: map[string]bool{"node": true}} }
	o := h.build()
	log, said := h.job(t, o, "line", `
on: [workflow_dispatch]
jobs:
  deploy:
    runs-on: [linux]
    steps:
      - run: |
          rm "`+dir+`/node-22"
          echo "node $(node --version), actions $("$LATEM_ACTION_NODE" --version)"
          node server.js
`, map[string]string{".nvmrc": "22"})
	// The line's link went while the job ran, and the job did not notice.
	holds(t, log, "node v22.21.0, actions v26.4.0", "Node 22.21.0, latem's own copy; .nvmrc asks for 22")
	if len(said) != 1 || said[0].Used != "22.21.0" {
		t.Errorf("told %+v", said)
	}
}

// A job holds its copy for as long as it runs, so that nothing removes it.
func TestTakeTools_HoldsTheCopyUntilTheJobIsOver(t *testing.T) {
	h, brew := aMac(t)
	fakeProgram(t, brew, "bun", "1.4.5")
	fakeProgram(t, filepath.Join(h.cfg.Paths.Tools, "bun-1.3.3", "bin"), "bun", "1.3.3")
	h.nativeRunner(t, brew)
	o := h.build()
	at, going := filepath.Join(h.dir, "at"), filepath.Join(h.dir, "going")
	s := toolstore.Store{Dir: h.cfg.Paths.Tools}
	c, err := tools.Parse("bun-1.3.3")
	if err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	go func() {
		for range 1000 { // ten seconds at most
			if _, err := os.Stat(at); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		removed <- s.Remove(c)
		_ = os.WriteFile(going, nil, 0o600)
	}()
	log, _ := h.job(t, o, "held", `
on: [workflow_dispatch]
jobs:
  deploy:
    runs-on: [linux]
    steps:
      - run: |
          touch "`+at+`"
          i=0; while [ ! -e "`+going+`" ] && [ $i -lt 1000 ]; do sleep 0.01; i=$((i+1)); done
          echo "still $(bun --version)"
`, map[string]string{".bun-version": "1.3.3"})
	holds(t, log, "still 1.3.3")
	if err := <-removed; !errors.Is(err, toolstore.ErrInUse) {
		t.Errorf("removed from under the job: %v", err)
	}
	if err := s.Remove(c); err != nil {
		t.Errorf("after the job: %v", err)
	}
}
