// Package tools is the one list of what latem installs by name (A125): a
// stable name for each tool, which versions it takes, and for each system the
// command latem runs or the step that is a person's.
//
// The names are a contract. latem.dev writes commands with them, `latem setup
// --tools node,go,jdk-17`, and a machine's heartbeat says which are there, so
// a name is never reused or renamed. test/conformance/testdata/tools.json is
// this list as latem.dev tests against it.
//
// The package holds the list and reads a name. It runs nothing: what acts on
// it is the command, under A60's rules. No step here has latem run sudo,
// accept a licence or install Xcode, and a test keeps it so.
package tools

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/system"
)

// The tools, by name, in the order they are installed: what another needs
// comes before it. Every name but docker is also what internal/needs calls
// the requirement it meets.
const (
	Node            = "node"
	Bun             = "bun"
	Python          = "python"
	Go              = "go"
	Rust            = "rust"
	Ruby            = "ruby"
	JDK             = "jdk"
	AndroidSDK      = "android-sdk"
	AndroidEmulator = "android-emulator"
	CocoaPods       = "cocoapods"
	Fastlane        = "fastlane"
	XcodeGen        = "xcodegen"
	IOSSimulator    = "ios-simulator"
	Docker          = "docker"
)

// What a tool can need that latem does not install, and a person does.
const (
	Homebrew = "homebrew"
	Xcode    = "xcode"
)

// Form is what a version after a tool's name looks like.
type Form string

const (
	// NoVersion: the tool goes by its name alone.
	NoVersion Form = ""
	// Major is one number: jdk-17, android-sdk-36.
	Major Form = "major"
	// Exact is three: rust-1.100.1.
	Exact Form = "exact"
)

// Version is what a tool's name takes after it.
type Version struct {
	Form Form
	// Required: the tool has no name without one.
	Required bool
	// Example is a version, for a person to see its form.
	Example string
	// Line is the fewest numbers that name a line of the tool, 0 where it has
	// none. Node moves with its first. Bun, Go and Rust have been at 1 for
	// years and move with their second, so bun-1 would be "the newest there
	// is" by another name (A127).
	Line int
	// Pins are the files at a repository's root that say which version its
	// jobs get, in the order they are asked. A tool can have them and no Form:
	// its version is then compared and never installed.
	Pins []string
	// From is where an exact version is downloaded from: its maker's.
	From string
}

// LinePattern is the regular expression a line of the tool matches, or "".
func (v Version) LinePattern() string {
	if v.Line == 0 {
		return ""
	}
	return lines[v.Line].String()
}

// Step is one thing an install takes. Exactly one of Argv, Line and Words is
// what to do; Words may also explain the other two.
type Step struct {
	// Person: it is a person's to do, because it wants sudo, a licence read,
	// or something no command does.
	Person bool
	// Argv is a command, which latem runs as it is and never through a shell
	// (INV-3) unless Person.
	Argv []string
	// Line is a command only a shell can run, so always a person's.
	Line string
	// Words are what no command says.
	Words string
}

// Text is the command a person would type for s, or "".
func (s Step) Text() string {
	if s.Line != "" {
		return s.Line
	}
	return CommandLine(s.Argv)
}

// Tool is one entry of the list.
type Tool struct {
	Name  string
	Title string // "CocoaPods"
	// Need is the requirement of internal/needs it meets.
	Need string
	// Command is the program whose presence says the tool is there, or "" for
	// one that is not a program on a PATH.
	Command string
	Version Version

	mac, linux recipe
}

// recipe is how a tool is installed on one system.
type recipe struct {
	// needs are the tools, or Homebrew or Xcode, that have to be there first.
	needs []string
	// steps are for every machine of the system, and family's for one Linux
	// family instead of them.
	steps  []Step
	family map[string][]Step
}

