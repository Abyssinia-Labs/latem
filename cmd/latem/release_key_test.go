package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

const (
	askedForKey   = "public key: "
	askedForStart = "type its first four characters: "
	fixPattern    = "*-incident-fix-*"
)

func fingerprintOf(t *testing.T, publicKey string) string {
	t.Helper()
	k, err := release.ParseKey(publicKey, release.DefaultOrigin)
	if err != nil {
		t.Fatal(err)
	}
	return k.Fingerprint()
}

// pinning is a person who pastes key and types start.
func pinning(key, start string) terminalSession {
	return terminalSession{prompt: askedForKey, answer: key, later: []terminalAnswer{{askedForStart, start}}}
}

func TestReleaseKey_APersonPinsItAtATerminalAfterComparingTheFingerprint(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	reloads := noAgentRunning(t)
	key := releasetest.New(t).PublicKey()
	shown := fingerprintOf(t, key)

	screen, stderr, err := atTerminal(t, pinning(key, strings.ToLower(shown[:4])), "release-key", "set", "--config-dir", dir)
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, screen, stderr)
	}
	lacks(t, screen, "fingerprint  "+shown, "https://gatherd.dev", "Copy its public key from Gatherd")
	lacks(t, stderr, "pinned "+shown, "no repository needs a release yet")
	if got, want := loadConfigIn(t, dir).ReleaseKey, (config.ReleaseKey{PublicKey: key, Origin: release.DefaultOrigin}); got != want {
		t.Errorf("release_key = %+v, want %+v", got, want)
	}
	if !strings.Contains(readConfigFile(t, dir), "# The operator's own note") || *reloads != 1 {
		t.Errorf("the rest of the file changed, or %d reloads", *reloads)
	}

	// Anybody may look at it: it is public.
	out, err := latemIn(t, dir, "", "release-key", "show")
	if err != nil {
		t.Fatal(err)
	}
	lacks(t, out, shown, key, release.DefaultOrigin)

	// The same again asks nothing more, and another says what it replaces.
	_, stderr, err = atTerminal(t, terminalSession{prompt: askedForKey, answer: key}, "release-key", "set", "--config-dir", dir)
	if err != nil || !strings.Contains(stderr, "pinned already") {
		t.Errorf("again: %v\n%s", err, stderr)
	}
	other := releasetest.New(t).PublicKey()
	screen, _, err = atTerminal(t, pinning(other, fingerprintOf(t, other)[:4]), "release-key", "set", "--config-dir", dir)
	if err != nil || loadConfigIn(t, dir).ReleaseKey.PublicKey != other {
		t.Fatalf("another: %v\n%s", err, screen)
	}
	lacks(t, screen, "replaces     "+shown)
	if n := strings.Count(readConfigFile(t, dir), "[release_key]"); n != 1 {
		t.Errorf("%d [release_key] tables", n)
	}
}

// The question names the key that this one replaces, so it is about no other.
func TestReleaseKey_ReplacesOnlyTheOneItShowed(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	key, during := releasetest.New(t).PublicKey(), baseConfig+pinnedKey(t)
	s := pinning(key, fingerprintOf(t, key)[:4])
	// The first question comes after the config was read.
	s.meanwhile = func() { writeConfigFile(t, dir, during) }
	if _, _, err := atTerminal(t, s, "release-key", "set", "--config-dir", dir); err == nil || readConfigFile(t, dir) != during {
		t.Errorf("another one was pinned meanwhile: %v\n%s", err, readConfigFile(t, dir))
	}
}

// It says that the key is pinned only of the file as it is once the key was
// given.
func TestReleaseKey_IsNotPinnedAlreadyOnceItWasRemoved(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	dir := configDirWith(t, baseConfig+"\n[release_key]\npublic_key = \""+key+"\"\norigin = \""+release.DefaultOrigin+"\"\n")
	noAgentRunning(t)
	s := terminalSession{prompt: askedForKey, answer: key, meanwhile: func() { writeConfigFile(t, dir, baseConfig) }}
	_, stderr, err := atTerminal(t, s, "release-key", "set", "--config-dir", dir)
	if err == nil || !strings.Contains(err.Error(), "nothing was pinned") || strings.Contains(stderr, "pinned already") || readConfigFile(t, dir) != baseConfig {
		t.Errorf("%v\n%s", err, stderr)
	}
}

func TestReleaseKey_PinsNothingUnlessThePersonTypedHowItBegins(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	key := releasetest.New(t).PublicKey()
	start := fingerprintOf(t, key)[:4]
	for name, s := range map[string]terminalSession{
		"no key":                      {prompt: askedForKey, answer: ""},
		"a fingerprint, and no key":   {prompt: askedForKey, answer: fingerprintOf(t, key)},
		"another padding":             {prompt: askedForKey, answer: key + "="},
		"enter":                       pinning(key, ""),
		"yes":                         pinning(key, "y"),
		"other characters":            pinning(key, "ZZZZ"),
		"typed before it was shown":   pinning(key+"\n"+start, ""),
		"the whole of it, unhyphened": pinning(key, strings.ReplaceAll(fingerprintOf(t, key), "-", "")),
	} {
		screen, _, err := atTerminal(t, s, "release-key", "set", "--config-dir", dir)
		if exitCode(err) != ExitFailure || !strings.Contains(err.Error(), "nothing was pinned") {
			t.Errorf("%s: exit %d (%v)\n%s", name, exitCode(err), err, screen)
		}
		if readConfigFile(t, dir) != baseConfig {
			t.Fatalf("%s: it wrote:\n%s", name, readConfigFile(t, dir))
		}
	}
}

