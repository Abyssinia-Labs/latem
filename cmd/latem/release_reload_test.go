package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

const refusedFromNowOn = "every release is refused from now on"

const (
	saysOld     = "does not go by it yet"
	saysNotSure = "not confirmed yet"
)

// notTakenBy are the ways in which nobody can say that the running agent has
// the new settings, and what the person is told: whether it has the old ones,
// which only its own word settles, and what to type.
var notTakenBy = map[string]struct {
	status agent.ReloadStatus
	err    error
	says   string
	do     string
}{
	"refused, and has others": {agent.ReloadStatus{Error: "runner.ios: labels is empty", Release: "another"}, nil, saysOld,
		"runner.ios: labels is empty\nonce config.toml is right, apply this with:\n  latem service reload"},
	"reloaded, and has others": {agent.ReloadStatus{Release: "another"}, nil, saysOld, "latem service reload"},
	"refused, by an older one": {agent.ReloadStatus{Error: "runner.ios: labels is empty"}, nil, saysNotSure,
		"runner.ios: labels is empty\nonce config.toml is right, apply this with:\n  latem service reload"},
	"too old": {agent.ReloadStatus{}, agent.ErrCannotReload, saysNotSure, "latem service restart"},
	"no answer": {agent.ReloadStatus{}, errors.New("signalled and did not report"), saysNotSure,
		"did not report\napply this with:\n  latem service restart\nor see first whether it has it"},
	"not allowed": {agent.ReloadStatus{}, errors.New("operation not permitted"), saysNotSure, "operation not permitted"},
}

// saysWhatItKnows fails unless err claims what c allows it to, and no more.
func saysWhatItKnows(t *testing.T, name string, err error, says string) {
	t.Helper()
	text := err.Error()
	if !strings.Contains(text, " is written, and ") || strings.Contains(text, saysOld) != (says == saysOld) || strings.Contains(text, saysNotSure) != (says == saysNotSure) {
		t.Errorf("%s: it has to say %q, and says:\n%s", name, says, text)
	}
}

func TestReleaseKey_RemovingItFailsWhileTheRunningAgentStillHasIt(t *testing.T) {
	for name, c := range notTakenBy {
		dir := configDirWith(t, baseConfig+pinnedKey(t))
		answer := func(config.Paths) (agent.ReloadStatus, error) { return c.status, c.err }
		fakeReload(t, answer)
		// Typed again, it finds no key in the file, and the agent has it still.
		for _, says := range []string{"removed the pinned passkey from", "no passkey was pinned in"} {
			out, err := latemIn(t, dir, "", "release-key", "remove")
			if exitCode(err) != ExitFailure || strings.Contains(readConfigFile(t, dir), "release_key") {
				t.Fatalf("%s: exit %d (%v)\n%s", name, exitCode(err), err, out)
			}
			lacks(t, out, says)
			saysWhatItKnows(t, name, err, c.says)
			lacks(t, err.Error(), "may still run here", c.do)
			if strings.Contains(out, refusedFromNowOn) {
				t.Errorf("%s: it says that every release is refused:\n%s", name, out)
			}
		}
		fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) { return agent.ReloadStatus{PID: 7}, nil })
		out, err := latemIn(t, dir, "", "release-key", "remove")
		if err != nil {
			t.Fatalf("%s, taken at last: %v", name, err)
		}
		lacks(t, out, "the agent (pid 7) reloaded config.toml", refusedFromNowOn)
	}
}

func TestReleaseKey_PinningAnotherFailsWhileTheRunningAgentHasTheFirst(t *testing.T) {
	for name, c := range notTakenBy {
		dir := configDirWith(t, baseConfig+pinnedKey(t))
		fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) { return c.status, c.err })
		key := releasetest.New(t).PublicKey()
		_, stderr, err := atTerminal(t, pinning(key, fingerprintOf(t, key)[:4]), "release-key", "set", "--config-dir", dir)
		if exitCode(err) != ExitFailure || loadConfigIn(t, dir).ReleaseKey.PublicKey != key {
			t.Fatalf("%s: exit %d (%v)", name, exitCode(err), err)
		}
		lacks(t, stderr, "pinned "+fingerprintOf(t, key))
		saysWhatItKnows(t, name, err, c.says)
		lacks(t, err.Error(), "signed with that one may still run here", c.do)

		// The same key again changes no file, and is no success either.
		_, _, err = atTerminal(t, terminalSession{prompt: askedForKey, answer: key}, "release-key", "set", "--config-dir", dir)
		if exitCode(err) != ExitFailure || !strings.Contains(err.Error(), c.do) {
			t.Errorf("%s, again: exit %d (%v)", name, exitCode(err), err)
		}
	}
}

