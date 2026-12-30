// Package jobtools works out which version of each tool a job on a native
// runner gets (A127): what its commit asks for, against what the machine has
// at that moment. A run puts the answer on the job's PATH; the gap check,
// doctor and `latem workflows check` say it beforehand, from this same rule.
//
// It changes nothing and refuses nothing.
package jobtools

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/internal/versions"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Asks is what a commit's files ask for of each tool, by its name.
type Asks map[string][]versions.Ask

// Read reads the version files at a repository's root.
func Read(fsys fs.FS) Asks {
	out := Asks{}
	for _, t := range tools.List() {
		if a := versions.Read(fsys, t); len(a) > 0 {
			out[t.Name] = a
		}
	}
	return out
}

// Machine is where a job is about to run, or would.
type Machine struct {
	// Asker finds the machine's own tools as a step does. Nil finds none.
	Asker executor.ToolAsker
	// Login: the job's steps run in a login shell (§9).
	Login bool
	// Dir is the job's workspace, or an empty directory.
	Dir string
	// Toolchains is what a probe found, asked only when it matters.
	Toolchains func() system.Toolchains
	// Store has latem's own copies.
	Store toolstore.Store
	// GoToolchain is the GOTOOLCHAIN the job sets, or "".
	GoToolchain string
	// Config is the repository's [repos.<key>] tools.
	Config []string
}

// Own is the machine's own version of a tool, as a step finds it before
// anything is put in front.
type Own struct {
	Path, Version string
	// JavaHome is a JDK of the machine's that a step does not find by itself.
	JavaHome string
	// Unsure: no Path does not mean that a step finds none.
	Unsure bool
	// fetches: it is Go or rustup, which fetches the version its own file asks
	// for and is never the wrong one for it.
	fetches func(versions.Ask) bool
}

// Tool is one tool of a job, with what was decided for it.
type Tool struct {
	Tool tools.Tool
	Use  versions.Use
	Own  Own
	// Action is the setup action of the job that decides instead, or "".
	Action string
	// Needed: the job was read to use it. Unsure: something in the job could
	// not be read, so it may use it all the same.
	Needed, Unsure bool
	// Sure is how sure it is that the job uses the machine's ([needs.Certainty]).
	Sure needs.Certainty
	// Missing is the version config.toml names and this machine has no copy
	// of, or "".
	Missing string
}

// Decide works out what a job gets of each tool. report is what the job needs,
// nil when it could not be read. It may be asked again, as after an install:
// [versions.Use.Install] names what would have to be installed for the job to
// get what its commit asks for.
func Decide(ctx context.Context, asks Asks, report *needs.Report, m Machine) []Tool {
	config := map[string]string{}
	for _, name := range m.Config {
		if c, err := tools.Parse(name); err == nil { // config refused any other when it loaded
			config[c.Tool.Name] = c.Version
		}
	}
	var out []Tool
	for _, t := range tools.List() {
		if len(t.Version.Pins) == 0 {
			continue
		}
		j := Tool{Tool: t, Unsure: report == nil || len(report.Unknown) > 0}
		if report != nil {
			if q, ok := report.Get(t.Need); ok {
				j.Needed, j.Sure = true, q.Sure
				if q.ByAction() {
					j.Action = q.ProvidedBy
				}
			}
		}
		if _, named := config[t.Name]; j.Needed || named || len(asks[t.Name]) > 0 {
			out = append(out, j)
		}
	}
	own := m.own(ctx, out, asks, report)
	for i := range out {
		j := &out[i]
		j.Own = own[j.Tool.Name]
		here := versions.Here{Own: j.Own.Version}
		ask := asks[j.Tool.Name]
		if j.Action != "" {
			ask = nil
		}
		var targets []string
		if len(ask) > 0 {
			targets = ask[0].Targets
			here.Itself = j.Own.fetches != nil && j.Own.fetches(ask[0])
		}
		if m.Store.Dir != "" {
			here.Copy = func(c tools.Choice) (tools.Choice, bool) {
				got, ok := m.Store.Copy(c)
				return got, ok && m.Store.HasTargets(got, targets)
			}
		}
		if v, named := config[j.Tool.Name]; named {
			c, ok := tools.Choice{}, false
			if m.Store.Dir != "" {
				c, ok = m.Store.Copy(tools.Choice{Tool: j.Tool, Version: v})
			}
			if ok {
				here.Config = &c
			} else {
				j.Missing = v
			}
		}
		j.Use = versions.Choose(ask, here)
	}
	return out
}

