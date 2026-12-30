package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// An installer gets what it needs and nothing of the agent's.
func TestEnviron_HasNothingOfTheAgents(t *testing.T) {
	t.Setenv("LATEM_SECRET_X", "hunter2")
	t.Setenv("HOMEBREW_GITHUB_API_TOKEN", "hunter2")
	t.Setenv("SOMETHING_ELSE", "hunter2")
	t.Setenv("HTTPS_PROXY", "http://proxy:8080")
	t.Setenv("no_proxy", "localhost")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	b := Brew{Bin: filepath.Join(t.TempDir(), "bin", "brew")}
	settings, err := b.Environ()
	if err != nil {
		t.Fatal(err)
	}
	env := append(Environ(os.Environ(), "/Users/me", "me", "/opt/homebrew/bin:/bin"), settings...)

	// Ask a process, which is what counts.
	var out bytes.Buffer
	if err := Run(t.Context(), "/", []string{"/usr/bin/env"}, env, &out); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := []string{
		"HOME=/Users/me", "USER=me", "PATH=/opt/homebrew/bin:/bin", "LANG=en_US.UTF-8", "TMPDIR=" + tmp,
		"HTTPS_PROXY=http://proxy:8080", "no_proxy=localhost",
		"NONINTERACTIVE=1", "HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_INSTALL_UPGRADE=1",
		"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK=1", "HOMEBREW_NO_INSTALL_CLEANUP=1", "HOMEBREW_NO_AUTOREMOVE=1",
		"HOMEBREW_NO_ENV_HINTS=1", "HOMEBREW_NO_SUDO=1", "HOMEBREW_FORBIDDEN_FORMULAE=",
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("the installer lacks %s", w)
		}
	}
	// The machine running the test may have other proxies set; nothing else.
	for _, g := range got {
		name, _, _ := strings.Cut(g, "=")
		if !slices.Contains(want, g) && !slices.Contains(proxies, strings.ToLower(name)) {
			t.Errorf("the installer has %s, which is on no list", name)
		}
		if strings.Contains(g, "hunter2") {
			t.Errorf("the installer has the agent's %s", name)
		}
	}
}

// cellar makes a prefix whose Cellar has each keg, "name/version", with the
// receipt given.
func cellar(t *testing.T, kegs map[string]string) Brew {
	t.Helper()
	prefix := t.TempDir()
	write(t, filepath.Join(prefix, "bin", "brew"), "#!/bin/sh\n", 0o755)
	for keg, receipt := range kegs {
		dir := filepath.Join(prefix, "Cellar", keg)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if receipt != "" {
			write(t, filepath.Join(dir, "INSTALL_RECEIPT.json"), receipt, 0o644)
		}
	}
	return Brew{Bin: filepath.Join(prefix, "bin", "brew"), Home: t.TempDir(), Etc: t.TempDir(), Listed: []string{"go", "openjdk", "node"}}
}

// What an install nobody typed may not move: the list's tools at any version,
// what the owner installed by name, and what cannot be told.
func TestBrew_Protected(t *testing.T) {
	const asked, needed = `{"installed_on_request":true}`, `{"installed_on_request":false}`
	b := cellar(t, map[string]string{
		"go/1.27.4":          needed, // as someone's dependency: still a tool of the list
		"openjdk@17/17.0.15": needed,
		"postgresql@17/17.2": asked,
		"pcre2/10.45":        needed,
		"icu4c@77/77.1":      needed,
		"both/1.0":           needed,
		"both/2.0":           asked,
		"noreceipt/1.0":      "",
		"broken/1.0":         "{",
		"silent/1.0":         "{}",
	})
	got, err := b.Protected()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"both", "broken", "go", "noreceipt", "openjdk@17", "postgresql@17", "silent"}; !slices.Equal(got, want) {
		t.Errorf("protected %q, want %q", got, want)
	}
	env, err := b.Environ()
	if err != nil || env[len(env)-1] != "HOMEBREW_FORBIDDEN_FORMULAE="+strings.Join(got, " ") {
		t.Errorf("env %q, %v", env, err)
	}

	// A Cellar that is there and cannot be read is no empty one.
	if os.Getuid() != 0 {
		dir := filepath.Join(b.prefix(), "Cellar")
		if err := os.Chmod(dir, 0); err != nil { //nolint:gosec // taking every right away
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(dir, 0o755) }() //nolint:gosec // so that it can be removed
		if _, err := b.Environ(); err == nil {
			t.Error("an unreadable Cellar protected nothing, and was not refused")
		}
	}
}