func TestReleaseKey_TakesNoPageThatIsNotAnOrigin(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	key := releasetest.New(t).PublicKey()
	for _, origin := range []string{"http://gatherd.dev", "https://gatherd.dev/", "gatherd.dev", "https://Gatherd.dev"} {
		_, _, err := atTerminal(t, terminalSession{prompt: askedForKey, answer: key}, "release-key", "set", "--origin", origin, "--config-dir", dir)
		if err == nil || !strings.Contains(err.Error(), "is not one") || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%s: %v", origin, err)
		}
	}
	if _, _, err := atTerminal(t, pinning(key, fingerprintOf(t, key)[:4]), "release-key", "set", "--origin", "https://gatherd.example", "--config-dir", dir); err != nil {
		t.Fatal(err)
	}
	if got := loadConfigIn(t, dir).ReleaseKey.Origin; got != "https://gatherd.example" {
		t.Errorf("origin = %q", got)
	}
}

// Taking trust away needs nobody, also from a config that no longer loads.
func TestReleaseKey_IsRemovedWithoutATerminal(t *testing.T) {
	pinned := baseConfig + "\n[release_key]\npublic_key = \"" + releasetest.New(t).PublicKey() + "\"\norigin = \"https://gatherd.dev\"\n"
	noAgentRunning(t)
	for name, body := range map[string]string{
		"pinned":       pinned,
		"a broken one": strings.Replace(pinned, `origin = "https://`, `origin = "http://`, 1),
	} {
		dir := configDirWith(t, body)
		out, err := latemIn(t, dir, "", "release-key", "remove")
		if err != nil || strings.Contains(readConfigFile(t, dir), "release_key") {
			t.Fatalf("%s: %v\n%s\n%s", name, err, out, readConfigFile(t, dir))
		}
		lacks(t, out, "every release is refused from now on")
		out, err = latemIn(t, dir, "", "release-key", "remove")
		if err != nil || !strings.Contains(out, "no passkey was pinned in") {
			t.Errorf("%s, twice: %v\n%s", name, err, out)
		}
	}

	// A form the editor leaves alone is not reported as gone.
	inline := "release_key = { public_key = \"" + releasetest.New(t).PublicKey() + "\", origin = \"https://gatherd.dev\" }\n" + baseConfig
	dir := configDirWith(t, inline)
	if out, err := latemIn(t, dir, "", "release-key", "remove"); err == nil || !strings.Contains(err.Error(), "still pinned") {
		t.Errorf("inline: %v\n%s", err, out)
	}
}

// Whatever is not a person at this terminal changes neither setting.
func TestReleaseSettings_OnlyAPersonAtATerminalWritesThem(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	for _, args := range [][]string{
		{"release-key", "set"},
		{"repo", "release-refs", "app", fixPattern},
		{"repo", "release-refs", "app", "--off"},
		{"release-setup", "me/app", "production", "--key", releasetest.New(t).PublicKey()},
	} {
		out, err := latemIn(t, dir, releasetest.New(t).PublicKey()+"\ny\n", args...)
		if exitCode(err) != ExitNoTerminal || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%v: exit %d (%v), or it wrote\n%s", args, exitCode(err), err, out)
			continue
		}
		lacks(t, err.Error(), "needs a person at a terminal", "latem "+strings.Join(args[:2], " "), "An agent cannot")
	}
	for _, tool := range mcpTools() {
		if text := strings.ToLower(tool.name + tool.description); strings.Contains(text, "release_refs") || strings.Contains(text, "release-key") || strings.Contains(text, "release-setup") {
			t.Errorf("latem mcp's %s speaks of a release setting", tool.name)
		}
	}
}

func TestReleaseSettings_SetupApplyWritesNeither(t *testing.T) {
	dir, _ := bareMac(t, fstest.MapFS{})
	for _, args := range [][]string{{"go"}, {"--kind", "node"}, {"release-key"}, {"release_refs"}, {"docker"}} {
		_, _, _ = applyIn(t, dir, args...)
		if body := readConfigFile(t, dir); strings.Contains(body, "release_") {
			t.Fatalf("latem setup apply %q wrote:\n%s", args, body)
		}
	}
}

// Another machine's yes is not this one's.
func TestReleaseSettings_LikeCopiesNeither(t *testing.T) {
	fakeSetup(t, true)
	fakeStores(t, false)
	noAgentRunning(t)
	dir := filepath.Join(privateTempDir(t), "fresh")
	like := filepath.Join(t.TempDir(), "studio.toml")
	body := baseConfig + "\n[release_key]\npublic_key = \"" + releasetest.New(t).PublicKey() +
		"\"\norigin = \"https://gatherd.dev\"\n\n[actions]\nrequire_pinned = false\n"
	body = strings.Replace(body, `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\nrelease_refs = [\"x-*\"]", 1)
	if err := os.WriteFile(like, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := latemIn(t, dir, "", "setup", "--no-register", "--no-service", "--like", like); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if body := readConfigFile(t, dir); strings.Contains(body, "release_") {
		t.Errorf("--like copied one:\n%s", body)
	}
}
