package jobtools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// has is a machine whose programs say these things, by program and first
// argument: "go version".
type has struct {
	paths, said map[string]string
	ran         *[]string
}

func (h has) AskTools(_ context.Context, _ bool, queries []executor.ToolQuery) []executor.ToolAnswer {
	out := make([]executor.ToolAnswer, len(queries))
	for i, q := range queries {
		path, ok := h.paths[q.Program]
		if !ok {
			continue
		}
		out[i].Path = path
		if q.Skip != nil && q.Skip(path) {
			continue
		}
		key := q.Program + " " + q.Args[0]
		if h.ran != nil {
			*h.ran = append(*h.ran, key)
		}
		out[i].Said = h.said[key]
	}
	return out
}

func files(kv ...string) Asks {
	fsys := fstest.MapFS{}
	for i := 0; i < len(kv); i += 2 {
		fsys[kv[i]] = &fstest.MapFile{Data: []byte(kv[i+1])}
	}
	return Read(fsys)
}

func needing(keys ...string) *needs.Report {
	r := &needs.Report{}
	for _, k := range keys {
		r.Requires = append(r.Requires, needs.Requirement{Key: k})
	}
	return r
}

func store(t *testing.T, copies ...string) toolstore.Store {
	t.Helper()
	s := toolstore.Store{Dir: t.TempDir()}
	command := map[string]string{"rust": "cargo", "go": "go", "node": "node", "bun": "bun"}
	for _, name := range copies {
		tool, _, _ := strings.Cut(name, "-")
		bin := filepath.Join(s.Dir, name, "bin")
		if err := os.MkdirAll(bin, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, command[tool]), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// said is everything the job's log would have, and what is told.
func said(list []Tool) (string, []protocol.ToolVersion) {
	var lines []string
	var out []protocol.ToolVersion
	for _, j := range list {
		l, v := j.Say()
		lines = append(lines, l...)
		if v != nil {
			out = append(out, *v)
		}
	}
	return strings.Join(lines, "\n"), out
}

// A setup action keeps deciding, and pnpm's, which sets up no Node, does not.
func TestDecide_ASetupActionDecides(t *testing.T) {
	m := Machine{Asker: has{paths: map[string]string{"node": "/opt/homebrew/bin/node"}, said: map[string]string{"node --version": "v26.4.0"}},
		Store: store(t, "node-22.21.0")}
	report := needing(needs.Node)
	report.Requires[0].ProvidedBy = "actions/setup-node"
	list := Decide(t.Context(), files(".nvmrc", "22.21.0"), report, m)
	log, told := said(list)
	if list[0].Use.Copy != nil || log != "Node: whichever actions/setup-node sets up" || told[0].From != protocol.FromAction || told[0].Asked != "" {
		t.Errorf("%s\n%+v", log, told)
	}
	if gaps := Gaps(nil, list); len(gaps) != 0 {
		t.Errorf("gaps %+v", gaps)
	}
	report.Requires[0].ProvidedBy = "pnpm/action-setup"
	if list = Decide(t.Context(), files(".nvmrc", "22.21.0"), report, m); list[0].Use.Copy == nil {
		t.Error("pnpm's action decided which Node")
	}
}

// Go fetches what go.mod asks for itself, unless it was told not to or is too
// old to know how.
func TestDecide_Go(t *testing.T) {
	mod := files("go.mod", "module x\n\ngo 1.27.0\n")
	for _, c := range []struct {
		name, version, toolchain, want string
		differs                        bool
	}{
		{"new enough", "go version go1.27.5 darwin/arm64", "local", "Go 1.27.5, the machine's own; go.mod asks for >=1.27", false},
		{"fetches", "go version go1.25.0 darwin/arm64", "auto", "Go 1.25.0, the machine's own, which itself fetches what go.mod asks for, >=1.27", false},
		{"told not to", "go version go1.25.0 darwin/arm64", "local", "asked for Go >=1.27 (go.mod), used 1.25.0, the machine's own; `latem setup apply go-1.27` puts it here", true},
		{"too old", "go version go1.20.1 darwin/arm64", "", "asked for Go >=1.27 (go.mod), used 1.20.1", true},
	} {
		m := Machine{Asker: has{paths: map[string]string{"go": "/usr/local/go/bin/go"},
			said: map[string]string{"go version": c.version, "go env": c.toolchain}}}
		log, told := said(Decide(t.Context(), mod, needing(needs.Go), m))
		if !strings.HasPrefix(log, c.want) || told[0].Differs != c.differs {
			t.Errorf("%s: %s\n%+v", c.name, log, told)
		}
	}
}

// rustup's cargo is not run where a file asks for a toolchain, since that
// would install it, and is right for its own file.
func TestDecide_Rustup(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"rustup", "plain"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cargo := filepath.Join(dir, "cargo")
	if err := os.Symlink("rustup", cargo); err != nil {
		t.Fatal(err)
	}
	var ran []string
	m := Machine{Asker: has{paths: map[string]string{"cargo": cargo}, said: map[string]string{"cargo --version": "cargo 1.101.0"}, ran: &ran}}
	log, told := said(Decide(t.Context(), files("rust-toolchain.toml", "[toolchain]\nchannel = \"1.100.1\"\n"), needing(needs.Rust), m))
	if len(ran) != 0 || told[0].Differs || !strings.Contains(log, "which itself fetches what rust-toolchain.toml asks for, 1.100.1") {
		t.Errorf("ran %v: %s", ran, log)
	}
	// Homebrew's own Rust reads no such file.
	m.Asker = has{paths: map[string]string{"cargo": filepath.Join(dir, "plain")}, said: map[string]string{"cargo --version": "cargo 1.101.0 (abc 2026-01-01)"}}
	m.Store = store(t, "rust-1.100.1")
	asks := files("rust-toolchain.toml", "[toolchain]\nchannel = \"1.100.1\"\n")
	if list := Decide(t.Context(), asks, needing(needs.Rust), m); list[0].Use.Copy == nil {
		t.Error("latem's copy was left")
	}
	// A copy without the project's platform is not what it asks for.
	asks = files("rust-toolchain.toml", "[toolchain]\nchannel = \"1.100.1\"\ntargets = [\"wasm32-unknown-unknown\"]\n")
	list := Decide(t.Context(), asks, needing(needs.Rust), m)
	if c, ok := list[0].Use.Install(); list[0].Use.Copy != nil || !ok || c.Name() != "rust-1.100.1" {
		t.Errorf("%+v", list[0].Use)
	}
}

// JDKs live side by side: the one that is asked for is put in front.
func TestDecide_AJDKByItsNumber(t *testing.T) {
	m := Machine{Toolchains: func() system.Toolchains {
		return system.Toolchains{StepJDK: 17, JDKHomes: []system.JDKInstall{{Major: 17, Home: "/jdk/17"}, {Major: 21, Home: "/jdk/21"}}}
	}}
	for asks, want := range map[string]Own{"21": {Version: "21", JavaHome: "/jdk/21"}, "17.0.9": {Version: "17"}, "25": {Version: "17"}} {
		list := Decide(t.Context(), files(".java-version", asks), needing(needs.JDK), m)
		if got := list[0].Own; got.Version != want.Version || got.JavaHome != want.JavaHome {
			t.Errorf(".java-version %s: %+v, want %+v", asks, got, want)
		}
		if gap := Gaps(nil, list); (len(gap) == 1) != (asks == "25") {
			t.Errorf(".java-version %s: gaps %+v", asks, gap)
		}
	}
}

// What a machine lacks and what it has in another version are two things.
func TestGaps(t *testing.T) {
	m := Machine{Asker: has{paths: map[string]string{"bun": "/b/bun", "ruby": "/b/ruby"},
		said: map[string]string{"bun --version": "1.4.5", "ruby --version": "ruby 4.1.0p0"}}, Store: store(t, "node-22.21.0")}
	asks := files(".bun-version", "1.3.3", ".ruby-version", "3.4.2", ".nvmrc", "22.21.0", "go.mod", "go 1.27\n")
	list := Decide(t.Context(), asks, needing(needs.Bun, needs.Ruby, needs.Node), m)
	missing := []needs.Gap{{Requirement: needs.Requirement{Key: needs.Node}, Missing: "node"}, {Requirement: needs.Requirement{Key: needs.XcodeGen}, Missing: "xcodegen"}}
	var got []string
	for _, g := range Gaps(missing, list) {
		line := g.Missing
		if g.File != "" {
			line = g.Another("this machine has") + " | " + strings.Join(g.Fixes(), "") + strings.Join(g.Manual, "")
		}
		got = append(got, line)
	}
	want := []string{"xcodegen",
		"Bun has another version: .bun-version asks for 1.3.3, this machine has 1.4.5 | latem setup apply bun-1.3.3",
		"Ruby has another version: .ruby-version asks for 3.4.2, this machine has 4.1.0 | " +
			"latem installs no version of Ruby by its number: install it, or let a setup action of the job do it"}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A file that asks for what the job does not use is not worth a line,
	// unless something in the job could not be read.
	if log, _ := said(list); strings.Contains(log, "Go") {
		t.Errorf("%s", log)
	}
	report := needing()
	report.Unknown = []needs.Evidence{{Snippet: "make"}}
	if log, _ := said(Decide(t.Context(), asks, report, m)); !strings.Contains(log, "asked for Go >=1.27 (go.mod), and a step finds none") {
		t.Errorf("%s", log)
	}
}

// No file's text and no path of this machine gets into what is told.
func TestSay_TellsNoPathAndNoText(t *testing.T) {
	m := Machine{Asker: has{paths: map[string]string{"bun": "/Users/someone/bin/bun"}, said: map[string]string{"bun --version": "/Users/someone 1.4.5"}}}
	_, told := said(Decide(t.Context(), files(".bun-version", "/etc/passwd", ".tool-versions", "bun $(id)"), needing(needs.Bun), m))
	want := []protocol.ToolVersion{{Tool: "bun", Used: "1.4.5", From: protocol.FromMachine, File: ".bun-version"}}
	if !slices.Equal(told, want) {
		t.Errorf("told %+v, want %+v", told, want)
	}
}

// A JDK that no step finds is still the machine's, for a job that needs one:
// the number the build names or Android's, and any where nothing names one.
func TestOwnJDK_OneThatNoStepFinds(t *testing.T) {
	homes := func(majors ...int) system.Toolchains {
		tc := system.Toolchains{JDKs: majors}
		for _, m := range majors {
			tc.JDKHomes = append(tc.JDKHomes, system.JDKInstall{Major: m, Home: "/jdk" + strconv.Itoa(m)})
		}
		return tc
	}
	needsJDK := func(version, kind string) *needs.Report {
		return &needs.Report{Kind: kind, Requires: []needs.Requirement{{Key: needs.JDK, Version: version, Strength: needs.Invoked}}}
	}
	onPath := homes(17)
	onPath.StepJDK = 21
	for name, c := range map[string]struct {
		tc     system.Toolchains
		report *needs.Report
		want   Own
	}{
		"17 before a newer one":        {homes(21, 17), needsJDK("", ""), Own{Version: "17", JavaHome: "/jdk17"}},
		"any":                          {homes(11, 21), needsJDK("", ""), Own{Version: "21", JavaHome: "/jdk21"}},
		"the one it names":             {homes(17, 21), needsJDK("21", ""), Own{Version: "21", JavaHome: "/jdk21"}},
		"not another than it names":    {homes(17), needsJDK("21", ""), Own{}},
		"what a step finds is enough":  {onPath, needsJDK("17", ""), Own{Version: "21"}},
		"a job that needs none":        {homes(17), &needs.Report{}, Own{}},
		"a job that could not be read": {homes(17), nil, Own{}},
		"none here":                    {homes(), needsJDK("", ""), Own{}},
	} {
		if got := ownJDK(c.tc, nil, c.report); got.Version != c.want.Version || got.JavaHome != c.want.JavaHome {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}
