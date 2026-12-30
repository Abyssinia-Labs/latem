package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

const askedToWrite = "Write this to config.toml? [y/N]"

var saysYes = terminalSession{prompt: askedToWrite, answer: "y"}

func pinnedKey(t *testing.T) string {
	return "\n[release_key]\npublic_key = \"" + releasetest.New(t).PublicKey() + "\"\norigin = \"https://gatherd.dev\"\n"
}

func TestReleaseRefs_AreWrittenOnceAPersonSaysYes(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	reloads := noAgentRunning(t)

	for name, s := range map[string]terminalSession{
		"enter":     {prompt: askedToWrite, answer: ""},
		"no":        {prompt: askedToWrite, answer: "n"},
		"too early": {typeAhead: "y", prompt: askedToWrite, answer: ""},
	} {
		_, _, err := atTerminal(t, s, "repo", "release-refs", "app", fixPattern, "--config-dir", dir)
		if exitCode(err) != ExitFailure || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%s: exit %d (%v), or it wrote", name, exitCode(err), err)
		}
	}

	screen, stderr, err := atTerminal(t, saysYes, "repo", "release-refs", "me/app", fixPattern, "agent/*", "--config-dir", dir)
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, screen, stderr)
	}
	cfg := loadConfigIn(t, dir)
	if want := []string{fixPattern, "agent/*"}; !slices.Equal(cfg.Repos["app"].ReleaseRefs, want) || !slices.Equal(cfg.Repos["app"].AllowedRefs, []string{"main"}) {
		t.Errorf("repos.app = %+v", cfg.Repos["app"])
	}
	if *reloads != 1 {
		t.Errorf("%d reloads", *reloads)
	}
	lacks(t, screen, fixPattern+", agent/*", "you sign that job")
	lacks(t, stderr, "wrote release_refs of repos.app", "no release can run yet: no passkey is pinned", releaseKeySetCommand)
}

func TestReleaseRefs_AreNotTakenAwayWithoutAskingEither(t *testing.T) {
	body := strings.Replace(baseConfig, `allowed_refs = ["main"]`, "allowed_refs = [\"main\", \"zen-*\"]\nrelease_refs = [\"*-incident-fix-*\"]", 1) + pinnedKey(t)
	dir := configDirWith(t, body)
	noAgentRunning(t)

	screen, _, err := atTerminal(t, terminalSession{prompt: askedToWrite, answer: ""}, "repo", "release-refs", "app", "--off", "--config-dir", dir)
	if err == nil || readConfigFile(t, dir) != body {
		t.Fatalf("Enter took them away: %v", err)
	}
	lacks(t, screen, "is trusted", "every secret")
	if screen, _, err = atTerminal(t, saysYes, "repo", "release-refs", "app", "--off", "--config-dir", dir); err != nil {
		t.Fatalf("%v\n%s", err, screen)
	}
	if strings.Contains(readConfigFile(t, dir), "release_refs") {
		t.Error("the line is still there")
	}
	if _, stderr, err := atTerminal(t, terminalSession{}, "repo", "release-refs", "app", "--off", "--config-dir", dir); err != nil || !strings.Contains(stderr, "nothing was changed") {
		t.Errorf("twice: %v\n%s", err, stderr)
	}
}

func TestReleaseRefs_RefusesWhatWouldStopMainOrMeanNothing(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	for name, c := range map[string]struct {
		args []string
		code int
		says string
	}{
		"takes in main":     {[]string{"app", "*"}, ExitFailure, "take in main"},
		"main itself":       {[]string{"app", "refs/heads/main"}, ExitFailure, "take in main"},
		"a pull request's":  {[]string{"app", "refs/pull/*/head"}, ExitUsage, "A85"},
		"not a pattern":     {[]string{"app", "fix-["}, ExitUsage, "not a valid glob"},
		"nothing to write":  {[]string{"app"}, ExitUsage, "--off"},
		"patterns and off":  {[]string{"app", "x-*", "--off"}, ExitUsage, "--off"},
		"another machine's": {[]string{"other", "x-*"}, ExitFailure, "no repo"},
	} {
		_, _, err := atTerminal(t, terminalSession{}, append(append([]string{"repo", "release-refs"}, c.args...), "--config-dir", dir)...)
		if exitCode(err) != c.code || !strings.Contains(err.Error(), c.says) || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%s: exit %d (%v)", name, exitCode(err), err)
		}
	}
}

