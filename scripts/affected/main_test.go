package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// tree is a module with one of each thing a change can touch:
// app imports mid imports leaf, and only toy's tests import leaf.
var tree = map[string]string{
	"go.mod":                      "module example.test/m\n\ngo 1.24\n",
	"README.md":                   "read me\n",
	"tool.cfg":                    "nobody owns this\n",
	"leaf/leaf.go":                "package leaf\n\nconst V = 1\n",
	"leaf/leaf_test.go":           "package leaf\n\nimport \"testing\"\n\nfunc TestV(*testing.T) {}\n",
	"leaf/testdata/deep/in.txt":   "in\n",
	"mid/mid.go":                  "package mid\n\nimport (\n\t_ \"embed\"\n\n\t\"example.test/m/leaf\"\n)\n\n//go:embed sql/*.sql\nvar S string\n\nconst V = leaf.V\n",
	"mid/sql/one.sql":             "select 1\n",
	"mid/mid_test.go":             "package mid\n",
	"app/app.go":                  "package app\n\nimport \"example.test/m/mid\"\n\nconst V = mid.V\n",
	"app/app_test.go":             "package app_test\n",
	"toy/toy.go":                  "package toy\n",
	"toy/toy_test.go":             "package toy_test\n\nimport _ \"example.test/m/leaf\"\n",
	"toy/docker_test.go":          "//go:build integration\n\npackage toy_test\n\nimport _ \"example.test/m/lone\"\n",
	"lone/lone.go":                "package lone\n",
	"lone/lone_test.go":           "package lone\n",
	"e2e/e2e_test.go":             "//go:build integration\n\npackage e2e\n\nimport _ \"example.test/m/app\"\n",
	"cmd/latem/main.go":           "package main\n\nimport _ \"example.test/m/lone\"\n\nfunc main() {}\n",
	"internal/config/c_test.go":   "package config\n",
	"test/invariants/i_test.go":   "package invariants\n",
	"test/scripts/s_test.go":      "package scripts\n",
	"docs/RUNNER_SPEC.md":         "spec\n",
	"scripts/release/build.sh":    "go build\n",
	"scripts/affected/main.go":    "package main\n\nfunc main() {}\n",
	".github/workflows/ci.yml":    "on: push\n",
	"internal/selfupdate/keys.go": "package selfupdate\n",
}