// A keg-only prefix, as Intel Macs had: the Cellar beside brew's repository.
func TestBrew_CellarInItsRepository(t *testing.T) {
	repo, prefix := t.TempDir(), t.TempDir()
	write(t, filepath.Join(repo, "bin", "brew"), "#!/bin/sh\n", 0o755)
	write(t, filepath.Join(repo, "Cellar", "mine", "1.0", "INSTALL_RECEIPT.json"), `{"installed_on_request":true}`, 0o644)
	if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "bin", "brew"), filepath.Join(prefix, "bin", "brew")); err != nil {
		t.Fatal(err)
	}
	if got, err := (Brew{Bin: filepath.Join(prefix, "bin", "brew")}).Protected(); err != nil || !slices.Equal(got, []string{"mine"}) {
		t.Errorf("protected %q, %v", got, err)
	}
}

// Each of Homebrew's own three files is read over the environment it is given,
// so each stops the install when it undoes a setting.
func TestBrew_CheckFiles(t *testing.T) {
	files := map[string]func(Brew) string{
		"the machine's": func(b Brew) string { return filepath.Join(b.Etc, "homebrew", "brew.env") },
		"the prefix's":  func(b Brew) string { return filepath.Join(b.prefix(), "etc", "homebrew", "brew.env") },
		"the user's":    func(b Brew) string { return filepath.Join(b.Home, ".homebrew", "brew.env") },
	}
	for name, at := range files {
		t.Run(name, func(t *testing.T) {
			b := cellar(t, nil)
			if err := b.CheckFiles(); err != nil {
				t.Fatalf("no file at all: %v", err)
			}
			for _, fine := range []string{
				"# HOMEBREW_NO_AUTO_UPDATE=0\nHOMEBREW_NO_ANALYTICS=1\n",
				"HOMEBREW_NO_AUTO_UPDATE=1\nHOMEBREW_NO_SUDO=1\n",
				"export HOMEBREW_NO_SUDO=\n", // Homebrew skips it: it does not begin with the name
			} {
				write(t, at(b), fine, 0o644)
				if err := b.CheckFiles(); err != nil {
					t.Errorf("%q: %v", fine, err)
				}
			}
			for _, bad := range []string{
				"HOMEBREW_FORBIDDEN_FORMULAE=",
				"HOMEBREW_NO_ANALYTICS=1\nHOMEBREW_FORBIDDEN_FORMULAE=wget",
				"  HOMEBREW_NO_INSTALL_UPGRADE=",
				"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK=\"1\"",
				"HOMEBREW_NO_SUDO=\n",
			} {
				write(t, at(b), bad, 0o644)
				err := b.CheckFiles()
				if err == nil || !strings.Contains(err.Error(), at(b)) || !strings.Contains(err.Error(), "HOMEBREW_") {
					t.Errorf("%q: %v", bad, err)
				}
			}
		})
	}
	// The first two may say where the user's is.
	b, moved := cellar(t, nil), t.TempDir()
	write(t, files["the prefix's"](b), "HOMEBREW_XDG_CONFIG_HOME="+moved+"\n", 0o644)
	write(t, filepath.Join(moved, "homebrew", "brew.env"), "HOMEBREW_NO_SUDO=\n", 0o644)
	if err := b.CheckFiles(); err == nil || !strings.Contains(err.Error(), moved) {
		t.Errorf("the user's file, moved by the prefix's: %v", err)
	}
}