// Without is j when the copy it was given turned out not to be there: the
// job runs with the machine's own.
func (j Tool) Without() Tool {
	j.Use.Copy, j.Use.Config, j.Use.Version = nil, false, j.Own.Version
	j.Use.Met = j.Use.Asked == nil || j.Use.Asked.Unread || meets(*j.Use.Asked, j.Own.Version)
	return j
}

func meets(a versions.Ask, version string) bool {
	v, _, ok := versions.Parse(version)
	return ok && a.Met(v)
}

// versionArgs is how each tool says its version.
var versionArgs = map[string][]string{
	tools.Node: {"--version"}, tools.Bun: {"--version"}, tools.Python: {"--version"}, tools.Go: {"version"},
	tools.Rust: {"--version"}, tools.Ruby: {"--version"},
}

var versionIn = regexp.MustCompile(`[0-9]+(\.[0-9]+)+`)

// versionOf is the version in what a tool says of itself, or "".
func versionOf(said string) string {
	v := versionIn.FindString(said)
	if _, _, ok := versions.Parse(v); !ok {
		return ""
	}
	return v
}

const goSetting = "GOTOOLCHAIN"

// own asks the machine's own tools what they are, now: what a probe found
// earlier may have been upgraded since.
func (m Machine) own(ctx context.Context, list []Tool, asks Asks, report *needs.Report) map[string]Own {
	out := map[string]Own{}
	var probed *system.Toolchains
	toolchains := func() system.Toolchains {
		if probed == nil {
			probed = &system.Toolchains{}
			if m.Toolchains != nil {
				*probed = m.Toolchains()
			}
		}
		return *probed
	}
	var queries []executor.ToolQuery
	var names []string
	add := func(name string, q executor.ToolQuery) {
		names, queries = append(names, name), append(queries, q)
	}
	for _, j := range list {
		if j.Action != "" {
			continue
		}
		if j.Tool.Name == tools.JDK {
			out[tools.JDK] = ownJDK(toolchains(), asks[tools.JDK], report)
			continue
		}
		q := executor.ToolQuery{Program: j.Tool.Command, Args: versionArgs[j.Tool.Name], Dir: m.Dir}
		switch j.Tool.Name {
		case tools.Go:
			// Its own version, and not the one go.mod would have it fetch.
			q.Env = map[string]string{goSetting: "local"}
			add(goSetting, executor.ToolQuery{Program: j.Tool.Command, Args: []string{"env", goSetting}, Dir: os.TempDir()})
		case tools.Python:
			// macOS's python3 opens a window when it has nothing to run.
			q.Skip = func(path string) bool {
				tc := toolchains()
				if tc.Host.OS == "" && runtime.GOOS == "linux" {
					tc.Host.OS = "Linux"
				}
				return j.Tool.StandIn(tc.Host, path, func() bool { return tc.LineTools })
			}
		case tools.Rust:
			// rustup's cargo installs a toolchain when it is run where a file
			// asks for one.
			q.Skip = func(path string) bool { return isRustup(path) && len(asks[tools.Rust]) > 0 }
		}
		add(j.Tool.Name, q)
	}
	if m.Asker == nil || len(queries) == 0 {
		return out
	}
	goFetches := false
	for i, a := range m.Asker.AskTools(ctx, m.Login, queries) {
		if names[i] == goSetting {
			// "auto", or a version with "+auto" after it, lets it fetch one.
			goFetches = strings.HasSuffix(cmp.Or(m.GoToolchain, a.Said), "auto")
			continue
		}
		out[names[i]] = Own{Path: a.Path, Version: versionOf(a.Said), Unsure: a.Unsure}
	}
	if o, ok := out[tools.Go]; ok {
		v, _, _ := versions.Parse(o.Version)
		// go.mod's lines, which the go command has read since 1.21.
		o.fetches = func(a versions.Ask) bool {
			return goFetches && v.Compare(versions.Version{1, 21}) >= 0 && a.File == "go.mod"
		}
		out[tools.Go] = o
	}
	if o, ok := out[tools.Rust]; ok && isRustup(o.Path) {
		o.fetches = func(a versions.Ask) bool { return strings.HasPrefix(a.File, "rust-toolchain") }
		out[tools.Rust] = o
	}
	return out
}

