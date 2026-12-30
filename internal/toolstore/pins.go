package toolstore

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io/fs"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// Pin is a version of a tool that a file at a repository's root names.
type Pin struct {
	File, Version string
	Extra         Extra
}

// Pins are the versions of tool that the repository's files name, in the
// order the list gives the files. A file that cannot be read names none: it
// is the project's, and what it says is only ever compared with a version a
// person typed.
func Pins(fsys fs.FS, tool tools.Tool) []Pin {
	var out []Pin
	for _, file := range tool.Version.Pins {
		data, err := fs.ReadFile(fsys, file)
		if err != nil || len(data) > sumsLimit {
			continue
		}
		p := Pin{File: file}
		switch file {
		case ".tool-versions":
			p.Version = toolVersions(data, tool.Name)
		case "package.json":
			p.Version = packageManager(data, tool.Name)
		case "go.mod":
			p.Version = goMod(data)
		case "rust-toolchain.toml", "rust-toolchain":
			p.Version, p.Extra = rustToolchain(data)
		default:
			// .node-version, .nvmrc, .bun-version, .go-version: the version alone.
			p.Version = strings.TrimPrefix(strings.TrimSpace(string(data)), "v")
		}
		if p.Version != "" {
			out = append(out, p)
		}
	}
	return out
}

// asdfNames are what .tool-versions calls the tools it does not call by
// latem's name.
var asdfNames = map[string]string{tools.Node: "nodejs", tools.Go: "golang"}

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

// packageManager reads "packageManager": "bun@1.4.2", a hash after it left
// out.
func packageManager(data []byte, tool string) string {
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return ""
	}
	name, version, _ := strings.Cut(pkg.PackageManager, "@")
	if name != tool {
		return ""
	}
	version, _, _ = strings.Cut(version, "+")
	return version
}

// goMod reads the toolchain line, or else the go line, which has named a
// whole version since Go 1.21.
func goMod(data []byte) string {
	version := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		switch {
		case len(f) < 2:
		case f[0] == "toolchain":
			return strings.TrimPrefix(f[1], "go")
		case f[0] == "go":
			version = f[1]
		}
	}
	return version
}

// rustToolchain reads rust-toolchain.toml, or the older file that holds the
// version alone.
func rustToolchain(data []byte) (string, Extra) {
	var f struct {
		Toolchain struct {
			Channel string   `toml:"channel"`
			Targets []string `toml:"targets"`
		} `toml:"toolchain"`
	}
	if err := toml.Unmarshal(data, &f); err == nil && f.Toolchain.Channel != "" {
		return f.Toolchain.Channel, Extra{Targets: f.Toolchain.Targets}
	}
	if s := strings.TrimSpace(string(data)); !strings.ContainsAny(s, " \n[=") {
		return s, Extra{}
	}
	return "", Extra{}
}
