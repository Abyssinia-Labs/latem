// Command affected prints the packages whose tests a change can reach, so that
// a pull request runs those and not every test in the module.
//
//	go run ./scripts/affected [-tag TAG] [BASE]
//
// It compares HEAD with where it left BASE, and prints one package a line for
// `go test`: nothing when no test can see the change, and ./... when it cannot
// tell. With no BASE it cannot tell. The reason goes to stderr.
//
// With -tag the build tag is on, and only packages with tests which that tag
// turns on are printed, whether or not the change can be told.
//
// What a test depends on is what `go list` says it imports, plus what [readers]
// says it opens. A miss is possible, so CI still tests everything on main.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// reader is a package whose tests look at files that no import leads to.
type reader struct {
	dir string
	// reads reports whether the tests open the file.
	reads func(file string) bool
	// builds are commands the tests compile, and so depend on as an import.
	builds []string
	// alone means that no other test opens these files, so a change to one that
	// belongs to no package is still a change this program can tell.
	alone bool
}

// readers is every package whose tests read outside their own directory.
// .github needs no entry: a change there runs everything.
// TestEveryTestThatReadsOutsideItsPackageHasARule finds one that is missing.
var readers = []reader{
	// The scan for shell invocations parses every Go file in the module.
	{dir: "test/invariants", reads: func(f string) bool { return strings.HasSuffix(f, ".go") }},
	// The pipefail scan reads every shell script, wherever it is, and
	// build.sh compiles latem.
	{dir: "test/scripts", builds: []string{"cmd/latem"}, alone: true, reads: func(f string) bool {
		return strings.HasSuffix(f, ".sh") || under(f, "scripts") || under(f, "examples") || under(f, "images")
	}},
	// install.sh carries the key that selfupdate embeds.
	{dir: "test/scripts", reads: func(f string) bool { return f == "internal/selfupdate/trusted.pub" }},
	// The reference config in §8 is parsed.
	{dir: "internal/config", reads: func(f string) bool { return f == "docs/RUNNER_SPEC.md" }},
}

func main() {
	tag := flag.String("tag", "", "build `tag` to turn on, printing only packages with tests that need it")
	flag.Parse()
	if flag.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "usage: affected [-tag TAG] [BASE]")
		os.Exit(2)
	}
	root, err := output(".", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		fmt.Fprintln(os.Stderr, "affected:", err)
		os.Exit(1)
	}
	run(strings.TrimSpace(string(root)), *tag, flag.Arg(0), os.Stdout, os.Stderr)
}

// run prints what to test in the module at root.
func run(root, tag, base string, stdout, stderr io.Writer) {
	m, err := list(root, tag)
	if err != nil {
		// Nothing below can be trusted, and `go test ./...` reports the reason.
		_, _ = fmt.Fprintf(stderr, "affected: testing everything: %v\n", err)
		_, _ = fmt.Fprintln(stdout, "./...")
		return
	}
	picked, err := m.changedSince(base)
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(stderr, "affected: the change reaches the tests of %d of %d packages\n", len(picked), len(m.tests))
	case tag == "":
		_, _ = fmt.Fprintf(stderr, "affected: testing everything: %v\n", err)
		_, _ = fmt.Fprintln(stdout, "./...")
		return
	default:
		_, _ = fmt.Fprintf(stderr, "affected: testing everything that needs the %s tag: %v\n", tag, err)
		picked = m.tests
	}
	for _, dir := range slices.Sorted(maps.Keys(picked)) {
		if tag == "" || m.needsTag(dir) {
			_, _ = fmt.Fprintln(stdout, "./"+dir)
		}
	}
}

// module is what `go list` says of the module under one set of build tags.
// Packages are named by their directory, relative to the root.
type module struct {
	root, tag string
	// pkgs is every package.
	pkgs map[string]*pkg
	// tests holds, for each package that has tests, every package of this
	// module that its test binary is built from.
	tests map[string]map[string]bool
}