func run(argv ...string) Step   { return Step{Argv: argv} }
func yours(argv ...string) Step { return Step{Person: true, Argv: argv} }
func words(text string) Step    { return Step{Person: true, Words: text} }
func brew(args ...string) recipe {
	return recipe{needs: []string{Homebrew}, steps: []Step{brewStep(args...)}}
}

func brewStep(args ...string) Step { return run(append([]string{"brew", "install"}, args...)...) }

// packaged is a tool every Linux family has a package for: each family's
// names for it, and words where the family is none latem knows.
func packaged(title, arch, debian, fedora string) recipe {
	return recipe{
		steps: []Step{words("install " + title + " with your distribution's package manager")},
		family: map[string][]Step{
			system.FamilyArch:   {yours(PackageInstall(system.FamilyArch, strings.Fields(arch)...)...)},
			system.FamilyDebian: {yours(PackageInstall(system.FamilyDebian, strings.Fields(debian)...)...)},
			system.FamilyFedora: {yours(PackageInstall(system.FamilyFedora, strings.Fields(fedora)...)...)},
		},
	}
}

// PackageInstall is the command that installs packages on a Linux family, for
// a person to type: it wants sudo. Nil for a family latem does not know.
func PackageInstall(family string, packages ...string) []string {
	var argv []string
	switch family {
	case system.FamilyArch:
		argv = []string{"sudo", "pacman", "-S", "--needed"}
	case system.FamilyDebian:
		argv = []string{"sudo", "apt-get", "install", "-y"}
	case system.FamilyFedora:
		argv = []string{"sudo", "dnf", "install", "-y"}
	default:
		return nil
	}
	return append(argv, packages...)
}

// startDocker is what a Linux package of Docker leaves undone.
func startDocker(install Step) []Step {
	return []Step{install, yours("sudo", "systemctl", "enable", "--now", "docker"),
		words("let this account use it, `sudo usermod -aG docker $USER`, then log out and in again")}
}

// licence is the Android SDK's, which its first install asks for and writes
// down (A74).
var licence = Step{Person: true, Argv: []string{"sdkmanager", "platform-tools"},
	Words: "the first package asks you to accept the Android SDK's licence"}

func exact(example string, line int, from string, pins ...string) Version {
	return Version{Form: Exact, Example: example, Line: line, Pins: pins, From: from}
}

func compared(pins ...string) Version { return Version{Pins: pins} }

