package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// What a control plane is told a job requires (A61): what the machine must
// have, with a version only when it is one, once each.
func TestRequirementsOf(t *testing.T) {
	got := requirementsOf(needs.Report{Requires: []needs.Requirement{
		{Key: needs.Xcode, Version: "27"},
		{Key: needs.Bun, ProvidedBy: "oven-sh/setup-bun"},
		{Key: needs.JDK, Version: "${{ matrix.java }}"},
		{Key: needs.IOSSimulator},
		{Key: needs.IOSSimulator},
	}})
	want := []protocol.Requirement{{Key: "xcode", Version: "27"}, {Key: "jdk"}, {Key: "ios-simulator"}}
	if !slices.Equal(got, want) {
		t.Errorf("requirementsOf = %+v, want %+v", got, want)
	}
}

// The heartbeat's toolchains: versions and names, never a path.
func TestToolchainsAdvert(t *testing.T) {
	got := toolchainsAdvert(system.Toolchains{
		Xcodes:      []system.XcodeInstall{{Path: "/Applications/Xcode_27.app", Version: system.Version{Major: 27, Text: "27.0"}}},
		SimRuntimes: []system.SimRuntime{{Platform: "iOS", Available: true}},
		JDKs:        []int{17},
		AndroidSDK:  "/Users/me/Library/Android/sdk",
		Tools:       map[string]bool{"xcodegen": true, "docker": false, "bun": true},
	})
	if !slices.Equal(got.Xcode, []string{"27.0"}) || !got.IOSSimulator || !got.AndroidSDK ||
		!slices.Equal(got.Tools, []string{"bun", "xcodegen"}) || !slices.Equal(got.JDK, []int{17}) {
		t.Errorf("toolchainsAdvert = %+v", got)
	}
}

// Which of latem's own tools this machine has (A125): names, never a path,
// and an exact version only once it is in the store, with whose it is.
func TestToolsAdvert(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "rust-1.100.1", "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "cargo"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Paths: config.Paths{Tools: dir}, Repos: map[string]*config.Repo{
		"kist": {Tools: []string{"rust-1.100.1", "node-24.9.0"}}, "a": {Tools: []string{"rust-1.100.1"}}, "b": {},
	}}
	tc := system.Toolchains{JDKs: []int{17}, StepTools: map[string]string{"go": "/opt/homebrew/bin/go"}}
	b, err := json.Marshal(toolsAdvert(tc, true, cfg))
	if want := `{"have":[{"name":"go"},{"name":"jdk-17"},{"name":"docker"},{"name":"rust-1.100.1","repos":["a","kist"]}]}`; err != nil || string(b) != want {
		t.Errorf("%s, %v\nwant %s", b, err, want)
	}
	if b, _ := json.Marshal(toolsAdvert(system.Toolchains{}, false, &config.Config{})); string(b) != `{"have":[]}` {
		t.Errorf("none: %s", b)
	}
}
