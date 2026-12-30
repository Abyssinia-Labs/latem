package needs

import (
	"slices"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
)

func TestHere(t *testing.T) {
	mac := system.Host{OS: "macOS"}
	for _, c := range []struct {
		name   string
		tc     system.Toolchains
		docker bool
		want   []string
	}{
		{"nothing", system.Toolchains{Host: mac}, false, nil},
		{"a Mac with all", system.Toolchains{Host: mac, LineTools: true, JDKs: []int{17, 21}, AndroidSDK: "/sdk", AndroidPlatformTools: true, AndroidLicensed: true,
			AndroidPlatforms: []int{35, 36}, AndroidEmulator: true, DeveloperDir: "/Applications/Xcode.app/Contents/Developer",
			SimRuntimes: []system.SimRuntime{{Platform: "iOS", Available: true}},
			StepTools:   map[string]string{"node": "/opt/homebrew/bin/node", "python3": "/usr/bin/python3", "ruby": "/opt/homebrew/opt/ruby/bin/ruby", "pod": "/opt/homebrew/bin/pod", "brew": "/opt/homebrew/bin/brew"}},
			true, []string{"node", "python", "ruby", "jdk-17", "jdk-21", "android-sdk", "android-sdk-35", "android-sdk-36", "android-emulator", "cocoapods", "ios-simulator", "docker"}},
		// Installed is not enough: no step finds a Bun in ~/.bun/bin, macOS's
		// own Ruby is too old, its python3 is a window, and an SDK without its
		// licence installs nothing.
		{"a Mac with stand-ins", system.Toolchains{Host: mac, Tools: map[string]bool{"bun": true}, AndroidSDK: "/sdk", AndroidPlatforms: []int{36},
			StepTools: map[string]string{"ruby": "/usr/bin/ruby", "python3": "/usr/bin/python3"}}, false, nil},
		{"Linux", system.Toolchains{Host: system.Host{OS: "Linux"}, StepTools: map[string]string{"ruby": "/usr/bin/ruby", "python3": "/usr/bin/python3"}}, false, []string{"python", "ruby"}},
	} {
		got := Here(c.tc, c.docker)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
		for _, name := range got {
			if _, err := tools.Parse(name); err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		}
	}
}
