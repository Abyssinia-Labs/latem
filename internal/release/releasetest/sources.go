package releasetest

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Who says what a released job reads, as A129's table has it.
const (
	Signed  = "Signed"
	Machine = "This machine"
	Outside = "From outside, and nobody signed it"
)

var quotedName = regexp.MustCompile("`([^`]+)`")

// Sources reads that table out of docs/RUNNER_SPEC.md: for each variable and
// context, who says it. The table is what an owner is told, so it is what the
// tests hold the code to.
func Sources(t testing.TB) map[string]string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		if dir == filepath.Dir(dir) {
			t.Fatal("this test runs outside latem's module")
		}
		dir = filepath.Dir(dir)
	}
	spec, err := os.ReadFile(filepath.Join(dir, "docs", "RUNNER_SPEC.md")) //nolint:gosec // the repository's own page
	if err != nil {
		t.Fatal(err)
	}
	_, table, ok := strings.Cut(string(spec), "| Who says it | What |\n")
	if !ok {
		t.Fatal("A129 has no table of who says what a released job reads")
	}
	table, _, _ = strings.Cut(table, "\n\n")
	out := map[string]string{}
	for _, who := range []string{Signed, Machine, Outside} {
		_, row, ok := strings.Cut(table, "| **"+who+"**")
		if !ok {
			t.Fatalf("A129's table has no row %q", who)
		}
		row, _, _ = strings.Cut(row, "\n")
		for _, m := range quotedName.FindAllStringSubmatch(row, -1) {
			if other, twice := out[m[1]]; twice {
				t.Errorf("A129's table has %s in two rows: %s, and %s", m[1], other, who)
			}
			out[m[1]] = who
		}
	}
	return out
}