// isRustup reports whether a cargo is rustup's, which picks a toolchain each
// time it is run.
func isRustup(cargo string) bool {
	if cargo == "" {
		return false
	}
	if to, err := filepath.EvalSymlinks(cargo); err == nil && strings.HasPrefix(filepath.Base(to), "rustup") {
		return true
	}
	a, err1 := os.Stat(cargo)
	b, err2 := os.Stat(filepath.Join(filepath.Dir(cargo), "rustup"))
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

// ownJDK is the JDK a step finds, or the machine's of the number that is asked
// for: JDKs live side by side, and only one is first. Where a step finds none and
// the job needs one, it is one of the machine's all the same: Homebrew's
// openjdk@17 is on nobody's PATH (A128).
func ownJDK(tc system.Toolchains, asks []versions.Ask, report *needs.Report) Own {
	if len(asks) > 0 {
		if major, _, ok := versions.Parse(asks[0].Pin); ok && major[0] != tc.StepJDK {
			if home := tc.JDKHome(major[0]); home != "" {
				return Own{Version: asks[0].Pin, JavaHome: home}
			}
		}
	}
	if tc.StepJDK > 0 {
		return Own{Version: strconv.Itoa(tc.StepJDK)}
	}
	if report == nil || !report.Has(needs.JDK) {
		return Own{}
	}
	major := JDKFor(*report)
	home := tc.JDKHome(major)
	if q, _ := report.Get(needs.JDK); home == "" && needs.WantedJDK(*report, q) == 0 {
		for _, j := range tc.JDKHomes { // any will do: the newest
			if home == "" || j.Major > major {
				major, home = j.Major, j.Home
			}
		}
	}
	if home == "" {
		return Own{}
	}
	return Own{Version: strconv.Itoa(major), JavaHome: home}
}

// JDKFor is the major of the JDK a job that needs one gets where nothing says
// which: Android's.
func JDKFor(r needs.Report) int {
	q, _ := r.Get(needs.JDK)
	return cmp.Or(needs.WantedJDK(r, q), needs.AndroidJDK)
}

// Say is what a run tells of the tool: the lines of its log, and what the
// control plane gets, nil where there is nothing to say.
func (j Tool) Say() ([]string, *protocol.ToolVersion) {
	var lines []string
	u := j.Use
	if j.Missing != "" && u.Copy == nil && (u.Asked == nil || !u.Met || u.Asked.Unread) {
		c := tools.Choice{Tool: j.Tool, Version: j.Missing}
		lines = append(lines, fmt.Sprintf("%s, which config.toml gives this repository, is not on this machine; `latem setup apply %s` puts it there",
			c.Title(), c.Name()))
	}
	if !j.Needed && !j.Unsure && u.Copy == nil {
		return lines, nil // a file asks for it and nothing in this job runs it
	}
	v := protocol.ToolVersion{Tool: j.Tool.Name, Used: u.Version, From: protocol.FromMachine}
	if j.Action != "" {
		v.From, v.Used = protocol.FromAction, ""
		return append(lines, fmt.Sprintf("%s: whichever %s sets up", j.Tool.Title, j.Action)), &v
	}
	switch {
	case u.Config:
		v.From = protocol.FromConfig
	case u.Copy != nil:
		v.From = protocol.FromLatem
	case u.Version == "" && j.Own.Path == "" && u.Asked == nil:
		return lines, nil // not there, which the note of what the job lacks says
	}
	if a := u.Asked; a != nil {
		v.Asked, v.File, v.Differs = a.Text(), a.File, !u.Met
	}
	if o := u.Other; o != nil {
		v.OtherAsked, v.OtherFile = o.Text(), o.File
	}
	if c, ok := u.Install(); ok {
		v.Install = c.Name()
	}
	lines = append(lines, j.line())
	if o := u.Other; o != nil {
		lines = append(lines, fmt.Sprintf("%s asks for %s %s and %s for %s; the first of them decides",
			u.Asked.Where(), j.Tool.Title, u.Asked.Text(), o.Where(), o.Text()))
	}
	return lines, &v
}

// line is the version, whose it is, and which file asked.
func (j Tool) line() string {
	u, title := j.Use, j.Tool.Title
	whose := "the machine's own"
	switch {
	case u.Config:
		whose = "latem's own copy, which config.toml names"
	case u.Copy != nil:
		whose = "latem's own copy"
	}
	used := strings.TrimSpace(title + " " + u.Version)
	switch a := u.Asked; {
	case a == nil:
		return used + ", " + whose
	case a.Unread:
		return fmt.Sprintf("%s, %s; %s names no version latem can read", used, whose, a.Where())
	case u.Met && u.Copy == nil && !meets(*a, u.Version):
		return fmt.Sprintf("%s, %s, which itself fetches what %s asks for, %s", used, whose, a.Where(), a.Text())
	case u.Met && a.Pin == u.Version:
		return fmt.Sprintf("%s, %s, asked for by %s", used, whose, a.Where())
	case u.Met:
		return fmt.Sprintf("%s, %s; %s asks for %s", used, whose, a.Where(), a.Text())
	default:
		line := fmt.Sprintf("asked for %s %s (%s), ", title, a.Text(), a.Where())
		switch {
		case u.Version != "":
			line += "used " + u.Version + ", " + whose
		case j.Own.Path != "":
			line += "used " + whose + ", which does not say its version"
		default:
			line += "and a step finds none on this machine"
		}
		if c, ok := u.Install(); ok {
			line += "; `latem setup apply " + c.Name() + "` puts it here"
		}
		return line
	}
}

// Gaps puts what was decided beside what the job lacks. A tool that latem has
// a copy of for this job is no gap, whatever the machine lacks, and one that
// is there in another version than its commit asks for is a gap of its own
// kind, with [needs.Gap.File] set: the job runs all the same.
func Gaps(gaps []needs.Gap, list []Tool) []needs.Gap {
	var out []needs.Gap
	had := map[string]bool{}
	copied := map[string]bool{}
	for _, j := range list {
		copied[j.Tool.Need] = j.Use.Copy != nil
	}
	for _, g := range gaps {
		if !copied[g.Requirement.Key] {
			had[g.Requirement.Key] = true
			out = append(out, g)
		}
	}
	for _, j := range list {
		if !j.Needed || j.Action != "" || j.Use.Met || j.Use.Version == "" || had[j.Tool.Need] {
			continue
		}
		g := needs.Gap{Requirement: needs.Requirement{Key: j.Tool.Need, Version: j.Use.Asked.Text()},
			Missing: j.Tool.Title + " " + j.Use.Asked.Text(), Have: j.Use.Version, File: j.Use.Asked.Where()}
		if c, ok := j.Use.Install(); ok {
			g.Fix = [][]string{{"latem", "setup", "apply", c.Name()}}
		} else {
			g.Manual = []string{"latem installs no version of " + j.Tool.Title + " by its number: install it, or let a setup action of the job do it"}
		}
		out = append(out, g)
	}
	return out
}