var list = []Tool{
	{Name: Node, Title: "Node", Need: "node", Command: "node",
		Version: exact("24.9.0", 1, "nodejs.org", ".node-version", ".nvmrc", ".tool-versions", "package.json"),
		mac:     brew("node"), linux: packaged("Node", "nodejs npm", "nodejs npm", "nodejs")},
	{Name: Bun, Title: "Bun", Need: "bun", Command: "bun",
		Version: exact("1.4.2", 2, "github.com/oven-sh/bun", "package.json", ".bun-version", ".tool-versions"),
		mac:     brew("bun"), linux: recipe{steps: []Step{{Person: true, Line: "curl -fsSL https://bun.sh/install | bash"}}}},
	{Name: Python, Title: "Python", Need: "python", Command: "python3",
		Version: compared(".python-version", ".tool-versions"),
		mac:     brew("python"), linux: packaged("Python", "python", "python3", "python3")},
	{Name: Go, Title: "Go", Need: "go", Command: "go",
		Version: exact("1.27.5", 2, "dl.google.com/go", ".go-version", "go.mod", ".tool-versions"),
		mac:     brew("go"), linux: packaged("Go", "go", "golang-go", "golang")},
	{Name: Rust, Title: "Rust", Need: "rust", Command: "cargo",
		Version: exact("1.100.1", 2, "static.rust-lang.org", "rust-toolchain.toml", "rust-toolchain", ".tool-versions"),
		mac:     brew("rust"), linux: packaged("Rust", "rust", "cargo", "cargo")},
	{Name: Ruby, Title: "Ruby", Need: "ruby", Command: "ruby",
		Version: compared(".ruby-version", ".tool-versions"),
		mac:     brew("ruby"), linux: packaged("Ruby", "ruby", "ruby-full", "ruby")},
	{Name: JDK, Title: "JDK", Need: "jdk",
		Version: Version{Form: Major, Required: true, Example: "17", Pins: []string{".java-version", ".tool-versions"}},
		mac:     brew("openjdk@{version}"),
		linux:   packaged("JDK {version}", "jdk{version}-openjdk", "openjdk-{version}-jdk", "java-{version}-openjdk-devel")},
	{Name: AndroidSDK, Title: "Android SDK", Need: "android-sdk",
		Version: Version{Form: Major, Example: "36"},
		mac: recipe{needs: []string{Homebrew, JDK + "-17"},
			steps: []Step{brewStep("--cask", "android-commandlinetools"), licence}},
		linux: recipe{needs: []string{JDK + "-17"},
			steps: []Step{run("latem", "setup", "android-sdk"), licence}}},
	{Name: AndroidEmulator, Title: "Android emulator", Need: "android-emulator",
		mac:   recipe{needs: []string{AndroidSDK}, steps: []Step{run("sdkmanager", "emulator")}},
		linux: recipe{needs: []string{AndroidSDK}, steps: []Step{run("sdkmanager", "emulator")}}},
	{Name: CocoaPods, Title: "CocoaPods", Need: "cocoapods", Command: "pod", mac: brew("cocoapods")},
	{Name: Fastlane, Title: "fastlane", Need: "fastlane", Command: "fastlane", mac: brew("fastlane"),
		linux: recipe{needs: []string{Ruby},
			steps: []Step{yours("sudo", "gem", "install", "--no-user-install", "fastlane")}}},
	{Name: XcodeGen, Title: "XcodeGen", Need: "xcodegen", Command: "xcodegen", mac: brew("xcodegen")},
	{Name: IOSSimulator, Title: "iOS simulator", Need: "ios-simulator",
		mac: recipe{needs: []string{Xcode}, steps: []Step{run("xcodebuild", "-downloadPlatform", "iOS")}}},
	{Name: Docker, Title: "Docker", Need: "docker-daemon", Command: "docker",
		mac: recipe{steps: []Step{words("install Docker Desktop, OrbStack or Colima, and start it")}},
		linux: recipe{
			steps: startDocker(words("install Docker with your distribution's package manager")),
			family: map[string][]Step{
				system.FamilyArch:   startDocker(yours(PackageInstall(system.FamilyArch, "docker")...)),
				system.FamilyDebian: startDocker(yours(PackageInstall(system.FamilyDebian, "docker.io")...)),
				system.FamilyFedora: startDocker(yours(PackageInstall(system.FamilyFedora, "moby-engine")...)),
			}}},
}

// platformStep adds one Android platform to an SDK, which android-sdk-36
// takes beyond android-sdk.
var platformStep = run("sdkmanager", "platforms;android-{version}")

// Prerequisite is what a tool needs that only a person installs.
type Prerequisite struct {
	Name, Title string
	Steps       []Step
}

// Prerequisites are Homebrew and Xcode.
func Prerequisites() []Prerequisite {
	return []Prerequisite{
		{Name: Homebrew, Title: "Homebrew", Steps: []Step{words("install Homebrew, from https://brew.sh")}},
		{Name: Xcode, Title: "Xcode", Steps: []Step{words("install Xcode from the App Store and open it once"),
			yours("sudo", "xcode-select", "-s", "/Applications/Xcode.app/Contents/Developer")}},
	}
}

// List is every tool, in the order they are installed.
func List() []Tool { return slices.Clone(list) }

// Names are the tools' names, a required version shown by an example.
func Names() []string {
	out := make([]string, len(list))
	for i, t := range list {
		out[i] = t.Name
		if t.Version.Required {
			out[i] += "-" + t.Version.Example
		}
	}
	return out
}

