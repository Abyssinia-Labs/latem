//go:build !unix

package main

import "fmt"

// execVault is for macOS and Linux, where Kist is released.
func execVault(path string, _, _ []string) error {
	return fmt.Errorf("Kist runs on macOS and Linux; run %s itself here", path)
}
