package rmtree

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemove_ATreeWithReadOnlyDirectoriesGoesAndWhatItLinksToStays(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	tree := filepath.Join(root, "tree")
	locked := filepath.Join(tree, "mod", "locked")
	for _, d := range []string{outside, locked} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree, "link")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{outside, locked} {
		if err := os.Chmod(d, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	if err := Remove(tree); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Errorf("the tree is still there: %v", err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Errorf("what a link in it named was touched: %v, %v", info, err)
	}
	if err := Remove(tree); err != nil {
		t.Errorf("removing nothing: %v", err)
	}
}