// Formulae are the Homebrew formulae the list installs, each by its name
// without a version: openjdk for openjdk@17.
func Formulae() []string {
	var out []string
	for _, t := range list {
		for _, s := range t.mac.steps {
			if len(s.Argv) == 3 && s.Argv[0] == "brew" { // not --cask
				name, _, _ := strings.Cut(s.Argv[2], "@")
				out = append(out, name)
			}
		}
	}
	return out
}

// ForNeed is the tool that meets a requirement of internal/needs.
func ForNeed(key string) (Tool, bool) {
	i := slices.IndexFunc(list, func(t Tool) bool { return t.Need == key })
	if i < 0 {
		return Tool{}, false
	}
	return list[i], true
}

// Choice is a tool as someone named it.
type Choice struct {
	Tool Tool
	// Version is what followed the name, or "".
	Version string
}

// Name is the choice as it is written: jdk-17.
func (c Choice) Name() string {
	if c.Version == "" {
		return c.Tool.Name
	}
	return c.Tool.Name + "-" + c.Version
}

// Title is the choice as a person reads it: JDK 17.
func (c Choice) Title() string {
	if c.Version == "" {
		return c.Tool.Title
	}
	return c.Tool.Title + " " + c.Version
}

// ForProject reports an exact version, which is only for the jobs of the
// repositories that ask for it.
func (c Choice) ForProject() bool { return c.kept() && forms[Exact].MatchString(c.Version) }

// Line reports a line: the newest exact version that begins with it, for the
// jobs of the repositories that ask for one in it (A127).
func (c Choice) Line() bool { return c.kept() && !c.ForProject() }

// kept is a version latem keeps a copy of. Any other choice is the
// machine's, for every job.
func (c Choice) kept() bool { return c.Version != "" && c.Tool.Version.Form == Exact }

// Steps are what installing the choice takes on host, and false where the
// tool is for another system. An exact version and a line have none, on any
// system: latem downloads them from Version.From.
func (c Choice) Steps(host system.Host) ([]Step, bool) {
	r := c.Tool.recipe(host)
	if len(r.steps) == 0 {
		return nil, false
	}
	if c.kept() {
		return nil, true
	}
	steps := r.steps
	if f, ok := r.family[host.Family]; ok && host.Linux() {
		steps = f
	}
	steps = slices.Clone(steps)
	if c.Tool.Name == AndroidSDK && c.Version != "" {
		steps = append(steps, platformStep)
	}
	for i, s := range steps {
		steps[i].Argv = slices.Clone(s.Argv)
		for n, a := range s.Argv {
			steps[i].Argv[n] = strings.ReplaceAll(a, "{version}", c.Version)
		}
		steps[i].Words = strings.ReplaceAll(s.Words, "{version}", c.Version)
	}
	return steps, true
}

// ParseAll reads names of tools, each once, in the order the list installs
// them, and refuses one that is for another system. A name that is no tool is
// a *NameError.
func ParseAll(names []string, host system.Host) ([]Choice, error) {
	var out []Choice
	for _, name := range names {
		c, err := Parse(name)
		if err != nil {
			return nil, err
		}
		if _, here := c.Steps(host); !here {
			return nil, &NameError{Name: name, Why: c.Tool.Title + " is for a Mac"}
		}
		if !slices.ContainsFunc(out, func(o Choice) bool { return o.Name() == c.Name() }) {
			out = append(out, c)
		}
	}
	order := map[string]int{}
	for i, t := range list {
		order[t.Name] = i
	}
	slices.SortStableFunc(out, func(a, b Choice) int { return order[a.Tool.Name] - order[b.Tool.Name] })
	return out, nil
}

// StandIn reports a program that macOS keeps in a tool's place: its own Ruby
// 2.6, which today's gems do not install on, and the python3 that, with no
// developer directory, only offers to install one. lineTools is asked for the
// second alone.
func (t Tool) StandIn(host system.Host, path string, lineTools func() bool) bool {
	if host.Linux() || filepath.Dir(path) != "/usr/bin" {
		return false
	}
	return t.Name == Ruby || t.Name == Python && !lineTools()
}

