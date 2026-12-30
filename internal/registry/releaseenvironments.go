package registry

import (
	"fmt"
	"strings"
)

// MaxReleaseEnvironments and maxEnvironmentName bound a repository's list of
// environments that need a release (A132).
const (
	MaxReleaseEnvironments = 64
	maxEnvironmentName     = 255
)

// FoldEnvironment is an environment's name as the list of environments that
// need a release compares it (A132): "Prod EU" and prod_eu are one. It is
// wider than how secrets are stored, so that no spelling of a name on the list
// is off it. Latem Cloud folds the same way, by the same examples.
//
// Spaces, tabs, CR and LF go from both ends, and no other blank: a name with a
// no-break space at its end is another name. Then every code point but A-Z,
// a-z, 0-9 and _ is one _, and A-Z are lower case.
func FoldEnvironment(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		case r == '_', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, trimEnvironment(name))
}

func trimEnvironment(name string) string { return strings.Trim(name, " \t\r\n") }

// ValidateReleaseEnvironments checks a release_environments list. Two
// spellings of one environment are refused, because taking one away would seem
// to take it off the list.
func ValidateReleaseEnvironments(names []string) error {
	if len(names) > MaxReleaseEnvironments {
		return fmt.Errorf("release_environments has %d names, and takes %d", len(names), MaxReleaseEnvironments)
	}
	seen := map[string]string{}
	for _, n := range names {
		switch {
		case trimEnvironment(n) == "":
			return fmt.Errorf("release_environments contains an empty name")
		case len(n) > maxEnvironmentName:
			return fmt.Errorf("release_environments has a name of %d bytes, and GitHub's have at most %d", len(n), maxEnvironmentName)
		case strings.ContainsFunc(trimEnvironment(n), func(r rune) bool { return r < ' ' || r == 0x7f }):
			return fmt.Errorf("release_environments name %q has a control character", n)
		}
		if other, ok := seen[FoldEnvironment(n)]; ok {
			return fmt.Errorf("release_environments has %q and %q, which are one environment here", other, n)
		}
		seen[FoldEnvironment(n)] = n
	}
	return nil
}
