// Package rmtree removes a directory tree a build left, whatever modes it left
// in it.
package rmtree

import (
	"io/fs"
	"os"
)

// Remove is os.RemoveAll for a tree which may hold directories a build made
// read-only: Go's module cache does, and so does any `chmod -R a-w`. A first
// failure makes every directory writable and tries once more.
func Remove(path string) error {
	err := os.RemoveAll(path)
	if err == nil {
		return nil
	}
	// Through an os.Root, so a symbolic link a build left cannot turn "make
	// this tree writable" into a chmod of something outside it.
	if root, openErr := os.OpenRoot(path); openErr == nil {
		_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr == nil && d.IsDir() {
				_ = root.Chmod(p, 0o700)
			}
			return nil
		})
		_ = root.Close()
	}
	return os.RemoveAll(path)
}
