package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
	"github.com/Abyssinia-Labs/latem/internal/store"
)

func releaseSetupIn(t *testing.T, s terminalSession, dir string, args ...string) (screen, stderr string, err error) {
	t.Helper()
	return atTerminal(t, s, append([]string{"release-setup", "--config-dir", dir}, args...)...)
}

// comparing is a person who types start once the fingerprint is on the screen.
func comparing(start string) terminalSession {
	return terminalSession{prompt: askedForStart, answer: start}
}

func startOf(t *testing.T, key string) string {
	t.Helper()
	return fingerprintOf(t, key)[:4]
}

func keyTable(key, origin string) string {
	return "\n[release_key]\npublic_key = \"" + key + "\"\norigin = \"" + origin + "\"\n"
}

// withLine is baseConfig with one more line in [repos.app].
func withLine(line string) string {
	return strings.Replace(baseConfig, `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\n"+line, 1)
}

// neverAsked fails when the command asked for the fingerprint.
func neverAsked(t *testing.T, name, screen string) {
	t.Helper()
	if strings.Contains(screen, askedForStart) {
		t.Errorf("%s: it asked:\n%s", name, screen)
	}
}

func TestReleaseSetup_WritesBothOnceTheFingerprintIsCompared(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	reloads := noAgentRunning(t)
	key := releasetest.New(t).PublicKey()

	screen, stderr, err := releaseSetupIn(t, comparing(strings.ToLower(startOf(t, key))), dir, "Me/App", "production", "--key", key)
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, screen, stderr)
	}
	question, _, _ := strings.Cut(screen, askedForStart)
	lacks(t, question, "machine      test", "repository   me/app, repos.app", "environment  production", "passkey      new here",
		"fingerprint  "+fingerprintOf(t, key), "signs on     https://gatherd.dev", "each push to main", "can deploy on this machine",
		"Nothing else here needs a release", "Return alone cancels")
	lacks(t, stderr, "pinned "+fingerprintOf(t, key), "wrote release_environments of repos.app: production")

	cfg := loadConfigIn(t, dir)
	if want := (config.ReleaseKey{PublicKey: key, Origin: release.DefaultOrigin}); cfg.ReleaseKey != want || !cfg.NeedsRelease("me/app", "production") {
		t.Errorf("release_key = %+v, the list = %q", cfg.ReleaseKey, cfg.Repos["app"].ReleaseEnvironments)
	}
	if !strings.Contains(readConfigFile(t, dir), "# The operator's own note") || *reloads != 1 {
		t.Errorf("the rest of the file changed, or %d reloads", *reloads)
	}

	// The same again asks nothing, in another spelling too, and still has the
	// agent read the file.
	before := readConfigFile(t, dir)
	for _, environment := range []string{"production", "PRODUCTION"} {
		screen, stderr, err = releaseSetupIn(t, terminalSession{}, dir, "me/app", environment, "--key", key)
		if err != nil || !strings.Contains(stderr, "nothing was changed") || readConfigFile(t, dir) != before {
			t.Errorf("again, as %s: %v\n%s", environment, err, stderr)
		}
		neverAsked(t, environment, screen)
	}
	if *reloads != 3 {
		t.Errorf("%d reloads", *reloads)
	}
}

func TestReleaseSetup_AddsOnlyWhatIsMissing(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	pin := keyTable(key, release.DefaultOrigin)
	for name, c := range map[string]struct {
		before          string
		shows           []string
		pinned, written bool
		want            []string
	}{
		"the key is pinned": {baseConfig + pin,
			[]string{"passkey      pinned here already", "Nothing else here"}, false, true, []string{"production"}},
		"another environment is listed": {withLine(`release_environments = ["store"]`) + pin,
			[]string{"pinned here already", "me/app    environments store"}, false, true, []string{"store", "production"}},
		"the environment is listed": {withLine(`release_environments = ["Production"]`),
			[]string{"passkey      new here", "production (needs a release already)"}, true, false, []string{"Production"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := configDirWith(t, c.before)
			noAgentRunning(t)
			// It is a change either way, so Return leaves the file alone.
			if _, _, err := releaseSetupIn(t, comparing(""), dir, "me/app", "production", "--key", key); err == nil || readConfigFile(t, dir) != c.before {
				t.Fatalf("Return: %v, or it wrote", err)
			}
			screen, stderr, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "production", "--key", key)
			if err != nil {
				t.Fatalf("%v\n%s\n%s", err, screen, stderr)
			}
			lacks(t, screen, c.shows...)
			if strings.Contains(stderr, "pinned ") != c.pinned || strings.Contains(stderr, "wrote ") != c.written {
				t.Errorf("it says:\n%s", stderr)
			}
			cfg := loadConfigIn(t, dir)
			if got := cfg.Repos["app"].ReleaseEnvironments; !slices.Equal(got, c.want) || cfg.ReleaseKey.PublicKey != key {
				t.Errorf("the list = %q, want %q; release_key = %+v", got, c.want, cfg.ReleaseKey)
			}
		})
	}
}

// Whoever pins a key gives it all that waits for one here, so that is said
// before the question.
func TestReleaseSetup_SaysWhatElseThePasskeyDecides(t *testing.T) {
	body := withLine(`release_refs = ["`+fixPattern+`"]`) + `
[repos.shop]
url = "https://github.com/me/shop"
allowed_refs = ["main"]
release_environments = ["store", "production"]
`
	key := releasetest.New(t).PublicKey()
	noAgentRunning(t)
	for name, before := range map[string]string{"new here": body, "pinned here already": body + keyTable(key, release.DefaultOrigin)} {
		dir := configDirWith(t, before)
		screen, _, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "production", "--key", key)
		if err != nil {
			t.Fatal(err)
		}
		question, _, _ := strings.Cut(screen, askedForStart)
		lacks(t, question, name, "repos.app    "+fixPattern, "me/shop    environments store, production")
		if strings.Contains(screen, "Nothing else here") {
			t.Errorf("%s:\n%s", name, screen)
		}
		cfg := loadConfigIn(t, dir)
		if !slices.Equal(cfg.Repos["shop"].ReleaseEnvironments, []string{"store", "production"}) || !slices.Equal(cfg.Repos["app"].ReleaseRefs, []string{fixPattern}) {
			t.Errorf("%s: it changed another rule: %+v, %+v", name, cfg.Repos["shop"], cfg.Repos["app"])
		}
	}
}

func TestReleaseSetup_WritesNothingUnlessThePersonTypedHowItBegins(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	key := releasetest.New(t).PublicKey()
	start := startOf(t, key)
	for name, s := range map[string]terminalSession{
		"return":                    comparing(""),
		"yes":                       comparing("y"),
		"other characters":          comparing("ZZZZ"),
		"typed before it was shown": {typeAhead: start, prompt: askedForStart, answer: ""},
	} {
		screen, _, err := releaseSetupIn(t, s, dir, "me/app", "production", "--key", key)
		if exitCode(err) != ExitFailure || !strings.Contains(err.Error(), "nothing was written") {
			t.Errorf("%s: exit %d (%v)\n%s", name, exitCode(err), err, screen)
		}
		if readConfigFile(t, dir) != baseConfig {
			t.Fatalf("%s: it wrote:\n%s", name, readConfigFile(t, dir))
		}
	}
}

func TestReleaseSetup_StopsWhereItWouldHaveToDoMoreThanAdd(t *testing.T) {
	key, other := releasetest.New(t).PublicKey(), releasetest.New(t).PublicKey()
	elsewhere := strings.Replace(baseConfig, "https://github.com/me/app.git", "/srv/git/app.git", 1)
	noAgentRunning(t)
	for name, c := range map[string]struct {
		before, repository string
		says               []string
	}{
		"another key": {baseConfig + keyTable(other, release.DefaultOrigin), "me/app",
			[]string{fingerprintOf(t, other), fingerprintOf(t, key), "never replaces one", "latem release-key show", releaseKeySetCommand}},
		// Also when nothing would be left to add.
		"another key, and the environment": {withLine(`release_environments = ["production"]`) + keyTable(other, release.DefaultOrigin), "me/app",
			[]string{"never replaces one"}},
		"the key on another page": {baseConfig + keyTable(key, "https://gatherd.example"), "me/app",
			[]string{"on https://gatherd.example", "on https://gatherd.dev", releaseKeySetCommand}},
		"a repository that isn't here": {baseConfig, "me/shop",
			[]string{"doesn't build me/shop", "latem repo add me/shop"}},
		"one under another URL": {elsewhere, "me/app",
			[]string{"doesn't build me/app", `github = "me/app"`}},
	} {
		dir := configDirWith(t, c.before)
		screen, _, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, c.repository, "production", "--key", key)
		if exitCode(err) != ExitFailure || readConfigFile(t, dir) != c.before {
			t.Errorf("%s: exit %d (%v), or it wrote", name, exitCode(err), err)
			continue
		}
		neverAsked(t, name, screen)
		lacks(t, err.Error(), append(c.says, "nothing was written")...)
	}
}

func TestReleaseSetup_RefusesWhatIsNoSetup(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	key := releasetest.New(t).PublicKey()
	for name, c := range map[string]struct {
		args []string
		says string
	}{
		"no key":                     {[]string{"me/app", "production"}, "--key"},
		"a fingerprint for a key":    {[]string{"me/app", "production", "--key", fingerprintOf(t, key)}, "--key: "},
		"a key cut short":            {[]string{"me/app", "production", "--key", key[:80]}, "--key: "},
		"no environment":             {[]string{"me/app", "--key", key}, "takes exactly 2"},
		"two environments":           {[]string{"me/app", "production", "store", "--key", key}, "takes exactly 2"},
		"an empty environment":       {[]string{"me/app", " ", "--key", key}, "empty name"},
		"a name that does not show":  {[]string{"me/app", "prod\u200bction", "--key", key}, `prod\u200bction`},
		"a key of config.toml's own": {[]string{"app", "production", "--key", key}, "owner/name"},
	} {
		_, _, err := releaseSetupIn(t, terminalSession{}, dir, c.args...)
		if exitCode(err) != ExitUsage || !strings.Contains(err.Error(), c.says) || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%s: exit %d (%v)", name, exitCode(err), err)
		}
	}
}

// The list goes by a wider rule than the eye, and the screen says which name
// that comes to.
func TestReleaseSetup_ShowsTheNameThatIsCompared(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	key := releasetest.New(t).PublicKey()
	screen, _, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "Prod EU", "--key", key)
	if err != nil {
		t.Fatal(err)
	}
	lacks(t, screen, "environment  Prod EU, compared here as prod_eu")
	if got := loadConfigIn(t, dir).Repos["app"].ReleaseEnvironments; !slices.Equal(got, []string{"Prod EU"}) {
		t.Errorf("the list = %q", got)
	}
}

// Without a terminal it says what the person types, whole.
func TestReleaseSetup_WithoutATerminalItNamesTheCommand(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	key := releasetest.New(t).PublicKey()
	_, err := latemIn(t, dir, startOf(t, key)+"\n", "release-setup", "me/app", "Prod EU", "--key", key)
	if exitCode(err) != ExitNoTerminal || readConfigFile(t, dir) != baseConfig {
		t.Fatalf("exit %d (%v), or it wrote", exitCode(err), err)
	}
	lacks(t, err.Error(), "latem release-setup me/app 'Prod EU' --key "+key)
}

// What was compared is about the file as it was shown, all of it.
func TestReleaseSetup_WritesNothingWhenTheConfigChangedWhileItAsked(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	noAgentRunning(t)
	for name, during := range map[string]string{
		"the same key was pinned":  baseConfig + keyTable(key, release.DefaultOrigin),
		"another key was pinned":   baseConfig + pinnedKey(t),
		"another environment":      withLine(`release_environments = ["store"]`),
		"another repository":       strings.Replace(baseConfig, "me/app.git", "me/other.git", 1),
		"another rule for the key": withLine(`release_refs = ["` + fixPattern + `"]`),
		"another name for it":      strings.Replace(baseConfig, `name = "test"`, `name = "studio"`, 1),
		"a file that doesn't load": baseConfig + "\nx = \n",
	} {
		dir := configDirWith(t, baseConfig)
		s := comparing(startOf(t, key))
		s.meanwhile = func() { writeConfigFile(t, dir, during) }
		_, stderr, err := releaseSetupIn(t, s, dir, "me/app", "production", "--key", key)
		if exitCode(err) != ExitFailure || readConfigFile(t, dir) != during || strings.Contains(stderr, "pinned") {
			t.Errorf("%s: exit %d (%v)\n%s", name, exitCode(err), err, readConfigFile(t, dir))
		}
	}
}

// Both settings or neither: what the editor can't add to, and a folder that
// can't be written to, leave the file as it was.
func TestReleaseSetup_WritesBothOrNeither(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	noAgentRunning(t)
	lines := withLine("release_environments = [\n  \"store\",\n]")
	dir := configDirWith(t, lines)
	if _, _, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "production", "--key", key); err == nil ||
		!strings.Contains(err.Error(), "by hand") || readConfigFile(t, dir) != lines {
		t.Errorf("a list on three lines: %v\n%s", err, readConfigFile(t, dir))
	}

	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir = configDirWith(t, baseConfig)
	s := comparing(startOf(t, key))
	s.meanwhile = func() {
		if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // G302: a folder needs its x bit, and this takes w away.
			t.Error(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: as above.
	_, stderr, err := releaseSetupIn(t, s, dir, "me/app", "production", "--key", key)
	if err == nil || readConfigFile(t, dir) != baseConfig || strings.Contains(stderr, "pinned") {
		t.Errorf("a folder nobody writes to: %v\n%s", err, stderr)
	}
}

func TestReleaseSetup_FailsWhileTheRunningAgentHasTheOldSettings(t *testing.T) {
	for name, c := range notTakenBy {
		dir := configDirWith(t, baseConfig)
		fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) { return c.status, c.err })
		key := releasetest.New(t).PublicKey()
		// The second time the file has it already, and that is no success.
		for _, s := range []terminalSession{comparing(startOf(t, key)), {}} {
			_, _, err := releaseSetupIn(t, s, dir, "me/app", "production", "--key", key)
			cfg := loadConfigIn(t, dir)
			if exitCode(err) != ExitFailure || !cfg.NeedsRelease("me/app", "production") || cfg.ReleaseKey.PublicKey != key {
				t.Fatalf("%s: exit %d (%v)", name, exitCode(err), err)
			}
			saysWhatItKnows(t, name, err, c.says)
			lacks(t, err.Error(), filepath.Join(dir, config.FileName), c.do)
		}
		agentTakes(t, dir)
		_, stderr, err := releaseSetupIn(t, terminalSession{}, dir, "me/app", "production", "--key", key)
		if err != nil || !strings.Contains(stderr, "the agent (pid 7) reloaded config.toml") {
			t.Errorf("%s, taken at last: %v\n%s", name, err, stderr)
		}
	}
}

// The command answers for the release settings, and Latem's page for the rest:
// the agent's runners and its connection are from when it started, whatever
// config.toml says of them by now.
func TestReleaseSetup_ClaimsOnlyWhatTheAgentSaid(t *testing.T) {
	remote := baseConfig + "\n[broker.remote]\nenabled = true\nurl = \"wss://latem.example/agent\"\ntoken_file = \"agent.key\"\n"
	noDocker, _, _ := strings.Cut(baseConfig, "\n  [runner.docker]")
	noDocker = strings.Replace(noDocker, `"docker"`, `"native"`, 1)
	for name, c := range map[string]struct {
		body string
		none bool
	}{
		"registered":                {remote, false},
		"on its own":                {baseConfig, false},
		"no docker runner":          {noDocker, false},
		"registered, and none runs": {remote, true},
	} {
		dir := configDirWith(t, c.body)
		if err := os.WriteFile(filepath.Join(dir, "agent.key"), []byte("t"), 0o600); err != nil {
			t.Fatal(err)
		}
		agentTakes(t, dir)
		if c.none {
			noAgentRunning(t)
		}
		key := releasetest.New(t).PublicKey()
		_, stderr, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "production", "--key", key)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		lacks(t, stderr, "check on Latem that this machine is ready")
		if strings.Contains(stderr, "this machine goes by it now") == c.none {
			t.Errorf("%s:\n%s", name, stderr)
		}
		for _, claim := range []string{"no release can run yet", "docker runner here", "Latem shows", "next report"} {
			if strings.Contains(stderr, claim) {
				t.Errorf("%s: it says %q:\n%s", name, claim, stderr)
			}
		}
	}
}

func TestReleaseSetup_SaysWhatIsNotOver(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	if err := databaseIn(t, dir).RecordCleanup(t.Context(), store.OpenCleanup{
		RunID: "r_left", Repo: "app", GitHub: "me/app", Runner: "old-mac", What: "the agent stopped while it ran", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	key := releasetest.New(t).PublicKey()
	_, stderr, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "production", "--key", key)
	if err != nil {
		t.Fatal(err)
	}
	lacks(t, stderr, "r_left on old-mac")

	// A database that can't be read leaves it open, and says no more than that.
	dir = configDirWith(t, baseConfig)
	if err := os.Mkdir(loadConfigIn(t, dir).Paths.DB, 0o700); err != nil {
		t.Fatal(err)
	}
	_, stderr, err = releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "production", "--key", key)
	if err == nil || !strings.Contains(err.Error(), "could not be read") || strings.Contains(err.Error(), "applies") {
		t.Errorf("%v\n%s", err, stderr)
	}
}

// The editor works on lines. A line of a longer value can look like one of
// its own, and then the edit comes to something else than what was agreed to.
func TestReleaseCommands_WriteNothingThatIsNotJustWhatWasAgreedTo(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	vars := "\n[repos.app.vars]\nEXAMPLE = \"\"\"\n"
	inVars := func(lines string) string {
		return strings.Replace(baseConfig, "\n[[runner]]", vars+lines+"\n\"\"\"\n\n[[runner]]", 1)
	}
	head := strings.Replace(baseConfig, "[repos.app]\n", "[repos.app]\nvars.EXAMPLE = \"\"\"\n%\n\"\"\"\n", 1)
	trap := func(line string) string { return strings.Replace(head, "%", line, 1) }
	for name, c := range map[string]struct {
		body string
		s    terminalSession
		args []string
	}{
		"release-setup":                      {trap(`release_environments = ["x"]`), comparing(startOf(t, key)), []string{"release-setup", "me/app", "production", "--key", key}},
		"release-setup, a header in a value": {strings.Replace(baseConfig, "[repos.app]", "[repos.shop]\nurl = \"https://github.com/me/shop\"\nallowed_refs = [\"main\"]\nvars.EXAMPLE = \"\"\"\n[repos.app]\n\"\"\"\n\n[repos.app]", 1), comparing(startOf(t, key)), []string{"release-setup", "me/app", "production", "--key", key}},
		"release-environments":               {trap(`release_environments = ["x"]`), saysYes, []string{"repo", "release-environments", "app", "production"}},
		"release-environments --off": {strings.Replace(trap(`release_environments = ["x"]`), `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\nrelease_environments = [\"production\"]", 1),
			saysYes, []string{"repo", "release-environments", "app", "--off", "production"}},
		"release-refs":       {trap(`release_refs = ["x"]`), saysYes, []string{"repo", "release-refs", "app", fixPattern}},
		"release-key set":    {inVars("[release_key]"), pinning(key, startOf(t, key)), []string{"release-key", "set"}},
		"release-key remove": {inVars("[release_key]\nx"), terminalSession{}, []string{"release-key", "remove"}},
	} {
		dir := configDirWith(t, c.body)
		loadConfigIn(t, dir)
		reloads := noAgentRunning(t)
		screen, stderr, err := atTerminal(t, c.s, append(c.args, "--config-dir", dir)...)
		if exitCode(err) != ExitFailure || readConfigFile(t, dir) != c.body || *reloads != 0 {
			t.Errorf("%s: exit %d (%v), %d reloads\n%s%s\n%s", name, exitCode(err), err, *reloads, screen, stderr, readConfigFile(t, dir))
			continue
		}
		lacks(t, err.Error(), "nothing was written")
	}
}

