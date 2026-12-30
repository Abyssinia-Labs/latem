package conformance

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"testing/fstest"

	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/versions"
)

// How latem reads which version a repository asks for (A127), as latem.dev
// tests its own reader against it: a page that says "has another version" has
// to say it where a run does.
//
// Regenerate with `go test ./test/conformance -update`, and read what changed:
// the cases are written here, and what they come to is latem's.

const versionsFixture = "versions.json"

type versionsDoc struct {
	About string      `json:"about"`
	Reads []readDoc   `json:"reads"`
	Meets []meetsDoc  `json:"meets"`
	Order []filesDocs `json:"order"`
}

// filesDocs are the files a tool's version is read from, in the order asked.
type filesDocs struct {
	Tool  string   `json:"tool"`
	Files []string `json:"files"`
}

type readDoc struct {
	Tool  string            `json:"tool"`
	Files map[string]string `json:"files"`
	// Asks are what the files ask for, the one that decides first.
	Asks []askDoc `json:"asks"`
	// Disagrees is the first of the others that wants another version than
	// the first would allow, by its place in Asks.
	Disagrees int `json:"disagrees,omitempty"`
}

type askDoc struct {
	File string `json:"file"`
	Key  string `json:"key,omitempty"`
	// Asks is what it asks for in latem's words; "" when it names no version
	// latem can read.
	Asks string `json:"asks"`
	// Install is the name `latem setup apply` takes to meet it, "" for none.
	Install string `json:"install,omitempty"`
}

type meetsDoc struct {
	Tool    string            `json:"tool"`
	Files   map[string]string `json:"files"`
	Version string            `json:"version"`
	Met     bool              `json:"met"`
}

type versionCase struct {
	tool  string
	files map[string]string
	// versions are asked against what the files ask for.
	versions []string
}

var versionCases = []versionCase{
	{"bun", map[string]string{".bun-version": "1.3.3\n"}, []string{"1.3.3", "1.3.4", "1.4.5"}},
	{"bun", map[string]string{".bun-version": "v1.3.3"}, nil},
	{"bun", map[string]string{"package.json": `{"packageManager": "bun@1.3.3+sha512.abc"}`}, nil},
	{"bun", map[string]string{"package.json": `{"packageManager": "pnpm@10.1.0"}`}, nil},
	{"bun", map[string]string{"package.json": `{"engines": {"bun": ">=1.3.3"}}`}, []string{"1.3.2", "1.3.3", "2.0.0"}},
	// Two files that disagree, and one that only tolerates.
	{"bun", map[string]string{".bun-version": "1.3.3", "package.json": `{"packageManager": "bun@1.3.14", "engines": {"bun": ">=1.3.0"}}`}, nil},
	{"bun", map[string]string{".bun-version": "1.3.3", "package.json": `{"engines": {"bun": ">=1.4"}}`}, nil},
	{"bun", map[string]string{".bun-version": "canary"}, []string{"1.4.5"}},
	{"bun", map[string]string{".bun-version": "1.3.3; rm -rf /"}, nil},
	{"bun", map[string]string{".bun-version": "\n"}, nil},
	{"node", map[string]string{".node-version": "22"}, []string{"22.0.0", "22.21.0", "23.0.0", "21.9.9"}},
	{"node", map[string]string{".nvmrc": "v22.18"}, []string{"22.18.4", "22.19.0"}},
	{"node", map[string]string{".nvmrc": "lts/*"}, nil},
	{"node", map[string]string{".nvmrc": "24.9.0 # ours"}, nil},
	{"node", map[string]string{".node-version": "22", ".nvmrc": "24"}, nil},
	{"node", map[string]string{".node-version": "22", ".nvmrc": "22.18.0"}, nil},
	{"node", map[string]string{".tool-versions": "# ours\nruby 3.4.1\nnodejs 24.9.0 # lts\n"}, nil},
	{"node", map[string]string{"package.json": `{"volta": {"node": "22.18.0"}}`}, nil},
	{"node", map[string]string{"package.json": `{"devEngines": {"runtime": {"name": "node", "version": "^22.18"}}}`}, []string{"22.17.0", "22.18.0", "23.0.0"}},
	{"node", map[string]string{"package.json": `{"devEngines": {"runtime": [{"name": "bun", "version": "1.3"}, {"name": "node", "version": "24.x"}]}}`}, nil},
	{"node", map[string]string{"package.json": `{"engines": {"node": ">=22.18"}}`}, []string{"22.17.9", "22.18.0", "26.4.0"}},
	{"node", map[string]string{"package.json": `{"engines": {"node": ">=22.18 <23"}}`}, []string{"22.20.0", "23.0.0"}},
	{"node", map[string]string{"package.json": `{"engines": {"node": ">= 22.18.0 < 22.20.0"}}`}, []string{"22.19.0", "22.20.0"}},
	{"node", map[string]string{"package.json": `{"engines": {"node": "~22.18.1"}}`}, []string{"22.18.0", "22.18.9", "22.19.0"}},
	{"node", map[string]string{"package.json": `{"engines": {"node": "22.x"}}`}, nil},
	{"node", map[string]string{"package.json": `{"engines": {"node": "*"}}`}, nil},
	{"node", map[string]string{"package.json": `{"engines": {"node": "20 || 22"}}`}, nil},
	{"node", map[string]string{"package.json": `{"engines": {"node": "<23"}}`}, nil},
	{"node", map[string]string{"package.json": `{"engines": []}`}, nil},
	{"node", map[string]string{"package.json": `not json`}, nil},
	{"go", map[string]string{"go.mod": "module x\n\ngo 1.26.0\n\ntoolchain go1.27.5\n"}, []string{"1.27.4", "1.27.5", "1.28.0"}},
	{"go", map[string]string{"go.mod": "module x\n\ngo 1.26\n"}, []string{"1.25.9", "1.26.0", "1.27.5"}},
	{"go", map[string]string{".go-version": "1.26.3"}, nil},
	{"rust", map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"1.100.1\"\n"}, nil},
	{"rust", map[string]string{"rust-toolchain.toml": "[toolchain]\nchannel = \"1.100\"\n"}, []string{"1.100.1", "1.101.0"}},
	{"rust", map[string]string{"rust-toolchain": "stable\n"}, nil},
	{"python", map[string]string{".python-version": "3.14"}, []string{"3.14.2", "3.9.6"}},
	{"ruby", map[string]string{".ruby-version": "ruby-3.4.2"}, []string{"3.4.2", "4.1.0"}},
	{"jdk", map[string]string{".java-version": "17.0.9"}, []string{"17", "21"}},
	{"jdk", map[string]string{".tool-versions": "java temurin-21.0.2+13.0.LTS\n"}, nil},
}