func TestDoctor_SaysWhoseSignatureReleasesAndWhatIsMissing(t *testing.T) {
	withRefs := func(refs string) string {
		return strings.Replace(baseConfig, `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\nrelease_refs = ["+refs+"]", 1)
	}
	native := func(s string) string {
		before, _, _ := strings.Cut(s, "[[runner]]")
		return before + "[[runner]]\nname = \"mac\"\nexecutor = \"native\"\nlabels = [\"macos\"]\n"
	}
	key := pinnedKey(t)
	for name, c := range map[string]struct {
		body  string
		level level
		says  []string
	}{
		"ready":     {withRefs(`"*-fix-*"`) + key, levelPass, []string{"*-fix-*", "signed by "}},
		"no key":    {withRefs(`"*-fix-*"`), levelWarn, []string{"no passkey is pinned", releaseKeySetCommand}},
		"native":    {native(withRefs(`"*-fix-*"`)) + key, levelWarn, []string{"no docker runner here", "add a docker [[runner]]"}},
		"tart":      {strings.Replace(native(withRefs(`"*-fix-*"`)), `executor = "native"`, "executor = \"tart\"\ntart.base_image = \"xcode\"", 1) + key, levelWarn, []string{"no docker runner here", "add a docker [[runner]]"}},
		"over main": {withRefs(`"*"`) + key, levelWarn, []string{"takes in main"}},
		"not GitHub's": {strings.Replace(withRefs(`"*-fix-*"`), "https://github.com/me/app.git", "/srv/git/app.git", 1) + key,
			levelWarn, []string{"name on GitHub", `github = "owner/name"`}},
	} {
		cfg := loadConfigIn(t, configDirWith(t, c.body))
		got := newTestDoctor("linux", t.TempDir(), nil, cfg, nil).checkReleases(t.Context())
		if len(got) != 1 || got[0].Level != c.level {
			t.Errorf("%s: %+v", name, got)
			continue
		}
		lacks(t, strings.Join(slices.Concat([]string{got[0].Detail}, got[0].Fix, got[0].Manual, got[0].Notes), "\n"), c.says...)
		var out strings.Builder
		setupReleases(&out, cfg)
		lacks(t, out.String(), "app: release refs ")
	}
	cfg := loadConfigIn(t, configDirWith(t, baseConfig))
	if got := newTestDoctor("linux", t.TempDir(), nil, cfg, nil).checkReleases(t.Context()); len(got) != 0 {
		t.Errorf("a machine without release_refs has %+v", got)
	}
}

// The patterns replace the whole list, so a yes counts for the one that was
// shown and for no other.
func TestReleaseRefs_AreNotWrittenOverWhatChangedDuringTheQuestion(t *testing.T) {
	const refs = `allowed_refs = ["main"]`
	for name, during := range map[string]string{
		"another list":            refs + "\nrelease_refs = [\"zen-*\"]",
		"another trusted ref":     `allowed_refs = ["main", "agent/*"]`,
		"another repository's":    refs + "\ngithub = \"me/other\"",
		"approval for the others": refs + "\nrequire_approval_otherwise = true",
	} {
		dir := configDirWith(t, baseConfig)
		noAgentRunning(t)
		_, _, err := atTerminal(t, saysYesAfter(t, dir, refs, during), "repo", "release-refs", "app", fixPattern, "--config-dir", dir)
		if err == nil || !strings.Contains(err.Error(), "changed while this asked") ||
			readConfigFile(t, dir) != strings.Replace(baseConfig, refs, during, 1) {
			t.Errorf("%s: %v\n%s", name, err, readConfigFile(t, dir))
		}
	}
}