// A person decides by what the screen says, so a name can't change it.
func TestReleaseQuestions_ShowNamesThatCannotChangeTheScreen(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	body := withLine(`release_environments = ["\rstore", "x\u202Ey", "a, b", "pr\u043Eduction"]`)
	shown := `"\rstore", "x\u202ey", "a, b", "pr\u043eduction"`
	noAgentRunning(t)
	for name, c := range map[string]struct {
		s    terminalSession
		args []string
	}{
		"release-setup":              {comparing(""), []string{"release-setup", "me/app", "production", "--key", key}},
		"release-environments":       {terminalSession{prompt: askedToWrite}, []string{"repo", "release-environments", "app", "production"}},
		"release-environments --off": {terminalSession{prompt: askedToWrite}, []string{"repo", "release-environments", "app", "--off", "store"}},
	} {
		dir := configDirWith(t, body)
		screen, _, err := atTerminal(t, c.s, append(c.args, "--config-dir", dir)...)
		if exitCode(err) != ExitFailure || readConfigFile(t, dir) != body {
			t.Fatalf("%s: exit %d (%v)", name, exitCode(err), err)
		}
		lacks(t, screen, shown)
		if strings.ContainsAny(screen, "\u202e\u043e") || strings.Contains(screen, "\rstore") {
			t.Errorf("%s: a name is on the screen as it is:\n%q", name, screen)
		}
	}
	out, err := latemIn(t, configDirWith(t, body+keyTable(key, release.DefaultOrigin)), "", "release-key", "show")
	if err != nil || !strings.Contains(out, shown) {
		t.Errorf("release-key show: %v\n%s", err, out)
	}
}