func versionsDocument(t *testing.T) versionsDoc {
	t.Helper()
	doc := versionsDoc{About: "Which version of a tool a repository asks for, as latem reads it from the files at its root " +
		"(RUNNER_SPEC A127). `asks` is a version (1.3.3), a line (22), or a range (>=22.18 <23), and \"\" where the file names " +
		"none that latem can read. The first ask decides. Generated by test/conformance.",
		Reads: []readDoc{}, Meets: []meetsDoc{}}
	for _, tool := range tools.List() {
		if pins := tool.Version.Pins; len(pins) > 0 {
			doc.Order = append(doc.Order, filesDocs{Tool: tool.Name, Files: pins})
		}
	}
	for _, c := range versionCases {
		tool, ok := tools.ForNeed(c.tool)
		if !ok {
			t.Fatalf("no tool %q", c.tool)
		}
		fsys := fstest.MapFS{}
		for name, body := range c.files {
			fsys[name] = &fstest.MapFile{Data: []byte(body)}
		}
		asks := versions.Read(fsys, tool)
		d := readDoc{Tool: tool.Name, Files: c.files, Asks: []askDoc{}}
		for i, a := range asks {
			ad := askDoc{File: a.File, Key: a.Key, Asks: a.Text()}
			if want, ok := a.Choice(); ok {
				ad.Install = want.Name()
			}
			d.Asks = append(d.Asks, ad)
			if i > 0 && d.Disagrees == 0 && !asks[0].Agrees(a) {
				d.Disagrees = i
			}
		}
		doc.Reads = append(doc.Reads, d)
		for _, v := range c.versions {
			parsed, _, ok := versions.Parse(v)
			if !ok || len(asks) == 0 {
				t.Fatalf("%v against %q", c.files, v)
			}
			doc.Meets = append(doc.Meets, meetsDoc{Tool: tool.Name, Files: c.files, Version: v, Met: asks[0].Met(parsed)})
		}
	}
	return doc
}

func TestConformance_Versions(t *testing.T) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(versionsDocument(t)); err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(corpusPath(versionsFixture), b.Bytes(), 0o644); err != nil { //nolint:gosec // a fixture, read by anyone
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(corpusPath(versionsFixture))
	if err != nil {
		t.Fatalf("%v\nregenerate with: go test ./test/conformance -update", err)
	}
	if !bytes.Equal(b.Bytes(), want) {
		t.Errorf("latem reads version files another way than testdata/%s says, and latem.dev reads them as it says. "+
			"Regenerate with: go test ./test/conformance -update\n%s", versionsFixture, b.Bytes())
	}
}
