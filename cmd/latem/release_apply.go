package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
)

// What the commands about releases share once a person has answered (A137):
// the edit of config.toml that comes to what was agreed to or is not made, and
// what the running agent says of it. Both compare with the settings that were
// wanted, and never with what happens to be in the file.

// editReleaseSettings is [editConfigNow] for an edit that has to come to
// exactly what a person agreed to, see [exactly]. It returns the config that
// was written.
func editReleaseSettings(paths config.Paths, edit func(body string, now, want *config.Config) (string, error)) (*config.Config, error) {
	var wrote *config.Config
	_, err := editConfig(paths, func(body string) (string, error) {
		return exactly(paths, body, func(now, want *config.Config) (string, error) {
			wrote = want
			return edit(body, now, want)
		})
	})
	if err != nil {
		return nil, err
	}
	return wrote, nil
}

// exactly is what edit made of body, a config.toml, when that says what want
// does and differs in nothing else, and an error otherwise. now is the config
// in body, and want is the same once more, for edit to make the change in. The
// editor works on lines, and a line can be part of a longer value.
func exactly(paths config.Paths, body string, edit func(now, want *config.Config) (string, error)) (string, error) {
	parse := func(text string) (*config.Config, error) {
		return config.Parse([]byte(text), config.Options{Dir: paths.Dir})
	}
	now, err := parse(body)
	if err != nil {
		return "", fmt.Errorf("%s does not load, so it was left as it was: %w", paths.File, err)
	}
	want, err := parse(body)
	if err != nil {
		return "", err
	}
	next, err := edit(now, want)
	if err != nil {
		return "", err
	}
	got, err := parse(next)
	if err != nil {
		return "", fmt.Errorf("nothing was written: the edited config would not load, so %s was left as it was: %w", paths.File, err)
	}
	if !reflect.DeepEqual(got, want) {
		return "", fmt.Errorf("nothing was written: %s is written in a way that latem can't make just this change in, "+
			"such as a value over several lines. Edit the file by hand", paths.File)
	}
	return next, nil
}

// applyReleaseSettings has the running agent go by want, the
// [config.Config.ReleaseSettings] that a command wrote or found. It fails
// unless the agent said that it does, or none runs and the next one will. goes
// is whether an agent goes by them. An empty want is a file that doesn't load,
// of which no agent can say that it goes by it.
//
// What the agent goes by is only ever what it said in answer to this. An
// answer that didn't come is no "no": an agent that could not write one has
// reloaded all the same. otherwise is what may still happen here until the
// agent has them, or "".
func applyReleaseSettings(w io.Writer, paths config.Paths, want, otherwise string) (goes bool, err error) {
	st, err := signalReload(paths, agent.DefaultReloadWait)
	if askAgain(st, err, want) {
		st, err = signalReload(paths, agent.DefaultReloadWait)
	}
	// The file as it is once the agent has read it: another command may have
	// changed it since this one's edit.
	inFile := ""
	now, loadErr := configInFile(paths)
	if loadErr == nil {
		inFile = now.ReleaseSettings()
	}

	none := errors.Is(err, agent.ErrNoAgent)
	if none && loadErr != nil && want != "" {
		return false, fmt.Errorf("%s was changed again after this, and no agent starts on it as it is: %w", paths.File, loadErr)
	}
	said := ""
	switch {
	case err == nil && st.Release != "":
		said = st.Release
	case none, err == nil && st.Error == "":
		// An agent from before A137 says that it read the file and no more, so
		// it goes by what the file has. So will the next one to start.
		said = inFile
	}
	notTaken := configNotTaken(st, err)
	switch {
	case none && (said == want || want == ""):
		printConfigTaken(w, st, err)
		return false, nil
	case want != "" && said == want && notTaken == nil:
		printReloaded(w, st)
		return true, nil
	case want != "" && said == want:
		return true, fmt.Errorf("this machine goes by these release settings already, and it did not take the rest of %s:\n%w", paths.File, notTaken)
	case said != "" && said == inFile && want != "":
		who := "this machine goes"
		if none {
			who = "the next agent to start goes"
		}
		err := fmt.Errorf("%s was changed again after this, and %s by what it has now:\n  %s\nType this again if that is not what you want",
			paths.File, who, strings.Join(releaseState(now), "\n  "))
		if notTaken != nil {
			err = fmt.Errorf("%w\n%w", err, notTaken)
		}
		return false, err
	}
	if notTaken == nil {
		notTaken = errors.New("apply this with:\n  latem service reload")
	}
	if said != "" && want != "" {
		return false, fmt.Errorf("%s is written, and this machine does not go by it yet: the running agent says that it goes by "+
			"other release settings.%s\n%w", paths.File, otherwise, notTaken)
	}
	check := ""
	if err != nil && !errors.Is(err, agent.ErrCannotReload) {
		check = "\nor see first whether it has it: this exits 0 once the agent says that it read the file:\n  latem service reload"
	}
	return false, fmt.Errorf("%s is written, and not confirmed yet: it is not known which passkey, branches and "+
		"environments the running agent goes by now.%s\n%w%s", paths.File, otherwise, notTaken, check)
}

// configInFile is what config.toml says at this moment.
func configInFile(paths config.Paths) (*config.Config, error) {
	body, err := os.ReadFile(paths.File)
	if err != nil {
		return nil, err
	}
	return config.Parse(body, config.Options{Dir: paths.Dir})
}

// askAgain is whether the agent's answer leaves open what a second one can
// settle: none came, or it was to a reload from before the file was written.
func askAgain(st agent.ReloadStatus, err error, want string) bool {
	if err != nil {
		return !errors.Is(err, agent.ErrNoAgent) && !errors.Is(err, agent.ErrCannotReload)
	}
	return st.Error == "" && st.Release != "" && want != "" && st.Release != want
}

// releaseState is a line for the pinned passkey and one for each list of what
// it decides.
func releaseState(cfg *config.Config) []string {
	pinned := "no passkey is pinned"
	if cfg.ReleaseKey != (config.ReleaseKey{}) {
		pinned = "passkey " + cfg.ReleaseKey.Fingerprint() + ", on " + shownName(cfg.ReleaseKey.Origin)
	}
	return append([]string{pinned}, releaseRules(cfg)...)
}

// shownName is a name from config.toml or a command line as a person reads it
// before they decide. One with anything in it that could change what the
// screen shows, or pass for another name or for two, is in quotes and escaped.
func shownName(name string) string {
	plain := name != "" && strings.TrimSpace(name) == name && !strings.ContainsFunc(name, func(r rune) bool {
		return r < ' ' || r > '~' || r == ',' || r == '"' || r == '\\'
	})
	if plain {
		return name
	}
	return strconv.QuoteToASCII(name)
}

func shownNames(names []string) string {
	shown := make([]string, len(names))
	for i, n := range names {
		shown[i] = shownName(n)
	}
	return strings.Join(shown, ", ")
}
