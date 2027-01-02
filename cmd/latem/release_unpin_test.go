package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

// A config.toml that doesn't load can have its key taken out all the same, and
// "no passkey was pinned" is only said of one that has none.
func TestReleaseKey_RemovingItFromAFileThatDoesNotLoad(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	table := keyTable(key, "https://gatherd.dev")
	inline := fmt.Sprintf("release_key = { public_key = %q, origin = \"https://gatherd.dev\" }\n", key)
	const unknown = "no_such_option = true\n"
	// No TOML at all: a value without its end.
	broken := strings.Replace(baseConfig, `allowed_refs = ["main"]`, `allowed_refs = "main`, 1)
	if broken == baseConfig {
		t.Fatal("the config has no such line any more")
	}
	note := "[runner_notes]\ntext = \"\"\"\n[release_key]\nsome words\n[more]\n\"\"\"\n"

	for name, c := range map[string]struct {
		body string
		// gone is what success leaves, and "" for a failure that writes nothing.
		gone, says string
		line       string // the line that the failure names, by what it has
	}{
		"an unknown option":             {unknown + baseConfig + table, unknown + baseConfig, "removed the pinned passkey from", ""},
		"an unknown option, and no key": {unknown + baseConfig, unknown + baseConfig, "no passkey was pinned in", ""},
		"no TOML":                       {broken + table, broken, "removed the pinned passkey from", ""},
		"no TOML, and no key":           {broken, broken, "no passkey was pinned in", ""},
		"no TOML, a comment on it":      {"# release_key goes below\n" + broken, "# release_key goes below\n" + broken, "no passkey was pinned in", ""},

		"inline":                       {unknown + inline + baseConfig, "", "", "release_key = {"},
		"inline, in other capitals":    {unknown + strings.Replace(inline, "release_key", "Release_Key", 1) + baseConfig, "", "", "Release_Key = {"},
		"dotted":                       {unknown + fmt.Sprintf("release_key.public_key = %q\n", key) + baseConfig, "", "", "release_key.public_key"},
		"inline, in no TOML":           {inline + broken, "", "", "release_key = {"},
		"escaped, in no TOML":          {strings.Replace(inline, "release_key", `"release\u005fkey"`, 1) + broken, "", "", `\u005f`},
		"a text that looks like one":   {unknown + baseConfig + "\n" + note + table, "", "", "[release_key]"},
		"the same, in no TOML":         {broken + "\n" + note + table, "", "", "[release_key]"},
		"blank lines in a longer text": {unknown + baseConfig + table + "\n[notes]\ntext = '''\na\n\n\n\nb'''\n", "", "", "[release_key]"},
		"a list that goes on, no TOML": {broken + table + "more = [\n[release_key]\n]\n", "", "", "[release_key]"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := configDirWith(t, c.body)
			noAgentRunning(t)
			out, err := latemIn(t, dir, "", "release-key", "remove")
			got := readConfigFile(t, dir)
			if c.line == "" {
				if err != nil || strings.TrimSpace(got) != strings.TrimSpace(c.gone) || !strings.Contains(out, c.says) {
					t.Errorf("%v\n%s\n%s", err, out, got)
				}
				return
			}
			if exitCode(err) != ExitFailure || got != c.body {
				t.Fatalf("exit %d (%v), or it wrote\n%s\n%s", exitCode(err), err, out, got)
			}
			before, _, _ := strings.Cut(c.body, c.line)
			lacks(t, err.Error(), "a passkey may still be pinned in", fmt.Sprintf("look at line %d", strings.Count(before, "\n")+1))
			if strings.Contains(out, "no passkey was pinned") || strings.Contains(out, refusedFromNowOn) {
				t.Errorf("it says more than it knows:\n%s", out)
			}
		})
	}
}

// What can be taken out is, also where something else may be left.
func TestReleaseKey_TakesOutWhatItCanAndNamesTheRest(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	inline := fmt.Sprintf("release_key = { public_key = %q }\n", key)
	dir := configDirWith(t, inline+baseConfig+keyTable(key, "https://gatherd.dev"))
	noAgentRunning(t)
	out, err := latemIn(t, dir, "", "release-key", "remove")
	if exitCode(err) != ExitFailure || strings.TrimSpace(readConfigFile(t, dir)) != strings.TrimSpace(inline+baseConfig) {
		t.Fatalf("exit %d (%v)\n%s\n%s", exitCode(err), err, out, readConfigFile(t, dir))
	}
	lacks(t, err.Error(), "may still be pinned", "look at line 1)")
}
