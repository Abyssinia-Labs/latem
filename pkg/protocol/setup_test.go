package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func setupFrame(tools, rest string) string {
	return `{"kind":"setup","setup":{"id":"s7k9m2p4","tools":` + tools + `,"origin":{"kind":"manual","requested_at":"2026-12-29T10:00:00Z"}` + rest + `}}`
}

// A setup is names of tools, and its decoder takes nothing else (A124).
func TestCommandUnmarshal_Setup(t *testing.T) {
	sixteen := make([]string, MaxSetupTools)
	for i := range sixteen {
		sixteen[i] = fmt.Sprintf("go-1.27.%d", i)
	}
	most, _ := json.Marshal(sixteen)
	more, _ := json.Marshal(append(sixteen, "bun"))

	for _, ok := range []string{
		setupFrame(`["go"]`, ""),
		setupFrame(`["jdk-17","android-sdk-36","rust-1.100.1"]`, `,"repo":"me/my.app_1"`),
		// One this agent has never heard of is well formed: whether it is on
		// the list is the agent's to say.
		setupFrame(`["zig-0.14"]`, ""),
		setupFrame(string(most), ""),
		setupFrame(`["`+strings.Repeat("a", MaxToolNameBytes)+`"]`, ""),
	} {
		var c Command
		if err := json.Unmarshal([]byte(ok), &c); err != nil {
			t.Errorf("refused %s: %v", ok, err)
		} else if c.Kind != CommandSetup || c.Setup == nil || c.Setup.ID != "s7k9m2p4" {
			t.Errorf("read as %+v", c)
		}
	}

	bad := map[string]string{
		"no payload":        `{"kind":"setup"}`,
		"another's payload": `{"kind":"setup","cancel":{"id":"r1"}}`,
		"two payloads":      strings.Replace(setupFrame(`["go"]`, ""), `{"kind":"setup",`, `{"kind":"setup","cancel":{"id":"r1"},`, 1),
		"no tools":          setupFrame(`[]`, ""),
		"null":              setupFrame(`null`, ""),
		"17 names":          setupFrame(string(more), ""),
		"a name twice":      setupFrame(`["go","bun","go"]`, ""),
		"41 bytes":          setupFrame(`["`+strings.Repeat("a", MaxToolNameBytes+1)+`"]`, ""),
		"no id":             strings.Replace(setupFrame(`["go"]`, ""), `"id":"s7k9m2p4",`, "", 1),
		"an id with a path": strings.Replace(setupFrame(`["go"]`, ""), "s7k9m2p4", "../agent", 1),
		"a repo with a url": setupFrame(`["go"]`, `,"repo":"https://github.com/me/app"`),
		"a repo with $()":   setupFrame(`["go"]`, `,"repo":"me/$(id)"`),
		"a repo's newline":  setupFrame(`["go"]`, `,"repo":"me/app\n"`),
		"a long repo":       setupFrame(`["go"]`, `,"repo":"me/`+strings.Repeat("a", MaxSetupRepoBytes)+`"`),
		"a version":         setupFrame(`["go"]`, `,"version":"1.27.5"`),
		"a command":         setupFrame(`["go"]`, `,"command":"brew install go"`),
		"a runner":          setupFrame(`["go"]`, `,"runner":"mac"`),
	}
	for _, name := range []string{
		"", "Go", "GO", "go ", " go", "go\\n", "go\\u0000", "go\\t", "-go", "--force", "go--force", "go -f", "go;id", "$(id)", "`id`", "go|sh", "go&&id",
		"../go", "/usr/bin/go", "./go", "go/go", "me/tap/go", "homebrew/core/go", "https://evil.invalid/go", "file:///go", "go@1.27", "go:1.27", "go=1.27", "go+x", "go_1",
		"gо", // a Cyrillic о
		"ｇｏ", "go\\u200b", "go-", "go-1.", "go-1.2.3.4", "go-12345", "go-latest-", "17", "go.1", "*", "~", "%67o",
	} {
		bad["the name "+name] = setupFrame(`["bun","`+name+`"]`, "")
	}
	for why, body := range bad {
		var c Command
		if err := json.Unmarshal([]byte(body), &c); err == nil {
			t.Errorf("%s: accepted %s", why, body)
		}
	}
}
