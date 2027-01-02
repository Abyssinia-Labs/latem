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

// agentTakes has an agent that goes by whatever the file in dir has.
func agentTakes(t *testing.T, dir string) {
	t.Helper()
	fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) {
		return agent.ReloadStatus{PID: 7, Release: loadConfigIn(t, dir).ReleaseSettings()}, nil
	})
}

// typing runs a command as [atTerminal] does, but `release-key remove`, which
// needs no terminal, without one: a screen that is closed can lack its end.
func typing(t *testing.T, s terminalSession, dir string, args []string) (screen, stderr string, err error) {
	t.Helper()
	if args[0] == "release-key" && args[1] == "remove" {
		screen, err = latemIn(t, dir, "", args...)
		return screen, "", err
	}
	return atTerminal(t, s, append(args, "--config-dir", dir)...)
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
		agentTakes(t, dir)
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

// The release settings are one thing and the rest of the file another: the
// command fails for the rest, as it always did, and says that the settings are
// in force all the same.
func TestReleaseCommands_FailWhenTheRestOfTheFileWasRefused(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	body := strings.Replace(baseConfig, `allowed_refs = ["main"]`,
		"allowed_refs = [\"main\"]\nrelease_refs = [\""+fixPattern+"\"]\nrelease_environments = [\"production\"]", 1) + keyTable(key, "https://gatherd.dev")
	for name, c := range map[string]struct {
		s    terminalSession
		args []string
	}{
		"release-key remove":         {terminalSession{}, []string{"release-key", "remove"}},
		"release-key set":            {terminalSession{prompt: askedForKey, answer: key}, []string{"release-key", "set"}},
		"release-refs --off":         {saysYes, []string{"repo", "release-refs", "app", "--off"}},
		"release-environments --off": {saysYes, []string{"repo", "release-environments", "app", "--off", "production"}},
		"release-environments":       {saysYes, []string{"repo", "release-environments", "app", "store"}},
		"release-setup":              {comparing(startOf(t, key)), []string{"release-setup", "me/app", "store", "--key", key}},
	} {
		dir := configDirWith(t, body)
		fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) {
			return agent.ReloadStatus{PID: 7, Error: "labels is empty", Release: loadConfigIn(t, dir).ReleaseSettings()}, nil
		})
		screen, stderr, err := typing(t, c.s, dir, c.args)
		if exitCode(err) != ExitFailure {
			t.Errorf("%s: exit %d (%v)", name, exitCode(err), err)
			continue
		}
		lacks(t, err.Error(), "goes by these release settings already", "labels is empty", "latem service reload")
		if strings.Contains(err.Error(), saysOld) || strings.Contains(err.Error(), saysNotSure) || strings.Contains(screen+stderr, refusedFromNowOn) {
			t.Errorf("%s: %v\n%s%s", name, err, screen, stderr)
		}
	}
}

// Another command can change the file between this one's edit and the moment
// the agent reads it. Whoever goes by that then, it is not what was asked for.
func TestReleaseCommands_ClaimNothingOfAFileThatChangedAfterTheEdit(t *testing.T) {
	key, other := releasetest.New(t).PublicKey(), releasetest.New(t).PublicKey()
	pinned := baseConfig + keyTable(key, "https://gatherd.dev")
	listed := withLine(`release_environments = ["production"]`)
	for name, c := range map[string]struct {
		before, after string
		s             terminalSession
		args          []string
		active        []string
	}{
		"set up, and taken off again": {baseConfig, pinned, comparing(startOf(t, key)), []string{"release-setup", "me/app", "production", "--key", key},
			[]string{"passkey " + fingerprintOf(t, key)}},
		"set up already, and taken off": {listed + keyTable(key, "https://gatherd.dev"), baseConfig, terminalSession{}, []string{"release-setup", "me/app", "production", "--key", key},
			[]string{"no passkey is pinned"}},
		"removed, and pinned again": {pinned, listed + keyTable(other, "https://gatherd.dev"), terminalSession{}, []string{"release-key", "remove"},
			[]string{"passkey " + fingerprintOf(t, other), "me/app    environments production"}},
		"pinned, and replaced": {baseConfig, baseConfig + keyTable(other, "https://gatherd.dev"), pinning(key, startOf(t, key)), []string{"release-key", "set"},
			[]string{"passkey " + fingerprintOf(t, other)}},
		"listed, and taken off again": {baseConfig, pinned, saysYes, []string{"repo", "release-environments", "app", "production"},
			[]string{"passkey " + fingerprintOf(t, key)}},
		"taken off, and listed again": {listed, listed, saysYes, []string{"repo", "release-environments", "app", "production", "--off"},
			[]string{"me/app    environments production"}},
		"a branch, and another one": {baseConfig, withLine(`release_refs = ["x-*"]`), saysYes, []string{"repo", "release-refs", "app", fixPattern},
			[]string{"repos.app    x-*"}},
	} {
		for who, answer := range map[string]func(digest string) (agent.ReloadStatus, error){
			"an agent":       func(d string) (agent.ReloadStatus, error) { return agent.ReloadStatus{PID: 7, Release: d}, nil },
			"an older agent": func(string) (agent.ReloadStatus, error) { return agent.ReloadStatus{PID: 7}, nil },
			"no agent":       func(string) (agent.ReloadStatus, error) { return agent.ReloadStatus{}, agent.ErrNoAgent },
		} {
			dir := configDirWith(t, c.before)
			fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) {
				writeConfigFile(t, dir, c.after)
				return answer(loadConfigIn(t, dir).ReleaseSettings())
			})
			screen, stderr, err := typing(t, c.s, dir, c.args)
			if exitCode(err) != ExitFailure {
				t.Errorf("%s, %s: exit %d (%v)\n%s", name, who, exitCode(err), err, stderr)
				continue
			}
			if who == "an older agent" && c.args[0] == "release-setup" {
				lacks(t, err.Error(), "too old to confirm it")
			} else {
				lacks(t, err.Error(), append(c.active, "was changed again after this")...)
			}
			for _, claim := range []string{refusedFromNowOn, "goes by it now", "reloaded config.toml", "the next one to start reads this"} {
				if strings.Contains(screen+stderr, claim) {
					t.Errorf("%s, %s: it says %q:\n%s%s", name, who, claim, screen, stderr)
				}
			}
		}
	}
}

// Nobody has read how old an agent without a status is.
func TestReleaseCommands_AMissingStatusIsNoOldAgent(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) { return agent.ReloadStatus{}, agent.ErrCannotReload })
	_, err := latemIn(t, dir, "", "release-key", "remove")
	if exitCode(err) != ExitFailure {
		t.Fatalf("exit %d (%v)", exitCode(err), err)
	}
	lacks(t, err.Error(), saysNotSure, "it is not known whether it can reload", "It may be starting")
}