// Needs are what has to be there before the choice is installed on host: the
// names of other tools, Homebrew or Xcode.
func (c Choice) Needs(host system.Host) []string {
	if c.kept() {
		return nil
	}
	return slices.Clone(c.Tool.recipe(host).needs)
}

func (t Tool) recipe(host system.Host) recipe {
	if host.Linux() {
		return t.linux
	}
	return t.mac
}

// number is one part of a version: no leading zero, so that one version has
// one name.
const number = `(0|[1-9][0-9]{0,3})`

var forms = map[Form]*regexp.Regexp{
	Major: regexp.MustCompile(`^[1-9][0-9]?$`),
	Exact: regexp.MustCompile(`^` + number + `\.` + number + `\.` + number + `$`),
}

// lines are a line's numbers, by the fewest a tool takes.
var lines = map[int]*regexp.Regexp{
	1: regexp.MustCompile(`^` + number + `(\.` + number + `)?$`),
	2: regexp.MustCompile(`^` + number + `\.` + number + `$`),
}

// Pattern is the regular expression a version of form matches, or "".
func (f Form) Pattern() string {
	if re, ok := forms[f]; ok {
		return re.String()
	}
	return ""
}

// Parse reads a tool as it is named on a command line: its name, and after a
// hyphen its version. The error says what the name should have been.
func Parse(name string) (Choice, error) {
	// The longest name that fits: android-sdk-36 is android-sdk's.
	var tool Tool
	for _, t := range list {
		if (name == t.Name || strings.HasPrefix(name, t.Name+"-")) && len(t.Name) > len(tool.Name) {
			tool = t
		}
	}
	v := tool.Version
	switch {
	case tool.Name == "" && (name == Xcode || strings.HasPrefix(name, Xcode+"-")):
		return Choice{}, &NameError{Name: name, Why: "latem never installs Xcode: install it from the App Store"}
	case tool.Name == "":
		return Choice{}, &NameError{Name: name, Unknown: true,
			Why: "it is not a tool latem installs. The tools are " + strings.Join(Names(), ", ")}
	case name == tool.Name && v.Required:
		return Choice{}, &NameError{Name: name, Why: fmt.Sprintf("say which %s: %s-%s", tool.Title, tool.Name, v.Example)}
	case name == tool.Name:
		return Choice{Tool: tool}, nil
	}
	version := strings.TrimPrefix(name, tool.Name+"-")
	switch {
	case v.Form == NoVersion:
		return Choice{}, &NameError{Name: name, Why: fmt.Sprintf("latem installs no version of %s by number: %s", tool.Title, tool.Name)}
	case !forms[v.Form].MatchString(version) && v.Form == Major:
		return Choice{}, &NameError{Name: name, Why: fmt.Sprintf("%s takes one number: %s-%s", tool.Title, tool.Name, v.Example)}
	case !forms[v.Form].MatchString(version) && !lines[v.Line].MatchString(version):
		line := strings.Join(strings.SplitN(v.Example, ".", 3)[:v.Line], ".")
		return Choice{}, &NameError{Name: name, Why: fmt.Sprintf("%s takes the whole version a project pins, %s-%s, a line, %s-%s, or none: %s",
			tool.Title, tool.Name, v.Example, tool.Name, line, tool.Name)}
	}
	return Choice{Tool: tool, Version: version}, nil
}

// NameError is a name that is no tool.
type NameError struct {
	Name, Why string
	// Unknown: it begins like no tool at all, so it may name something else.
	Unknown bool
}

func (e *NameError) Error() string { return fmt.Sprintf("%q: %s", e.Name, e.Why) }

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// CommandLine renders argv as one line to type, quoting what a shell would
// otherwise read: sdkmanager "platforms;android-36".
func CommandLine(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = a
		if !plainWord.MatchString(a) {
			out[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(a) + `"`
		}
	}
	return strings.Join(out, " ")
}
