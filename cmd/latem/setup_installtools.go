package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
)

// The setting that lets something off this machine have it install tools
// (A124): [agent] install_tools. A person turns it on at a terminal, here or
// in the setup that first writes config.toml, and nothing else does. Turning
// it off needs nobody: a permission is never kept from being taken away.

// itemInstallTools is its name on the command line. It is no tool and no
// item, and no plan has it, so --kind never reaches it.
const itemInstallTools = "install-tools"

const installToolsLine = "[agent] install_tools = true"

// installToolsAsks is what a person agrees to.
const installToolsAsks = `latem.dev can then ask this machine to install tools: only from latem's own
list, by name, at most 20 a day. A build of a branch or tag you allow here
can too, for a tool its own files name, and a pull request's never can.
Whoever gets into latem.dev, or into your account there, can as well.

For latem.dev it never runs sudo, accepts a licence or installs Xcode, and
never moves a tool you already have to another version. Homebrew may upgrade
a library that a new tool needs.`

func installToolsCommand() string { return "latem setup apply " + itemInstallTools + configDirFlag() }

// runInstallTools is `latem setup apply install-tools`, and with off, --off.
func runInstallTools(cmd *cobra.Command, off bool) error {
	paths := config.DerivePaths(configDir())
	if _, err := os.Stat(paths.File); err != nil {
		return usageErrorf("this machine has no config yet; run `latem setup` first")
	}
	w := cmd.ErrOrStderr()
	if off {
		was, err := loadConfig()
		on := err == nil && was.Agent.InstallTools
		if err := setInstallTools(paths, false); err != nil {
			return err
		}
		now, err := loadConfig()
		switch {
		case err == nil && now.Agent.InstallTools:
			// agent = { … } or agent.install_tools, which the editor leaves.
			return fmt.Errorf("%s has install_tools in a form latem does not edit, and it is still on: take it out by hand", paths.File)
		case err != nil:
			printf(w, "%s: off, as it is for any config.toml that does not load: %v\n", itemInstallTools, err)
		case !on:
			printf(w, "%s: it was off already\n", itemInstallTools)
		default:
			printf(w, "%s: off. A setup that is running stops after the tool it is on\n", itemInstallTools)
		}
		return nil
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if cfg.Agent.InstallTools {
		printf(w, "%s: it is on already; %s --off turns it off\n", itemInstallTools, installToolsCommand())
		return nil
	}
	in, out, notOne := terminalPair(cmd)
	if notOne != "" {
		printf(w, "%s: only a person at a terminal may turn it on, and %s. The person who runs this machine types, at a terminal on it:\n  %s\n",
			itemInstallTools, notOne, installToolsCommand())
		return &ExitError{Code: ExitNoTerminal, Err: errors.New(itemInstallTools + " is a person's to turn on")}
	}
	if !hasNativeRunner(cfg) {
		printf(out, "This machine has no native runner. Until it has one, it refuses every install latem.dev asks for.\n\n")
	}
	yes, err := askInstallTools(in, out, "", nil)
	if err != nil {
		return err
	}
	if !yes {
		return errors.New("left off: the answer was no")
	}
	if err := setInstallTools(paths, true); err != nil {
		return err
	}
	printf(w, "%s: wrote %s. The agent reads it from the file, so nothing has to restart\n", itemInstallTools, installToolsLine)
	return nil
}

// askInstallTools asks the person at the terminal. p is the reader of a setup
// that asks other questions, so that nothing typed before this one answers it.
func askInstallTools(in *os.File, out io.Writer, indent string, p *prompter) (bool, error) {
	printf(out, "%sMay latem.dev install tools on this machine?\n", indent)
	for _, l := range splitLines(installToolsAsks + "\n") {
		printf(out, "%s%s", indent, l)
	}
	printf(out, "%s  it writes %s\n", indent, installToolsLine)
	if err := discardTypeAhead(in); err != nil {
		return false, fmt.Errorf("clearing what was typed ahead: %w", err)
	}
	if p == nil {
		p = &prompter{in: bufio.NewReader(in), out: out}
	} else {
		p.in.Reset(in)
	}
	return p.confirm(indent+"Write this to config.toml?", false)
}

// hasNativeRunner is whether steps run on the machine itself, where a tool
// installed on it can be found. A setup is refused without one (A124).
func hasNativeRunner(cfg *config.Config) bool {
	return slices.ContainsFunc(cfg.Runners, func(r *config.Runner) bool { return r.Executor == config.ExecutorNative })
}

// setupInstallTools is the question in the setup that first wrote this
// machine's config.toml. Off a terminal it says the person's line instead.
func setupInstallTools(cmd *cobra.Command, p *prompter, paths config.Paths) error {
	out := cmd.OutOrStdout()
	in, _, notOne := terminalPair(cmd)
	if notOne != "" {
		printf(out, "  latem.dev may not install tools here. A person at a terminal can allow it: %s\n", installToolsCommand())
		return nil
	}
	printf(out, "\n")
	yes, err := askInstallTools(in, out, "  ", p)
	if err != nil {
		return err
	}
	if !yes {
		printf(out, "  left off; %s asks again\n", installToolsCommand())
		return nil
	}
	if err := setInstallTools(paths, true); err != nil {
		return err
	}
	printf(out, "  wrote %s\n", installToolsLine)
	return nil
}

// setInstallTools writes the setting. Off takes the line out: a latem from before A124 refuses a config.toml with
// a key it does not know, so off is also how a machine goes back to one.
func setInstallTools(paths config.Paths, on bool) error {
	_, err := editConfig(paths, func(body string) (string, error) {
		if on {
			return setTableKey(body, []string{"agent"}, []string{"machine"}, "install_tools", "true")
		}
		next, _, err := removeTableKey(body, []string{"agent"}, "install_tools")
		return next, err
	})
	return err
}
