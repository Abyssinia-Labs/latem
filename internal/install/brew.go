package install

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Brew is the Homebrew that installs, and what an install nobody typed may do
// with it (A124).
//
// `brew install X` upgrades what X depends on when that is older than what
// X's bottle was built with, and has no setting against it. What it does have
// is a list of formulae it may not install or upgrade, checked against
// everything it is about to touch before it touches anything. So the packages
// the owner relies on go on that list, and Homebrew itself refuses.
type Brew struct {
	// Bin is the brew command, and Home the account's home directory.
	Bin, Home string
	// Listed are the formulae of latem's own list, by name without version.
	Listed []string
	// Etc is the machine's configuration directory, "" for /etc.
	Etc string
}

// brewSettings are the variables every such install has. The list of what it
// may not touch is added by [Brew.Environ].
var brewSettings = []string{
	"NONINTERACTIVE=1",
	"HOMEBREW_NO_AUTO_UPDATE=1",
	"HOMEBREW_NO_INSTALL_UPGRADE=1",
	"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK=1",
	"HOMEBREW_NO_INSTALL_CLEANUP=1",
	"HOMEBREW_NO_AUTOREMOVE=1",
	"HOMEBREW_NO_ENV_HINTS=1",
	// Having no terminal stops only a sudo that asks for a password.
	"HOMEBREW_NO_SUDO=1",
}

const forbiddenList = "HOMEBREW_FORBIDDEN_FORMULAE"

func (b Brew) prefix() string { return filepath.Dir(filepath.Dir(b.Bin)) }

// cellar is where Homebrew keeps what it installed: in the prefix, or where
// that has none in its own repository, as bin/brew decides it.
func (b Brew) cellar() string {
	dir := filepath.Join(b.prefix(), "Cellar")
	if _, err := os.Stat(dir); err == nil {
		return dir
	}
	if real, err := filepath.EvalSymlinks(b.Bin); err == nil {
		if other := filepath.Join(filepath.Dir(filepath.Dir(real)), "Cellar"); other != dir {
			if _, err := os.Stat(other); err == nil {
				return other
			}
		}
	}
	return dir
}

// Environ is what Homebrew gets beside [Environ]: its settings, and the
// packages it may not install or upgrade.
func (b Brew) Environ() ([]string, error) {
	protected, err := b.Protected()
	if err != nil {
		return nil, err
	}
	return append(slices.Clone(brewSettings), forbiddenList+"="+strings.Join(protected, " ")), nil
}

// Protected are the installed packages no install nobody typed may move:
// those of every tool on latem's list, at any version, and those the owner
// installed by name. One whose receipt cannot be read is taken for the
// owner's.
func (b Brew) Protected() ([]string, error) {
	kegs, err := os.ReadDir(b.cellar())
	if os.IsNotExist(err) {
		return nil, nil // nothing is installed yet
	}
	if err != nil {
		return nil, fmt.Errorf("reading what Homebrew has installed: %w", err)
	}
	var out []string
	for _, k := range kegs {
		name := k.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		base, _, _ := strings.Cut(name, "@")
		if slices.Contains(b.Listed, base) || b.onRequest(name) {
			out = append(out, name)
		}
	}
	return out, nil
}

func (b Brew) onRequest(name string) bool {
	versions, err := os.ReadDir(filepath.Join(b.cellar(), name))
	if err != nil {
		return true
	}
	for _, v := range versions {
		if strings.HasPrefix(v.Name(), ".") {
			continue
		}
		var receipt struct {
			OnRequest *bool `json:"installed_on_request"`
		}
		// #nosec G304 -- a receipt in Homebrew's own Cellar.
		data, err := os.ReadFile(filepath.Join(b.cellar(), name, v.Name(), "INSTALL_RECEIPT.json"))
		if err != nil || json.Unmarshal(data, &receipt) != nil || receipt.OnRequest == nil || *receipt.OnRequest {
			return true
		}
	}
	return false
}

// Versions are the installed packages and the version of each in use.
func (b Brew) Versions() map[string]string {
	out := map[string]string{}
	opt := filepath.Join(b.prefix(), "opt")
	links, _ := os.ReadDir(opt)
	for _, l := range links {
		// ../Cellar/pcre2/10.30. An alias's link names the same package.
		to, err := os.Readlink(filepath.Join(opt, l.Name()))
		if err == nil {
			out[filepath.Base(filepath.Dir(to))] = filepath.Base(to)
		}
	}
	return out
}