// affected commits a change to tree and returns what a run prints for it.
// An empty body deletes the file.
func affected(t *testing.T, tag string, change map[string]string) (picked, why string) {
	t.Helper()
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@localhost", "-c", "commit.gpgSign=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(files map[string]string) {
		t.Helper()
		for name, body := range files {
			name = filepath.Join(root, name)
			if body == "" {
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	git("init", "-q", "-b", "main")
	write(tree)
	git("add", ".")
	git("commit", "-q", "-m", "before")
	git("checkout", "-q", "-b", "change")
	write(change)
	git("add", "-A")
	git("commit", "-q", "-m", "after")

	// main moves on, and what it gains is not this change's.
	git("checkout", "-q", "main")
	write(map[string]string{"lone/lone.go": "package lone\n\nconst Moved = true\n"})
	git("commit", "-q", "-a", "-m", "main moves")
	git("checkout", "-q", "change")

	var stdout, stderr bytes.Buffer
	run(root, tag, "main", &stdout, &stderr)
	return strings.Join(strings.Fields(stdout.String()), " "), stderr.String()
}

func TestAChangePicksTheTestsThatCanSeeIt(t *testing.T) {
	const all = "./..."
	for name, c := range map[string]struct {
		tag    string
		change map[string]string
		want   string
	}{
		"a package, everything above it, and a package whose tests alone import it": {
			change: map[string]string{"leaf/leaf.go": "package leaf\n\nconst V = 2\n"},
			want:   "./app ./leaf ./mid ./test/invariants ./toy"},
		"a package nothing imports": {
			change: map[string]string{"app/app.go": "package app\n"},
			want:   "./app ./test/invariants"},
		"a test file reaches no importer": {
			change: map[string]string{"leaf/leaf_test.go": "package leaf\n"},
			want:   "./leaf ./test/invariants"},
		"testdata is its package's tests'": {
			change: map[string]string{"leaf/testdata/deep/in.txt": "changed\n"},
			want:   "./leaf"},
		"an embedded file is code": {
			change: map[string]string{"mid/sql/one.sql": "select 2\n"},
			want:   "./app ./mid"},
		"and so is one that was deleted": {
			change: map[string]string{"mid/sql/one.sql": "", "mid/sql/two.sql": "select 2\n"},
			want:   "./app ./mid"},
		"an embedded Go file is its own package's too": {
			change: map[string]string{"mid/sql/gen/gen.go": "package gen\n", "mid/sql/gen/gen_test.go": "package gen\n",
				"mid/mid_test.go": "package mid\n\nimport _ \"embed\"\n\n//go:embed sql/gen/gen.go\nvar G string\n"},
			want: "./mid ./mid/sql/gen ./test/invariants"},
		"what a script builds counts as imported": {
			change: map[string]string{"cmd/latem/main.go": "package main\n\nfunc main() {}\n"},
			want:   "./test/invariants ./test/scripts"},
		"a shell script": {
			change: map[string]string{"scripts/release/build.sh": "go build ./...\n"},
			want:   "./test/scripts"},
		"docs that no test reads": {
			change: map[string]string{"README.md": "again\n", "docs/new.html": "<p>\n"},
			want:   ""},
		"docs that a test reads": {
			change: map[string]string{"docs/RUNNER_SPEC.md": "amended\n"},
			want:   "./internal/config"},
		"a new package, and the one that now imports it": {
			change: map[string]string{
				"fresh/fresh.go": "package fresh\n", "fresh/fresh_test.go": "package fresh\n",
				"app/app.go": "package app\n\nimport _ \"example.test/m/fresh\"\n"},
			want: "./app ./fresh ./test/invariants"},
		"a renamed file leaves a package too": {
			change: map[string]string{"toy/toy.go": "", "toy/gone.go": "package toy\n", "leaf/toy.go": "package leaf\n"},
			want:   "./app ./leaf ./mid ./test/invariants ./toy"},
		"tests that need a tag, without it": {
			change: map[string]string{"e2e/e2e_test.go": "//go:build integration\n\npackage e2e\n"},
			want:   "./test/invariants"},

		"go.mod":                     {change: map[string]string{"go.mod": "module example.test/m\n\ngo 1.25\n"}, want: all},
		"a workflow":                 {change: map[string]string{".github/workflows/ci.yml": "on: pull_request\n"}, want: all},
		"this program":               {change: map[string]string{"scripts/affected/main.go": "package main\n"}, want: all},
		"a file nobody owns":         {change: map[string]string{"tool.cfg": "changed\n"}, want: all},
		"a deleted package":          {change: map[string]string{"app/app.go": "", "app/app_test.go": ""}, want: all},
		"a package that cannot list": {change: map[string]string{"app/app.go": "package app\n\nimport _ \"example.test/m/nowhere\"\n"}, want: all},

		"with the tag, only packages that have such tests": {
			tag: "integration", change: map[string]string{"leaf/leaf.go": "package leaf\n\nconst V = 2\n"},
			want: "./e2e ./toy"},
		"with the tag, what only the tagged tests import": {
			tag: "integration", change: map[string]string{"lone/lone.go": "package lone\n\nconst V = 2\n"},
			want: "./toy"},
		"with the tag, a change no such test reaches": {
			tag: "integration", change: map[string]string{"lone/lone_test.go": "package lone\n\nconst V = 2\n"},
			want: ""},
		"with the tag, everything is still only those": {
			tag: "integration", change: map[string]string{"go.mod": "module example.test/m\n\ngo 1.25\n"},
			want: "./e2e ./toy"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, why := affected(t, c.tag, c.change)
			if got != c.want {
				t.Errorf("picked %q, want %q\n%s", got, c.want, why)
			}
			if c.want == all && !strings.Contains(why, "testing everything: ") {
				t.Errorf("no reason given: %q", why)
			}
		})
	}
}

// A shallow clone without the base must not read as a change to nothing.
func TestABaseThatIsNotThereTestsEverything(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"", "no-such-revision"} {
		var stdout, stderr bytes.Buffer
		run(root, "", base, &stdout, &stderr)
		if stdout.String() != "./...\n" {
			t.Errorf("base %q: picked %q\n%s", base, stdout.String(), stderr.String())
		}
	}
}

// The one mistake that would go unseen on a pull request: a test that starts
// reading a file elsewhere in the repository, which no import shows. It has to
// spell a path that climbs out of its package, or look for the module's root.
func TestEveryTestThatReadsOutsideItsPackageHasARule(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	// What git tracks, not what is on this disk: bin/ is there after a build.
	tracked, err := output(root, "git", "ls-files", "-z")
	if err != nil {
		t.Fatal(err)
	}
	here := map[string]bool{}
	for _, f := range strings.Split(string(tracked), "\x00") {
		for ; f != "." && f != ""; f = path.Dir(f) {
			here[f] = true
		}
	}
	found := map[string][]string{}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || p != root && strings.HasPrefix(d.Name(), ".")) {
			return fs.SkipDir
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		dir, err := filepath.Rel(root, filepath.Dir(p))
		if err != nil {
			return err
		}
		dir = filepath.ToSlash(dir)
		outside, err := readsOutside(here, dir, p)
		found[dir] = append(found[dir], outside...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"internal/config", "test/invariants", "test/scripts"} {
		if len(found[dir]) == 0 {
			t.Errorf("found nothing that %s reads outside itself, so this test finds nothing", dir)
		}
	}
	// Climbing paths that are fixtures: they name a real file by chance.
	fixtures := []string{"internal/source: README.md", "internal/artifact: internal/secrets"}
	for dir, files := range found {
		for _, f := range files {
			if slices.Contains(fixtures, dir+": "+f) {
				continue
			}
			// This file climbs out to look, and reads what every package's rule is about.
			if dir == "scripts/affected" || under(f, ".github") {
				continue
			}
			if !slices.ContainsFunc(readers, func(r reader) bool { return r.dir == dir && (f == "." || r.reads(f)) }) {
				t.Errorf("the tests of %s read %s, and no rule in readers says so", dir, f)
			}
		}
	}
	for _, r := range readers {
		for _, dir := range append([]string{r.dir}, r.builds...) {
			if files, _ := filepath.Glob(filepath.Join(root, dir, "*.go")); len(files) == 0 {
				t.Errorf("readers names %s, which is not a package", dir)
			}
		}
	}
}

// readsOutside returns the paths in this repository, but not in dir, that a
// test file spells: "../../docs/x", or "..", "..", "docs", "x" as arguments.
// The directories above dir do not count: a test of path checks names them all.
// A file that declares moduleRoot reads ".".
func readsOutside(here map[string]bool, dir, file string) ([]string, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []string
	try := func(parts ...string) {
		if p := path.Join(parts...); p == ".." || strings.HasPrefix(p, "../") {
			p = path.Join(dir, p)
			if here[p] && !under(dir, p) {
				out = append(out, p)
			}
		}
	}
	ast.Inspect(parsed, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if n.Name.Name == "moduleRoot" {
				out = append(out, ".")
			}
		case *ast.BasicLit:
			if s, err := strconv.Unquote(n.Value); err == nil && n.Kind == token.STRING {
				try(s)
			}
		case *ast.CallExpr:
			var parts []string
			for _, a := range n.Args {
				lit, ok := a.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					break
				}
				s, _ := strconv.Unquote(lit.Value)
				parts = append(parts, s)
			}
			if len(parts) > 1 {
				try(parts...)
			}
		}
		return true
	})
	return out, nil
}
