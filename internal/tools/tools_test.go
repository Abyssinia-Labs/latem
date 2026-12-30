package tools

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/system"
)

var hosts = map[string]system.Host{
	"mac":    {OS: "macOS"},
	"arch":   {OS: "Linux", Family: system.FamilyArch},
	"debian": {OS: "Linux", Family: system.FamilyDebian},
	"fedora": {OS: "Linux", Family: system.FamilyFedora},
	"linux":  {OS: "Linux"},
}

// choices are every way to name a tool that the list shows.
func choices(t *testing.T) []Choice {
	t.Helper()
	var out []Choice
	add := func(name string) {
		c, err := Parse(name)
		if err != nil {
			t.Fatal(err)
		}
		if c.Name() != name {
			t.Errorf("%s reads back as %s", name, c.Name())
		}
		out = append(out, c)
	}
	for _, tool := range List() {
		if !tool.Version.Required {
			add(tool.Name)
		}
		if tool.Version.Form != NoVersion {
			add(tool.Name + "-" + tool.Version.Example)
		}
	}
	return out
}

// latem never runs sudo, accepts a licence or installs Xcode (A60), and never
// runs a line that needs a shell (INV-3), whichever tool and system it is.
func TestList_LatemRunsNothingThatIsAPersons(t *testing.T) {
	licences := regexp.MustCompile(`licen[cs]e|platform-tools`)
	for _, c := range choices(t) {
		for name, host := range hosts {
			steps, ok := c.Steps(host)
			if !ok {
				continue
			}
			if len(steps) == 0 && !c.ForProject() {
				t.Errorf("%s on %s has no steps", c.Name(), name)
			}
			for _, s := range steps {
				if strings.Contains(s.Text()+s.Words, "{version}") {
					t.Errorf("%s on %s: %q holds a placeholder", c.Name(), name, s.Text()+s.Words)
				}
				if s.Person {
					continue
				}
				if len(s.Argv) == 0 || s.Line != "" {
					t.Errorf("%s on %s: latem has nothing it can run: %+v", c.Name(), name, s)
					continue
				}
				if s.Argv[0] == "sudo" || slices.Contains(s.Argv, "sudo") || licences.MatchString(s.Text()) ||
					slices.Contains([]string{"sh", "bash", "mas", "xcodes"}, s.Argv[0]) {
					t.Errorf("%s on %s: latem would run %s", c.Name(), name, s.Text())
				}
			}
		}
	}
}

// What a tool needs is on the list before it, or is a person's.
func TestList_OrderedByWhatEachNeeds(t *testing.T) {
	seen := []string{Homebrew, Xcode}
	for _, tool := range List() {
		for _, host := range hosts {
			for _, need := range (Choice{Tool: tool}).Needs(host) {
				if c, err := Parse(need); err == nil {
					need = c.Tool.Name
				}
				if !slices.Contains(seen, need) {
					t.Errorf("%s needs %s, which is not before it", tool.Name, need)
				}
			}
		}
		if slices.Contains(seen, tool.Name) {
			t.Errorf("%s is there twice", tool.Name)
		}
		seen = append(seen, tool.Name)
	}
}

func TestSteps(t *testing.T) {
	for _, c := range []struct{ name, host, want string }{
		{"go", "mac", "brew install go"},
		{"jdk-17", "mac", "brew install openjdk@17"},
		{"bun", "mac", "brew install bun"},
		{"jdk-21", "arch", "yours: sudo pacman -S --needed jdk21-openjdk"},
		{"go", "debian", "yours: sudo apt-get install -y golang-go"},
		{"jdk-17", "linux", "yours: install JDK 17 with your distribution's package manager"},
		{"bun", "fedora", "yours: curl -fsSL https://bun.sh/install | bash"},
		{"android-sdk", "mac", "brew install --cask android-commandlinetools; yours: sdkmanager platform-tools"},
		{"android-sdk-36", "arch", `latem setup android-sdk; yours: sdkmanager platform-tools; sdkmanager "platforms;android-36"`},
		{"ios-simulator", "mac", "xcodebuild -downloadPlatform iOS"},
		{"docker", "mac", "yours: install Docker Desktop, OrbStack or Colima, and start it"},
		{"rust-1.100.1", "mac", ""},
		{"cocoapods", "arch", "not here"},
		{"ios-simulator", "linux", "not here"},
	} {
		choice, err := Parse(c.name)
		if err != nil {
			t.Fatal(err)
		}
		steps, ok := choice.Steps(hosts[c.host])
		var got []string
		for _, s := range steps {
			text := s.Text()
			if text == "" {
				text = s.Words
			}
			if s.Person {
				text = "yours: " + text
			}
			got = append(got, text)
		}
		if !ok {
			got = []string{"not here"}
		}
		if strings.Join(got, "; ") != c.want {
			t.Errorf("%s on %s = %s, want %s", c.name, c.host, strings.Join(got, "; "), c.want)
		}
	}
	// Reading a choice's steps leaves the list as it was.
	if again, _ := Parse("jdk-21"); again.Title() != "JDK 21" {
		t.Errorf("title = %s", again.Title())
	} else if steps, _ := again.Steps(hosts["mac"]); steps[0].Text() != "brew install openjdk@21" {
		t.Errorf("jdk-21 after jdk-17: %s", steps[0].Text())
	}
}

