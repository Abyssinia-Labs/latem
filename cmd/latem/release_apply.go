package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
)

// applyReleaseSettings has the running agent go by the release settings that
// config.toml has now: the pinned passkey, release_refs and
// release_environments. It fails unless the agent said that it does, or none
// runs. goes is whether an agent goes by them.
//
// What the agent goes by is only ever what it said in answer to this (A137).
// An answer that didn't come is no "no": an agent that could not write one has
// reloaded all the same. otherwise is what may still happen here until the
// agent has them, or "".
func applyReleaseSettings(w io.Writer, paths config.Paths, otherwise string) (goes bool, err error) {
	// A file that doesn't load has nothing to compare an answer with.
	want := ""
	if cfg, err := loadConfig(); err == nil {
		want = cfg.ReleaseSettings()
	}
	st, err := signalReload(paths, agent.DefaultReloadWait)
	if askAgain(st, err, want) {
		st, err = signalReload(paths, agent.DefaultReloadWait)
	}

	notTaken := configNotTaken(st, err)
	said := err == nil && st.Release != "" && want != ""
	switch {
	case errors.Is(err, agent.ErrNoAgent):
		printConfigTaken(w, st, err)
		return false, nil
	case said && st.Release == want && notTaken != nil:
		printf(w, "the agent (pid %d) goes by the release settings in config.toml, and refused the last reload:\n%s\n", st.PID, st.Error)
		return true, nil
	case notTaken == nil && (!said || st.Release == want):
		// An agent from before A137 says that it read the file and no more.
		printReloaded(w, st)
		return true, nil
	case said:
		if notTaken == nil {
			notTaken = errors.New("apply this with:\n  latem service reload")
		}
		return false, fmt.Errorf("%s is written, and this machine does not go by it yet: the running agent says that it goes by "+
			"other release settings than the file has.%s\n%w", paths.File, otherwise, notTaken)
	}
	check := ""
	if err != nil && !errors.Is(err, agent.ErrCannotReload) {
		check = "\nor see first whether it has it: this exits 0 once the agent says that it read the file:\n  latem service reload"
	}
	return false, fmt.Errorf("%s is written, and not confirmed yet: the running agent did not say which passkey, branches and "+
		"environments it goes by now.%s\n%w%s", paths.File, otherwise, notTaken, check)
}

// askAgain is whether the agent's answer leaves open what a second one can
// settle: none came, or it was to a reload from before the file was written.
func askAgain(st agent.ReloadStatus, err error, want string) bool {
	if err != nil {
		return !errors.Is(err, agent.ErrNoAgent) && !errors.Is(err, agent.ErrCannotReload)
	}
	return st.Error == "" && st.Release != "" && want != "" && st.Release != want
}