type pkg struct {
	ImportPath, ForTest string
	Module              *struct{ Path string }
	Deps                []string
	EmbedPatterns       []string
	TestEmbedPatterns   []string
	XTestEmbedPatterns  []string
	TestGoFiles         []string
	XTestGoFiles        []string
}

func list(root, tag string) (*module, error) {
	out, err := output(root, "go", "list", "-test", "-tags="+tag,
		"-json=ImportPath,ForTest,Module,Deps,EmbedPatterns,TestEmbedPatterns,XTestEmbedPatterns,TestGoFiles,XTestGoFiles", "./...")
	if err != nil {
		return nil, err
	}
	var pkgs []*pkg
	deps := map[string][]string{} // of the test binary, by the package it tests
	modPath := ""
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p pkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("reading go list: %w", err)
		}
		if p.ForTest == "" && p.Module != nil && !strings.HasSuffix(p.ImportPath, ".test") {
			modPath = p.Module.Path
			pkgs = append(pkgs, &p)
		} else if of, ok := strings.CutSuffix(p.ImportPath, ".test"); ok {
			deps[of] = p.Deps
		}
	}
	rel := func(importPath string) (string, bool) {
		if importPath == modPath {
			return ".", true
		}
		return strings.CutPrefix(importPath, modPath+"/")
	}
	m := &module{root: root, tag: tag, pkgs: map[string]*pkg{}, tests: map[string]map[string]bool{}}
	for _, p := range pkgs {
		dir, _ := rel(p.ImportPath)
		m.pkgs[dir] = p
		if deps[p.ImportPath] == nil {
			continue
		}
		m.tests[dir] = map[string]bool{dir: true}
		for _, d := range deps[p.ImportPath] {
			d, _, _ = strings.Cut(d, " ") // "pkg [other.test]", rebuilt for a test
			if d, ok := rel(d); ok {
				m.tests[dir][d] = true
			}
		}
	}
	return m, nil
}

// changedSince returns the packages whose tests can see what HEAD changed since
// it left base, or why that cannot be told.
func (m *module) changedSince(base string) (map[string]map[string]bool, error) {
	if base == "" {
		return nil, errors.New("no base to compare with")
	}
	// Three dots: from the merge base, so what base gained since is not counted.
	// A rename is two files, because the package it left changed too.
	out, err := output(m.root, "git", "diff", "--name-only", "--no-renames", "-z", base+"...HEAD", "--")
	if err != nil {
		return nil, err
	}
	picked := map[string]map[string]bool{}
	code := map[string]bool{} // packages that are different for whoever imports them
	for _, file := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if file == "" {
			continue
		}
		if err := m.place(file, picked, code); err != nil {
			return nil, err
		}
	}
	for dir, deps := range m.tests {
		for dep := range deps {
			if code[dep] {
				picked[dir] = deps
			}
		}
	}
	for _, r := range readers {
		for _, cmd := range r.builds {
			built, err := m.closure(cmd)
			if err != nil {
				return nil, err
			}
			for dep := range built {
				if code[dep] {
					picked[r.dir] = m.tests[r.dir]
				}
			}
		}
	}
	for dir := range picked {
		if m.tests[dir] == nil {
			delete(picked, dir) // no tests, or none under these build tags
		}
	}
	return picked, nil
}