func TestParse_Refusals(t *testing.T) {
	for _, c := range []struct {
		name, why string
		unknown   bool
	}{
		{"swift", "The tools are node, bun, python, go, rust, ruby, jdk-17, android-sdk,", true},
		{"", "not a tool", true},
		{"Node", "not a tool", true},
		{"golang", "not a tool", true},
		{"jdk", "say which JDK: jdk-17", false},
		{"jdk-17.0.2", "JDK takes one number: jdk-17", false},
		{"jdk-017", "one number", false},
		{"node-lts", "takes the whole version a project pins, node-24.9.0, a line, node-24, or none: node", false},
		{"node-24.x", "a line, node-24", false},
		{"bun-1", "a line, bun-1.4", false},
		{"go-1", "a line, go-1.27", false},
		{"rust-1", "a line, rust-1.100", false},
		{"rust-v1.100.1", "rust-1.100.1", false},
		{"rust-01.100.1", "rust-1.100.1", false},
		{"rust-1.100.1/../..", "rust-1.100.1", false},
		{"node-", "node-24.9.0", false},
		{"rust-nightly", "rust-1.100.1", false},
		{"rust-stable", "rust-1.100.1", false},
		{"node-latest", "node-24.9.0", false},
		{"go-1.27.5-rc1", "go-1.27.5", false},
		{"go-1.27.5\n", "go-1.27.5", false},
		{"go@1.27.5", "not a tool", true},
		{"python-3.14.1", "no version of Python by number: python", false},
		{"ios-simulator-27", "no version", false},
		{"android-sdk-", "one number: android-sdk-36", false},
		{"xcode", "never installs Xcode", false},
		{"xcode-27", "never installs Xcode", false},
	} {
		_, err := Parse(c.name)
		var ne *NameError
		if !errors.As(err, &ne) || !strings.Contains(ne.Why, c.why) || ne.Unknown != c.unknown {
			t.Errorf("Parse(%q) = %v, want %q, unknown %t", c.name, err, c.why, c.unknown)
		}
	}
}

func TestForProject(t *testing.T) {
	for name, want := range map[string]bool{"rust-1.100.1": true, "rust": false, "jdk-17": false, "android-sdk-36": false} {
		c, err := Parse(name)
		if err != nil || c.ForProject() != want {
			t.Errorf("%s: ForProject = %t, %v", name, c.ForProject(), err)
		}
		if want && (len(c.Tool.Version.Pins) == 0 || c.Tool.Version.From == "") {
			t.Errorf("%s says neither where a pin is read nor where it comes from", name)
		}
	}
}

// A line is a name of its own, and neither a machine's nor an exact version
// (A127).
func TestLine(t *testing.T) {
	for name, want := range map[string]bool{"node-22": true, "node-22.18": true, "bun-1.3": true, "go-1.27": true, "rust-1.100": true,
		"node-22.18.0": false, "node": false, "jdk-17": false, "android-sdk-36": false} {
		c, err := Parse(name)
		if err != nil || c.Line() != want || want && c.ForProject() || c.Name() != name {
			t.Errorf("%s: Line = %t, ForProject = %t, %v", name, c.Line(), c.ForProject(), err)
		}
	}
}