// Moved are the packages whose version in use changed between two looks:
// "pcre2 10.30 → 10.50".
func Moved(before, after map[string]string) []string {
	var out []string
	for name, was := range before {
		if is, ok := after[name]; ok && is != was {
			out = append(out, name+" "+was+" → "+is)
		}
	}
	slices.Sort(out)
	return out
}

// CheckFiles refuses a Homebrew whose own files undo what [Brew.Environ] sets.
// `brew` reads three, each over the environment it was given, and what one of
// them says is its owner's to say: so the answer is not to install.
func (b Brew) CheckFiles() error {
	etc := b.Etc
	if etc == "" {
		etc = "/etc"
	}
	home := filepath.Join(b.Home, ".homebrew")
	for i, file := range []string{
		filepath.Join(etc, "homebrew", "brew.env"),
		filepath.Join(b.prefix(), "etc", "homebrew", "brew.env"),
		"", // the user's, which the first two can move
	} {
		if i == 2 {
			file = filepath.Join(home, "brew.env")
		}
		moved, err := b.checkFile(file)
		if err != nil {
			return err
		}
		if moved != "" {
			home = filepath.Join(moved, "homebrew")
		}
	}
	return nil
}

// checkFile reads one of the files as bin/brew's export_homebrew_env_file
// does: a line that begins with a variable's name and "=" is exported as it
// is, quotes and all. It returns where the file puts the user's own.
func (b Brew) checkFile(path string) (configHome string, err error) {
	f, err := os.Open(path) //nolint:gosec // one of three fixed places
	if err != nil {
		return "", nil // brew, as this same user, cannot read it either
	}
	defer func() { _ = f.Close() }()
	lines := bufio.NewScanner(f)
	for n := 1; lines.Scan(); n++ {
		name, value, ok := strings.Cut(strings.Trim(lines.Text(), " \t"), "=")
		if !ok {
			continue
		}
		if name == "HOMEBREW_XDG_CONFIG_HOME" {
			configHome = value
		}
		ours := slices.ContainsFunc(brewSettings, func(s string) bool {
			k, v, _ := strings.Cut(s, "=")
			return k == name && v != value
		})
		if ours || name == forbiddenList {
			return "", fmt.Errorf("%s sets %s on line %d, over what latem sets to keep this machine's own versions where they are. "+
				"Take the line out, or install the tool yourself", path, name, n)
		}
	}
	if err := lines.Err(); err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	return configHome, nil
}

var refusal = regexp.MustCompile(`(?:but the|The installation of) (\S+) (?:formula )?was forbidden by`)

// Refused is the package Homebrew would not touch because of the list, read
// from what it printed, or "".
func Refused(printed string) string {
	if m := refusal.FindStringSubmatch(printed); m != nil {
		return m[1]
	}
	return ""
}

// Newest asks Homebrew which version of a package it would install now, as
// its opt link would name it. "" when it does not say.
func (b Brew) Newest(ctx context.Context, name string, env []string) string {
	var out strings.Builder
	if err := Run(ctx, b.Home, []string{b.Bin, "info", "--json=v2", "--formula", name}, env, onlyJSON{&out}); err != nil {
		return ""
	}
	var info struct {
		Formulae []struct {
			Revision int `json:"revision"`
			Versions struct {
				Stable string `json:"stable"`
			} `json:"versions"`
		} `json:"formulae"`
	}
	text := out.String()
	if i := strings.Index(text, "{"); i < 0 || json.NewDecoder(strings.NewReader(text[i:])).Decode(&info) != nil || len(info.Formulae) == 0 {
		return ""
	}
	v := info.Formulae[0].Versions.Stable
	if r := info.Formulae[0].Revision; r > 0 && v != "" {
		v = fmt.Sprintf("%s_%d", v, r)
	}
	return v
}

// onlyJSON bounds what is kept of an answer that is a few kilobytes.
type onlyJSON struct{ b *strings.Builder }

func (o onlyJSON) Write(p []byte) (int, error) {
	if o.b.Len() < 1<<20 {
		o.b.Write(p)
	}
	return len(p), nil
}

var _ io.Writer = onlyJSON{}
