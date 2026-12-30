package source

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// What one sort of run leaves in a file git ignores is there for the next of
// its own sort, and for no other (A130). An earlier latem's workspace, which
// every sort of run built in, is used by none.
func TestWarmCheckout_EachSortOfRunKeepsItsOwnWorkspace(t *testing.T) {
	f := newWarmFixture(t)
	f.up.commit(".gitignore", "out/\n", "ignore")
	sha := f.up.commit("a.txt", "a\n", "a")
	old := filepath.Join(f.root, "warm", "myapp", "linux", "test")
	if err := os.MkdirAll(filepath.Join(old, "tree", "out"), 0o750); err != nil {
		t.Fatal(err)
	}
	mirror := f.fetch()
	build := func(kind sharing.Kind, run string) (left bool) {
		t.Helper()
		ws, _, err := mirror.WarmCheckout(context.Background(), WarmKey{For: kind, Runner: "linux", Job: "test"}, run, "refs/heads/main", sha)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		_, statErr := os.Stat(filepath.Join(ws.Path, "out"))
		if err := os.MkdirAll(filepath.Join(ws.Path, "out"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := ws.Remove(); err != nil {
			t.Fatal(err)
		}
		return statErr == nil
	}
	for _, kind := range sharing.Kinds {
		if build(kind, run1) {
			t.Errorf("the first run of %s found what another sort of run left", kind)
		}
	}
	for _, kind := range sharing.Kinds {
		if !build(kind, run2) {
			t.Errorf("the second run of %s did not find what the first left", kind)
		}
	}

	all, err := f.mgr.ListWarm()
	if err != nil || len(all) != 4 {
		t.Fatalf("ListWarm = %+v, %v; want one of each and the old one", all, err)
	}
	gone, err := f.mgr.RemoveWarm(func(w WarmInfo) bool { return w.For == sharing.Unused })
	if err != nil || len(gone) != 1 || gone[0].Path != old {
		t.Fatalf("RemoveWarm = %+v, %v; want %s", gone, err, old)
	}
	if left, err := f.mgr.PruneWarm(time.Now().Add(-time.Hour)); err != nil || len(left) != 0 {
		t.Errorf("it left %+v to prune, %v", left, err)
	}
	if all, _ := f.mgr.ListWarm(); len(all) != 3 {
		t.Errorf("%d left, want the three in use", len(all))
	}
}

// A runner that keeps one group of caches has its branches' workspaces where
// they always were, and a changes run's apart from them.
func TestWarmCheckout_ARunnerWithOneGroupKeepsItsBranchesWorkspacesWhereTheyWere(t *testing.T) {
	f := newWarmFixture(t)
	sha := f.up.commit("a.txt", "a\n", "a")
	mirror := f.fetch()
	for kind, want := range map[sharing.Kind]string{
		sharing.Branches: filepath.Join(f.root, "warm", "myapp", "linux", "test", "tree"),
		sharing.Changes:  filepath.Join(f.root, "warm", ".changes", "myapp", "linux", "test", "tree"),
	} {
		key := WarmKey{For: kind, OneGroup: true, Runner: "linux", Job: "test"}
		ws, _, err := mirror.WarmCheckout(context.Background(), key, run1, "refs/heads/main", sha)
		if err != nil {
			t.Fatal(err)
		}
		if ws.Path != want {
			t.Errorf("%s builds in %s, want %s", kind, ws.Path, want)
		}
		if err := ws.Remove(); err != nil {
			t.Fatal(err)
		}
	}
}
