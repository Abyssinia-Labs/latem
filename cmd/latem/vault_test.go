package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fakeVaultDir is a directory holding an executable script for each name.
func fakeVaultDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		script := "#!/bin/sh\necho \"" + n + " $*\"\n"
		if err := os.WriteFile(filepath.Join(dir, n), []byte(script), 0o755); err != nil { // #nosec G306 -- a test's program
			t.Fatal(err)
		}
	}
	return dir
}

// executeCommand runs latem with args, as it is typed.
func executeCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCommand()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

// onlyIn makes the vault be looked for in dirs alone, whatever this machine
// has installed, and records what would be run instead of running it.
func onlyIn(t *testing.T, dirs ...string) *[]string {
	t.Helper()
	var ran []string
	oldDirs, oldExec := vaultSearchDirs, vaultExec
	vaultSearchDirs = func([]string) []string { return dirs }
	vaultExec = func(path string, args, _ []string) error {
		ran = append([]string{path}, args...)
		return nil
	}
	t.Cleanup(func() { vaultSearchDirs, vaultExec = oldDirs, oldExec })
	return &ran
}

// A110, A115: `latem vault …` runs kist with the same arguments, flags
// included, and takes none of them for itself, though the old names are
// here too and in an earlier directory.
func TestVault_RunsKistWithEveryArgument(t *testing.T) {
	old := fakeVaultDir(t, "pinkvault", "latem-vault", "openvault")
	dir := fakeVaultDir(t, "kist")
	ran := onlyIn(t, t.TempDir(), old, dir)
	if _, err := executeCommand(t, "vault", "collections", "--json", "--help"); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(dir, "kist"), "collections", "--json", "--help"}; !slices.Equal(*ran, want) {
		t.Errorf("ran %q, want %q", *ran, want)
	}
}

// A110, A113: a machine whose vault is still PinkVault runs pinkvault over
// the older names.
func TestVault_RunsPinkvaultWhenThatIsTheNewest(t *testing.T) {
	dir := fakeVaultDir(t, "pinkvault", "latem-vault", "openvault")
	ran := onlyIn(t, dir)
	if _, err := executeCommand(t, "vault", "list"); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(dir, "pinkvault"), "list"}; !slices.Equal(*ran, want) {
		t.Errorf("ran %q, want %q", *ran, want)
	}
}

// A110: a machine whose vault is still latem-vault runs that (A104).
func TestVault_RunsLatemVaultWhenThatIsTheNewest(t *testing.T) {
	dir := fakeVaultDir(t, "latem-vault", "openvault")
	ran := onlyIn(t, dir)
	if _, err := executeCommand(t, "vault", "list"); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(dir, "latem-vault"), "list"}; !slices.Equal(*ran, want) {
		t.Errorf("ran %q, want %q", *ran, want)
	}
}

// A110: a machine with only the old name runs that (A104).
func TestVault_RunsOpenvaultWhenThatIsAllThereIs(t *testing.T) {
	dir := fakeVaultDir(t, "openvault")
	ran := onlyIn(t, dir)
	if _, err := executeCommand(t, "vault", "--version"); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(dir, "openvault"), "--version"}; !slices.Equal(*ran, want) {
		t.Errorf("ran %q, want %q", *ran, want)
	}
}

// A110: with no vault, it says in one sentence how to install it, and fails.
func TestVault_MissingSaysHowToInstallIt(t *testing.T) {
	ran := onlyIn(t, t.TempDir())
	_, err := executeCommand(t, "vault", "collections")
	if exitCode(err) != ExitFailure || len(*ran) != 0 {
		t.Fatalf("exit %d (%v), ran %q", exitCode(err), err, *ran)
	}
	want := "Kist is not installed here; install it with " +
		"`brew trust --formula abyssinia-labs/tap/pinkvault`, then `brew install abyssinia-labs/tap/pinkvault`."
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
}

// A113, A115: the formula is kist once the Homebrew tap has it, and
// pinkvault until then, read from the tap's checkout beside brew, whether
// brew is the repository's own (Apple silicon) or a link to it (Intel macOS,
// Linux). latem-vault is no longer offered, even by a tap from before
// PinkVault 0.7.0.
func TestVaultFormula_KistOnceTheTapHasIt(t *testing.T) {
	if vaultFormula("") != "abyssinia-labs/tap/pinkvault" {
		t.Error("with no brew, want pinkvault")
	}
	prefix := t.TempDir()
	repo := filepath.Join(prefix, "Homebrew")
	brew := filepath.Join(repo, "bin", "brew")
	if err := os.MkdirAll(filepath.Dir(brew), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brew, []byte("#!/bin/sh\n"), 0o755); err != nil { // #nosec G306 -- a test's program
		t.Fatal(err)
	}
	link := filepath.Join(prefix, "bin", "brew")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(brew, link); err != nil {
		t.Fatal(err)
	}
	tap := filepath.Join(repo, "Library", "Taps", "abyssinia-labs", "homebrew-tap")
	formulas := filepath.Join(tap, "Formula")
	if err := os.MkdirAll(formulas, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		when, file, want string
	}{
		{"before PinkVault 0.7.0", filepath.Join(formulas, "latem-vault.rb"), "abyssinia-labs/tap/pinkvault"},
		{"before Kist 0.9.0", filepath.Join(formulas, "pinkvault.rb"), "abyssinia-labs/tap/pinkvault"},
		{"after Kist 0.9.0", filepath.Join(formulas, "kist.rb"), "abyssinia-labs/tap/kist"},
	} {
		if err := os.WriteFile(step.file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, b := range []string{brew, link} {
			if got := vaultFormula(b); got != step.want {
				t.Errorf("%s, %s: %q, want %q", b, step.when, got, step.want)
			}
		}
	}

	// A tap that keeps its formulas at its top, not in Formula/.
	if err := os.Remove(filepath.Join(formulas, "kist.rb")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tap, "kist.rb"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := vaultFormula(link); got != "abyssinia-labs/tap/kist" {
		t.Errorf("kist.rb at the tap's top: %q", got)
	}
}

// A110: the vault's own process is what runs: stdin reaches it, its stdout
// and stderr are the command's, and its exit status is latem's. This runs
// this test binary as latem, with a vault whose script exits 7. The script is
// kist, the newest name, in the first directory looked in, so that a vault
// this machine has in Homebrew's bin is not the one run (A115).
func TestVault_ExecPassesStdioAndTheExitStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("latem vault is for macOS and Linux")
	}
	if os.Getenv("LATEM_TEST_VAULT_EXEC") == "1" {
		os.Args = []string{"latem", "vault", "collections", "--json"}
		os.Exit(run())
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nread line\necho \"out: $* $line\"\necho \"err: $(basename \"$0\")\" >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(dir, "kist"), []byte(script), 0o755); err != nil { // #nosec G306 -- a test's program
		t.Fatal(err)
	}
	home := t.TempDir()
	c := exec.Command(os.Args[0], "-test.run=^TestVault_ExecPassesStdioAndTheExitStatus$") // #nosec G204 -- this test binary
	c.Env = []string{"LATEM_TEST_VAULT_EXEC=1", "PATH=" + dir + ":/usr/bin:/bin", "HOME=" + home,
		"LATEM_CONFIG_DIR=" + filepath.Join(home, ".latem")}
	c.Stdin = strings.NewReader("from stdin\n")
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("exit %v, want 7\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	if got := stdout.String(); got != "out: collections --json from stdin\n" {
		t.Errorf("stdout = %q", got)
	}
	if got := stderr.String(); got != "err: kist\n" {
		t.Errorf("stderr = %q, want the vault's alone", got)
	}
}
