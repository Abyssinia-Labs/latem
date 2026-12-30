package versions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// Limit is the most of a file that is read. A longer one names nothing.
const Limit = 1 << 20

// Files are the names of every file Read can ask for.
func Files() []string {
	var out []string
	for _, t := range tools.List() {
		for _, f := range t.Version.Pins {
			if !slices.Contains(out, f) {
				out = append(out, f)
			}
		}
	}
	return out
}

// Read is what the files at the root of fsys ask for of tool, the one that
// decides first and the others behind it, in the order the common setup
// actions look (A127). None when they ask for nothing.
func Read(fsys fs.FS, tool tools.Tool) []Ask {
	var out, last []Ask
	add := func(to *[]Ask, file, key string, a Ask, ok bool) {
		if !ok {
			a = Ask{Unread: true, Targets: a.Targets}
		}
		a.Tool, a.File, a.Key = tool.Name, file, key
		*to = append(*to, a)
	}
	for _, file := range tool.Version.Pins {
		data, ok := readFile(fsys, file)
		if !ok {
			continue
		}
		switch file {
		case ".tool-versions":
			if s := toolVersions(data, tool.Name); s != "" {
				a, ok := version(tool.Name, s)
				add(&out, file, "", a, ok)
			}
		case "package.json":
			for _, f := range packageJSON(data, tool.Name) {
				to := &out
				if f.last {
					to = &last
				}
				a, any, ok := readRange(f.value)
				if !any {
					add(to, file, f.key, a, ok)
				}
			}
		case "go.mod":
			if s := goMod(data); s != "" {
				a, ok := atLeast(s)
				add(&out, file, "", a, ok)
			}
		case "rust-toolchain.toml", "rust-toolchain":
			if s, targets := rustToolchain(data); s != "" {
				a, ok := pin(s)
				a.Targets = targets
				add(&out, file, "", a, ok)
			}
		default:
			if s := firstLine(data); s != "" {
				a, ok := version(tool.Name, s)
				add(&out, file, "", a, ok)
			}
		}
	}
	return append(out, last...)
}

// readFile reads a regular file's text. One that is not there, is something
// else, or is larger than any of these are names nothing.
func readFile(fsys fs.FS, name string) ([]byte, bool) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, Limit+1))
	return data, err == nil && len(data) <= Limit
}

// javaVersion is what the JDK's version managers write: 21, 1.8, 17.0.9,
// temurin-21.0.2+13.0.LTS.
var javaVersion = regexp.MustCompile(`^(?:[a-z][a-z0-9_]*-)*(?:1\.([5-8])|([1-9][0-9]?))(?:[.+_-][0-9A-Za-z.+_-]*)?$`)

// version reads a version as a tool's own version file writes it.
func version(tool, s string) (Ask, bool) {
	switch tool {
	case tools.JDK:
		m := javaVersion.FindStringSubmatch(s)
		if m == nil || strings.HasPrefix(s, "graalvm") { // graalvm-22.3.0+java17 is numbered its own way
			return Ask{}, false
		}
		return pin(m[1] + m[2]) // JDKs live side by side by this number alone
	case tools.Ruby:
		s = strings.TrimPrefix(s, "ruby-")
	}
	return pin(s)
}

// firstLine is the first line that says something, for .nvmrc,
// .python-version and the others that hold a version alone.
func firstLine(data []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// asdfNames are what .tool-versions calls the tools it does not call by
// latem's name.
var asdfNames = map[string]string{tools.Node: "nodejs", tools.Go: "golang", tools.JDK: "java"}

func toolVersions(data []byte, tool string) string {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		if f := strings.Fields(line); len(f) > 1 && (f[0] == tool || f[0] == asdfNames[tool]) {
			return f[1]
		}
	}
	return ""
}

// field is one place in a package.json. last is one that says what the
// project tolerates, asked after every file that pins.
type field struct {
	key, value string
	last       bool
}

func packageJSON(data []byte, tool string) []field {
	var pkg struct {
		PackageManager string          `json:"packageManager"`
		Volta          json.RawMessage `json:"volta"`
		DevEngines     json.RawMessage `json:"devEngines"`
		Engines        json.RawMessage `json:"engines"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return nil
	}
	var out []field
	add := func(key, value string, last bool) {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, field{key, value, last})
		}
	}
	// Each part is read on its own: a package.json that has one of them in
	// some other shape still has the rest.
	named := func(raw json.RawMessage) string {
		var m map[string]json.RawMessage
		var s string
		_ = json.Unmarshal(raw, &m)
		_ = json.Unmarshal(m[tool], &s)
		return s
	}
	switch tool {
	case tools.Bun:
		// "bun@1.4.2+sha256.…"
		if name, v, _ := strings.Cut(pkg.PackageManager, "@"); name == tool {
			v, _, _ = strings.Cut(v, "+")
			add("packageManager", v, false)
		}
	case tools.Node:
		add("volta.node", named(pkg.Volta), false)
		add("devEngines.runtime", runtime(pkg.DevEngines, tool), false)
	}
	add("engines."+tool, named(pkg.Engines), true)
	return out
}

// runtime is devEngines.runtime's version of tool: one object, or a list.
func runtime(raw json.RawMessage, tool string) string {
	type entry struct{ Name, Version string }
	var dev struct{ Runtime json.RawMessage }
	_ = json.Unmarshal(raw, &dev)
	var one entry
	var many []entry
	if json.Unmarshal(dev.Runtime, &one) == nil {
		many = []entry{one}
	} else {
		_ = json.Unmarshal(dev.Runtime, &many)
	}
	for _, e := range many {
		if e.Name == tool {
			return e.Version
		}
	}
	return ""
}

// goMod reads the toolchain line, or else the go line. Both say the least
// that will do: the go command itself takes a newer one it has.
func goMod(data []byte) string {
	version := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "//")
		f := strings.Fields(line)
		switch {
		case len(f) != 2:
		case f[0] == "toolchain" && f[1] != "default":
			return strings.TrimPrefix(f[1], "go")
		case f[0] == "go":
			version = f[1]
		}
	}
	return version
}

// rustToolchain reads rust-toolchain.toml, or the older file that holds the
// version alone.
func rustToolchain(data []byte) (string, []string) {
	var f struct {
		Toolchain struct {
			Channel string   `toml:"channel"`
			Targets []string `toml:"targets"`
		} `toml:"toolchain"`
	}
	if err := toml.Unmarshal(data, &f); err == nil && f.Toolchain.Channel != "" {
		return f.Toolchain.Channel, f.Toolchain.Targets
	}
	if s := strings.TrimSpace(string(data)); !strings.ContainsAny(s, " \n[=") {
		return s, nil
	}
	return "", nil
}
