package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// realBrew is a Homebrew of the test's own: a copy of the one on this machine
// in a prefix, with a home, a cache and packages, that are made for the test
// and go with it. This machine's own is only read.
func realBrew(t *testing.T) Brew {
	t.Helper()
	if testing.Short() {
		t.Skip("copies a Homebrew and runs it")
	}
	bin, err := exec.LookPath("brew")
	if err != nil {
		t.Skip("no Homebrew here to copy")
	}
	run := func(argv ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).CombinedOutput() //nolint:gosec // the test's own commands
		if err != nil {
			t.Skipf("this machine's Homebrew cannot be copied: %v: %v\n%s", argv, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// Not under /tmp, where Homebrew refuses to be on a Mac; and its real
	// path, which it works out for itself.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	from, prefix, home := run(bin, "--repository"), filepath.Join(root, "brew"), filepath.Join(root, "home")
	run("git", "clone", "--quiet", "--depth", "1", "file://"+from, prefix)
	const ruby = "Library/Homebrew/vendor/portable-ruby"
	if _, err := os.Stat(filepath.Join(from, ruby)); err == nil {
		copyTree := []string{"cp", "-R"}
		if runtime.GOOS == "darwin" {
			copyTree = append(copyTree, "-c")
		}
		run(append(copyTree, filepath.Join(from, ruby), filepath.Join(prefix, ruby))...)
	}
	for _, dir := range []string{home, filepath.Join(root, "tmp"), filepath.Join(prefix, "Cellar")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Its packages are the formulae in its own core tap, and no server's; so
	// nobody has signed for their bottles, which formula makes below.
	write(t, filepath.Join(prefix, "etc", "homebrew", "brew.env"),
		"HOMEBREW_NO_INSTALL_FROM_API=1\nHOMEBREW_NO_ANALYTICS=1\nHOMEBREW_NO_VERIFY_ATTESTATIONS=1\nHOMEBREW_TEMP="+filepath.Join(root, "tmp")+"\n", 0o644)
	return Brew{Bin: filepath.Join(prefix, "bin", "brew"), Home: home, Etc: filepath.Join(root, "etc"), Listed: []string{"latem-listed"}}
}

// formula gives the test's Homebrew a package at a version, with the bottle
// to pour it from: a directory in a tar with its name in it.
func (b Brew) formula(t *testing.T, name, version string, deps ...string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	keg := name + "/" + version + "/"
	receipt := `{"built_as_bottle":true,"poured_from_bottle":false,"runtime_dependencies":[],"source":{"spec":"stable","versions":{"stable":"` + version + `"}}}`
	for _, f := range [][2]string{{"bin/" + name, "#!/bin/sh\necho " + version + "\n"}, {"INSTALL_RECEIPT.json", receipt}} {
		if err := tw.WriteHeader(&tar.Header{Name: keg + f[0], Mode: 0o755, Size: int64(len(f[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(f[1]))
	}
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	at := filepath.Join(b.Home, "bottles")
	write(t, filepath.Join(at, name+"-"+version+".all.bottle.tar.gz"), buf.String(), 0o644)

	class := ""
	for _, part := range strings.Split(name, "-") {
		class += strings.ToUpper(part[:1]) + part[1:]
	}
	rb := fmt.Sprintf(`class %s < Formula
  desc "Made for a test"
  homepage "https://example.invalid/"
  url "file://%s/none-%s.tar.gz"
  sha256 "%s"
  license "MIT"
  bottle do
    root_url "file://%s"
    sha256 cellar: :any_skip_relocation, all: "%s"
  end
`, class, at, version, strings.Repeat("0", 64), at, hex.EncodeToString(sum[:]))
	for _, d := range deps {
		rb += "  depends_on \"" + d + "\"\n"
	}
	rb += "end\n"
	write(t, filepath.Join(b.prefix(), "Library/Taps/homebrew/homebrew-core/Formula", name[:1], name+".rb"), rb, 0o644)
}

// The rule everything of A124 about Homebrew rests on, by the real one: a
// package on its forbidden list is neither installed nor upgraded as somebody's
// dependency, and nothing else is touched when it would have been.
func TestHomebrew_MovesNoVersionItsOwnerReliesOn(t *testing.T) {
	b := realBrew(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	base := Environ(os.Environ(), b.Home, me.Username, "/usr/bin:/bin:/usr/sbin:/sbin")
	brew := func(env []string, args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		err := Run(t.Context(), b.Home, append([]string{b.Bin}, args...), append(slices.Clone(base), env...), &out)
		return out.String(), err
	}
	unasked := func(name string) (string, error) {
		t.Helper()
		if err := b.CheckFiles(); err != nil {
			t.Fatal(err)
		}
		env, err := b.Environ()
		if err != nil {
			t.Fatal(err)
		}
		return brew(env, "install", name)
	}

	// The machine as its owner left it: a tool of theirs, a tool of latem's
	// list, and a library that came with one.
	for _, name := range []string{"latem-owned", "latem-listed", "latem-library"} {
		b.formula(t, name, "1.0")
	}
	b.formula(t, "latem-base", "1.0", "latem-listed", "latem-library")
	if out, err := brew(brewSettings, "install", "latem-owned", "latem-base"); err != nil {
		t.Skipf("the copied Homebrew does not install on this machine: %v\n%s", err, out)
	}
	if got, err := b.Protected(); err != nil || !slices.Equal(got, []string{"latem-base", "latem-listed", "latem-owned"}) {
		t.Fatalf("protected %q, %v", got, err)
	}
	was := b.Versions()

	// Each has a newer version now, and something new needs each.
	for _, name := range []string{"owned", "listed", "library"} {
		b.formula(t, "latem-"+name, "2.0")
		b.formula(t, "latem-wants-"+name, "1.0", "latem-"+name)
	}
	for _, name := range []string{"latem-owned", "latem-listed"} {
		out, err := unasked("latem-wants-" + strings.TrimPrefix(name, "latem-"))
		if err == nil {
			t.Errorf("installed over %s:\n%s", name, out)
		}
		if got := Refused(out); got != name {
			t.Errorf("read %q as what it would not move, want %s, from:\n%s", got, name, out)
		}
		if now := b.Versions(); len(Moved(was, now)) != 0 || len(now) != len(was) {
			t.Errorf("a refused install left %v, was %v", now, was)
		}
		if got := b.Newest(t.Context(), name, append(slices.Clone(base), "HOMEBREW_NO_AUTO_UPDATE=1")); got != "2.0" {
			t.Errorf("the version it would have moved %s to: %q", name, got)
		}
	}

	// What only another package needed does move, and is named.
	if out, err := unasked("latem-wants-library"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	now := b.Versions()
	if got := Moved(was, now); !slices.Equal(got, []string{"latem-library 1.0 → 2.0"}) || now["latem-wants-library"] != "1.0" {
		t.Errorf("moved %q, and now %v", got, now)
	}
	if _, err := os.Stat(filepath.Join(b.prefix(), "Cellar", "latem-library", "1.0")); err != nil {
		t.Errorf("the library's old version is gone: %v", err)
	}

	// A tool that is here and outdated is left alone when it is asked for.
	if out, err := unasked("latem-owned"); err != nil && Refused(out) != "latem-owned" {
		t.Errorf("%v\n%s", err, out)
	}
	if got := b.Versions()["latem-owned"]; got != "1.0" {
		t.Errorf("the owner's tool is now %s", got)
	}

	// And the control for the first two: without the list they would move.
	if out, err := brew(brewSettings, "install", "latem-wants-owned"); err != nil || b.Versions()["latem-owned"] != "2.0" {
		t.Errorf("without the list the owner's tool stayed at %s, so this test shows nothing: %v\n%s", b.Versions()["latem-owned"], err, out)
	}
}
