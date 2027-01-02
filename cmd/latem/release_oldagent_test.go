package main

import (
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

// An agent from before A137 doesn't say what it goes by, and its "reloaded" can
// be of a reload that began before the edit. Setting up is not done then; the
// older commands still end well, and claim nothing of it.
func TestReleaseCommands_ClaimNothingForAnAgentThatIsTooOldToSay(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	ready := withLine(`release_environments = ["production"]`) + keyTable(key, "https://gatherd.dev")
	setup := []string{"release-setup", "me/app", "production", "--key", key}
	for name, c := range map[string]struct {
		before string
		s      terminalSession
		args   []string
		code   int
	}{
		"release-setup":              {baseConfig, comparing(startOf(t, key)), setup, ExitFailure},
		"release-setup, again":       {ready, terminalSession{}, setup, ExitFailure},
		"release-key set":            {baseConfig, pinning(key, startOf(t, key)), []string{"release-key", "set"}, ExitOK},
		"release-key remove":         {ready, terminalSession{}, []string{"release-key", "remove"}, ExitOK},
		"release-environments":       {baseConfig, saysYes, []string{"repo", "release-environments", "app", "production"}, ExitOK},
		"release-environments --off": {ready, saysYes, []string{"repo", "release-environments", "app", "--off", "production"}, ExitOK},
		"release-refs":               {baseConfig, saysYes, []string{"repo", "release-refs", "app", fixPattern}, ExitOK},
	} {
		dir := configDirWith(t, c.before)
		fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) { return agent.ReloadStatus{PID: 7}, nil })
		screen, stderr, err := typing(t, c.s, dir, c.args)
		all := screen + stderr
		if err != nil {
			all += err.Error()
		}
		if exitCode(err) != c.code {
			t.Errorf("%s: exit %d\n%s", name, exitCode(err), all)
			continue
		}
		lacks(t, all, "too old to", "latem service restart")
		if c.code == ExitFailure {
			lacks(t, all, "is written, and this agent is too old to confirm it", "type this again")
		}
		for _, claim := range []string{refusedFromNowOn, "goes by it now", "reloaded config.toml", "this machine is ready"} {
			if strings.Contains(all, claim) {
				t.Errorf("%s: it says %q:\n%s", name, claim, all)
			}
		}
	}
}