// place adds one changed file to the tests that read it, or to the package it
// is part of.
func (m *module) place(file string, picked map[string]map[string]bool, code map[string]bool) error {
	base := path.Base(file)
	// This program does not choose the tests for a change to itself.
	if base == "go.mod" || base == "go.sum" || under(file, ".github") || under(file, "scripts/affected") {
		return fmt.Errorf("%s changed", file)
	}
	known := false
	for _, r := range readers {
		if r.reads(file) {
			picked[r.dir] = m.tests[r.dir]
			known = known || r.alone
		}
	}

	if dir, inTests := m.embeddedBy(file); dir != "" {
		if inTests {
			picked[dir] = m.tests[dir]
		} else {
			code[dir] = true
		}
		return nil
	}
	if dir, ok := aboveTestdata(file); ok {
		picked[dir] = m.tests[dir]
		return m.hasPackage(file, dir)
	}
	if strings.HasSuffix(file, ".go") {
		dir := path.Dir(file)
		if strings.HasSuffix(file, "_test.go") {
			picked[dir] = m.tests[dir] // nothing can import it
		} else {
			code[dir] = true
		}
		return m.hasPackage(file, dir)
	}
	if known || strings.HasSuffix(file, ".md") || under(file, "docs") || file == "LICENSE" {
		return nil
	}
	return fmt.Errorf("no package owns %s", file)
}

// hasPackage returns an error unless dir holds a package now. One whose every
// file these build tags leave out counts: this run could not test it anyway.
func (m *module) hasPackage(file, dir string) error {
	if m.pkgs[dir] != nil {
		return nil
	}
	ctx := build.Default
	ctx.BuildTags = []string{m.tag}
	_, err := ctx.ImportDir(filepath.Join(m.root, dir), 0)
	var left *build.NoGoError
	if found, _ := filepath.Glob(filepath.Join(m.root, dir, "*.go")); len(found) > 0 && errors.As(err, &left) {
		return nil
	}
	return fmt.Errorf("%s changed, and %s is not a package now", file, dir)
}

// embeddedBy returns the package whose go:embed patterns take the file, and
// whether only its tests do.
func (m *module) embeddedBy(file string) (dir string, inTests bool) {
	for dir, p := range m.pkgs {
		if embeds(dir, p.EmbedPatterns, file) {
			return dir, false
		}
	}
	for dir, p := range m.pkgs {
		if embeds(dir, p.TestEmbedPatterns, file) || embeds(dir, p.XTestEmbedPatterns, file) {
			return dir, true
		}
	}
	return "", false
}

// embeds matches the patterns rather than asking for the files they found,
// which do not include one that was deleted.
func embeds(dir string, patterns []string, file string) bool {
	for _, pattern := range patterns {
		pattern = path.Join(dir, strings.TrimPrefix(pattern, "all:"))
		// A pattern that matches a directory takes everything in it.
		for f := file; f != "."; f = path.Dir(f) {
			if ok, _ := path.Match(pattern, f); ok {
				return true
			}
		}
	}
	return false
}

// closure is every package of this module that a command is built from.
func (m *module) closure(cmd string) (map[string]bool, error) {
	p := m.pkgs[cmd]
	if p == nil {
		return nil, fmt.Errorf("%s is not a package", cmd)
	}
	prefix := strings.TrimSuffix(p.ImportPath, cmd)
	built := map[string]bool{cmd: true}
	for _, d := range p.Deps {
		if d, ok := strings.CutPrefix(d, prefix); ok {
			built[d] = true
		}
	}
	return built, nil
}

// needsTag reports whether the package has a test file that only the tag
// turns on.
func (m *module) needsTag(dir string) bool {
	without := build.Default
	for _, f := range slices.Concat(m.pkgs[dir].TestGoFiles, m.pkgs[dir].XTestGoFiles) {
		// go list ran with the tag, so the file is in the build with it.
		if ok, err := without.MatchFile(filepath.Join(m.root, dir), f); err == nil && !ok {
			return true
		}
	}
	return false
}

func aboveTestdata(file string) (string, bool) {
	parts := strings.Split(file, "/")
	i := slices.Index(parts, "testdata")
	if i < 0 {
		return "", false
	}
	return path.Join(".", path.Join(parts[:i]...)), true
}

func under(file, dir string) bool { return strings.HasPrefix(file, dir+"/") }

func output(dir, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...) //nolint:gosec // go and git, and a revision this repository's CI or a developer names
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}
