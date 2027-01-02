package main

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Abyssinia-Labs/latem/internal/config"
)

// `latem release-key remove` on a config.toml that doesn't load (A137). It
// still takes the key out, and says that it is gone only where that is so.

var (
	// maybeReleaseKey is a line that could pin a key: one that has its name or
	// its part's, in any capitals as the loader takes them, or an escape, which
	// can spell either.
	maybeReleaseKey = regexp.MustCompile(`(?i)release_key|public_key|\\[ux]`)
	// releaseKeyLine is a line of [release_key] as latem writes it or a person
	// would, whose value doesn't go on in the next line.
	releaseKeyLine = regexp.MustCompile(`^\s*([A-Za-z0-9_-]+\s*=.*|#.*)?$`)
)

// unpinUnloadable is body, which doesn't load, without its [release_key], and
// how many tables it took out. left are the lines of what it returns that may
// still pin a key. It fails, and nothing is to be written, where the key can't
// be taken out without touching anything else.
func unpinUnloadable(paths config.Paths, body string) (next string, removed int, left []int, err error) {
	next, removed = removeTables(body, []string{"release_key"})
	var before, after map[string]any
	if _, err := toml.Decode(body, &before); err != nil {
		// Not TOML, so nothing can say what a line is part of.
		if removed > 0 && !plainReleaseKey(body) {
			return "", 0, nil, mayStillBePinned(paths, releaseKeyLines(body))
		}
		return next, removed, releaseKeyLines(next), nil
	}
	maps.DeleteFunc(before, func(k string, _ any) bool { return strings.EqualFold(k, "release_key") })
	if _, err := toml.Decode(next, &after); err != nil || !reflect.DeepEqual(after, before) {
		return "", 0, nil, mayStillBePinned(paths, releaseKeyLines(body))
	}
	return next, removed, nil, nil
}

// plainReleaseKey is whether each [release_key] of body, which is no TOML, is
// a table by its look, and not a text inside a longer value.
func plainReleaseKey(body string) bool {
	lines := splitLines(body)
	for _, b := range tomlBlocks(lines) {
		if !hasPrefix(b.path, []string{"release_key"}) {
			continue
		}
		table := strings.Join(lines[b.start:b.end], "")
		if !strings.HasPrefix(strings.TrimSpace(table), "[release_key]") ||
			// The editor also closes up blank lines, in whatever they are.
			strings.Contains(body, `"""`) || strings.Contains(body, "'''") {
			return false
		}
		for _, line := range lines[b.start+1 : b.end] {
			if !releaseKeyLine.MatchString(strings.TrimRight(line, "\r\n")) {
				return false
			}
		}
	}
	return true
}

// releaseKeyLines are the numbers of the lines that may pin a key.
func releaseKeyLines(body string) []int {
	var found []int
	for i, line := range splitLines(body) {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") && maybeReleaseKey.MatchString(line) {
			found = append(found, i+1)
		}
	}
	return found
}

func mayStillBePinned(paths config.Paths, lines []int) error {
	where := "latem can't say where"
	if len(lines) > 0 {
		where = "look at line " + strings.Trim(strings.ReplaceAll(fmt.Sprint(lines), " ", ", "), "[]")
	}
	return fmt.Errorf("a passkey may still be pinned in %s: the file doesn't load, and latem can't tell (%s).\n"+
		"Take [release_key] out by hand, or put the rest of the file right, then type this again", paths.File, where)
}
