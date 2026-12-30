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

// notTakenBy are the ways in which a running agent goes on with the config it
// had, and what the person is told to type.
var notTakenBy = map[string]struct {
	status agent.ReloadStatus
	err    error
	do     string
}{
	"refused":     {agent.ReloadStatus{Error: "runner.ios: labels is empty"}, nil, "runner.ios: labels is empty\nonce config.toml is right, apply this with:\n  latem service reload"},
	"too old":     {agent.ReloadStatus{}, agent.ErrCannotReload, "latem service restart"},
	"no answer":   {agent.ReloadStatus{}, errors.New("signalled and did not report"), "did not report\napply this with:\n  latem service restart"},
	"not allowed": {agent.ReloadStatus{}, errors.New("operation not permitted"), "operation not permitted"},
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
			lacks(t, err.Error(), "does not go by it yet", "can still run here", c.do)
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
		lacks(t, err.Error(), "does not go by it yet", "signed with that one can still run here", c.do)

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
			lacks(t, err.Error(), "goes by the release_refs it had", c.do)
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