func TestBrew_WhatMoved(t *testing.T) {
	b := cellar(t, map[string]string{"pcre2/10.45": "{}", "pcre2/10.46": "{}", "go/1.27.4": "{}"})
	opt := filepath.Join(b.prefix(), "opt")
	link := func(name, to string) {
		t.Helper()
		_ = os.MkdirAll(opt, 0o755)
		_ = os.Remove(filepath.Join(opt, name))
		if err := os.Symlink("../Cellar/"+to, filepath.Join(opt, name)); err != nil {
			t.Fatal(err)
		}
	}
	link("pcre2", "pcre2/10.45")
	link("go", "go/1.27.4")
	was := b.Versions()
	link("pcre2", "pcre2/10.46")
	link("ripgrep", "ripgrep/15.1")
	if got := Moved(was, b.Versions()); !slices.Equal(got, []string{"pcre2 10.45 → 10.46"}) {
		t.Errorf("moved %q", got)
	}
}

// What Homebrew 7.0.24 prints when it will not touch a package.
func TestRefused(t *testing.T) {
	for printed, want := range map[string]string{
		"Error: The installation of ripgrep has a dependency pcre2\nbut the pcre2 formula was forbidden by you in `HOMEBREW_FORBIDDEN_FORMULAE`.\n": "pcre2",
		"Error: The installation of openjdk@17 was forbidden by you in `HOMEBREW_FORBIDDEN_FORMULAE`.\n":                                            "openjdk@17",
		"Error: No available formula with the name \"x\".\n":                                                                                        "",
	} {
		if got := Refused(printed); got != want {
			t.Errorf("%q: refused %q, want %q", printed, got, want)
		}
	}
}

func TestBrew_Newest(t *testing.T) {
	b := cellar(t, nil)
	write(t, b.Bin, "#!/bin/sh\necho 'Warning: something'\necho '{\"formulae\":[{\"revision\":2,\"versions\":{\"stable\":\"10.46\"}}]}'\n", 0o755)
	if got := b.Newest(t.Context(), "pcre2", nil); got != "10.46_2" {
		t.Errorf("newest %q", got)
	}
	write(t, b.Bin, "#!/bin/sh\nexit 1\n", 0o755)
	if got := b.Newest(t.Context(), "pcre2", nil); got != "" {
		t.Errorf("newest %q of a brew that fails", got)
	}
}

// Stopping an install stops what it started too, and Run returns once all of
// it is gone: also a child that ignores being told.
func TestRun_LeavesNoProcess(t *testing.T) {
	prev := Grace
	Grace = 300 * time.Millisecond
	t.Cleanup(func() { Grace = prev })
	for name, trap := range map[string]string{"told": "", "killed": "trap '' TERM; "} {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			script := trap + "sh -c \"" + trap + "echo \\$\\$ > '" + pidFile + "'; while :; do sleep 0.1; done\" & wait"
			ended := make(chan error, 1)
			go func() {
				ended <- Run(ctx, "/", []string{"/bin/sh", "-c", script}, []string{"PATH=/usr/bin:/bin"}, &bytes.Buffer{})
			}()
			child := 0
			for end := time.Now().Add(10 * time.Second); child == 0; time.Sleep(10 * time.Millisecond) {
				b, _ := os.ReadFile(pidFile) //nolint:gosec // the test's own file
				child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				if time.Now().After(end) {
					t.Fatal("the child never started")
				}
			}
			if syscall.Kill(child, 0) != nil {
				t.Fatal("the child is not running, and this test would see nothing")
			}
			cancel()
			select {
			case err := <-ended:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("err = %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("Run did not return")
			}
			for end := time.Now().Add(2 * time.Second); syscall.Kill(child, 0) == nil; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the installer's child is still running")
				}
			}
		})
	}
}

func TestAcquire_OneAtATime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "install.lock")
	first, err := Acquire(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if l, err := Acquire(over, path, nil); err == nil {
		l.Release()
		t.Fatal("two held it")
	}
	waiting := make(chan struct{})
	got := make(chan *Lock, 1)
	go func() {
		l, err := Acquire(t.Context(), path, func() { close(waiting) })
		if err != nil {
			t.Error(err)
		}
		got <- l
	}()
	<-waiting
	select {
	case <-got:
		t.Fatal("the second did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	first.Release()
	(<-got).Release()
	// Free, and asked with no time left: it is had.
	l, err := Acquire(over, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
	(*Lock)(nil).Release()
}