func TestReleaseRefs_ChangingThemFailsWhileTheRunningAgentHasTheOldOnes(t *testing.T) {
	for name, c := range notTakenBy {
		dir := configDirWith(t, baseConfig)
		fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) { return c.status, c.err })
		for _, args := range [][]string{{fixPattern}, {"--off"}} {
			_, _, err := atTerminal(t, saysYes, append([]string{"repo", "release-refs", "app", "--config-dir", dir}, args...)...)
			if exitCode(err) != ExitFailure || strings.Contains(readConfigFile(t, dir), "release_refs") != (args[0] == fixPattern) {
				t.Fatalf("%s, %v: exit %d (%v)", name, args, exitCode(err), err)
			}
			saysWhatItKnows(t, name, err, c.says)
			lacks(t, err.Error(), c.do)
		}
	}
}

// An older latem starts with neither setting, an empty list among them.
func TestReleaseRefs_OffTakesAnEmptyListOutToo(t *testing.T) {
	dir := configDirWith(t, strings.Replace(baseConfig, `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\nrelease_refs = []", 1))
	noAgentRunning(t)
	if _, _, err := atTerminal(t, saysYes, "repo", "release-refs", "app", "--off", "--config-dir", dir); err != nil {
		t.Fatal(err)
	}
	if got := readConfigFile(t, dir); got != baseConfig {
		t.Errorf("the file is not the one from before release_refs:\n%s", got)
	}
}

func TestReleaseRefs_OffSaysWhatComesFirstWhereNothingElseLetsARefRun(t *testing.T) {
	alone := strings.Replace(baseConfig, `allowed_refs = ["main"]`, `release_refs = ["`+fixPattern+`"]`, 1)
	noAgentRunning(t)
	dir := configDirWith(t, alone)
	_, _, err := atTerminal(t, terminalSession{}, "repo", "release-refs", "app", "--off", "--config-dir", dir)
	if exitCode(err) != ExitFailure || readConfigFile(t, dir) != alone {
		t.Fatalf("exit %d (%v), or it wrote", exitCode(err), err)
	}
	lacks(t, err.Error(), "nothing was written", "under [repos.app]", "require_approval_otherwise = true", "none that an agent writes")

	// Once the person has said it, --off goes through.
	dir = configDirWith(t, strings.Replace(alone, "release_refs", "require_approval_otherwise = true\nrelease_refs", 1))
	if _, _, err := atTerminal(t, saysYes, "repo", "release-refs", "app", "--off", "--config-dir", dir); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readConfigFile(t, dir), "release_refs") {
		t.Error("the line is still there")
	}
}

// The three things that the agent's word can come to, when its first answer
// left it open: it is asked once more, and what it says then is what is said.
func TestReleaseSetup_AsksTheAgentOnceMoreAndSaysWhatItKnows(t *testing.T) {
	lost := errors.New("signalled and did not report")
	type answer struct {
		release string // "file" is what config.toml has
		refused string
		err     error
	}
	for name, c := range map[string]struct {
		answers []answer
		says    string // "" for success
		stderr  []string
	}{
		"has it, and the first answer was lost":  {[]answer{{err: lost}, {release: "file"}}, "", []string{"(pid 7) reloaded config.toml", "this machine goes by it now"}},
		"has it, and refused the second reload":  {[]answer{{err: lost}, {release: "file", refused: "labels is empty"}}, "", []string{"labels is empty", "this machine goes by it now"}},
		"answered a reload from before the edit": {[]answer{{release: "before"}, {release: "file"}}, "", []string{"this machine goes by it now"}},
		"has the old ones":                       {[]answer{{err: lost}, {release: "before", refused: "labels is empty"}}, saysOld, nil},
		"reloaded twice and has others":          {[]answer{{release: "before"}, {release: "before"}}, saysOld, nil},
		"never answered":                         {[]answer{{err: lost}, {err: lost}}, saysNotSure, nil},
		"refused without a word on what it has":  {[]answer{{err: lost}, {refused: "labels is empty"}}, saysNotSure, nil},
	} {
		t.Run(name, func(t *testing.T) {
			dir := configDirWith(t, baseConfig)
			asked := 0
			fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) {
				if asked == len(c.answers) {
					t.Fatal("it asked again")
				}
				a := c.answers[asked]
				asked++
				if a.release == "file" {
					a.release = loadConfigIn(t, dir).ReleaseSettings()
				}
				return agent.ReloadStatus{PID: 7, Error: a.refused, Release: a.release}, a.err
			})
			key := releasetest.New(t).PublicKey()
			_, stderr, err := releaseSetupIn(t, comparing(startOf(t, key)), dir, "me/app", "production", "--key", key)
			if asked != len(c.answers) {
				t.Errorf("it asked %d times", asked)
			}
			if c.says == "" {
				if err != nil {
					t.Fatalf("%v\n%s", err, stderr)
				}
				lacks(t, stderr, c.stderr...)
				return
			}
			if exitCode(err) != ExitFailure || !loadConfigIn(t, dir).NeedsRelease("me/app", "production") || strings.Contains(stderr, "goes by it now") {
				t.Fatalf("exit %d (%v)\n%s", exitCode(err), err, stderr)
			}
			saysWhatItKnows(t, name, err, c.says)
		})
	}
}
