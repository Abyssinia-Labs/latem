package registry

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The examples are Latem Cloud's file, byte for byte: both sides fold by it.
func TestFoldEnvironment_AsLatemCloudDoes(t *testing.T) {
	data, err := os.ReadFile("testdata/environment-names.json")
	if err != nil {
		t.Fatal(err)
	}
	var names struct{ Same, Different [][2]string }
	if err := json.Unmarshal(data, &names); err != nil {
		t.Fatal(err)
	}
	if len(names.Same) == 0 || len(names.Different) == 0 {
		t.Fatal("no examples")
	}
	for _, p := range names.Same {
		if FoldEnvironment(p[0]) != FoldEnvironment(p[1]) {
			t.Errorf("%q and %q: %q and %q, want one", p[0], p[1], FoldEnvironment(p[0]), FoldEnvironment(p[1]))
		}
	}
	for _, p := range names.Different {
		if FoldEnvironment(p[0]) == FoldEnvironment(p[1]) {
			t.Errorf("%q and %q: both %q, want two", p[0], p[1], FoldEnvironment(p[0]))
		}
	}
	if got := FoldEnvironment("a\xff\xfeb"); got != "a__b" {
		t.Errorf("bytes that are no text: %q", got)
	}
}

func TestValidateReleaseEnvironments(t *testing.T) {
	many := make([]string, MaxReleaseEnvironments+1)
	for i := range many {
		many[i] = strings.Repeat("a", i+1)
	}
	for _, ok := range [][]string{nil, {"production", "Prod EU"}, many[1:]} {
		if err := ValidateReleaseEnvironments(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for want, names := range map[string][]string{
		"empty": {" \t"}, "one environment": {"prod-eu", "Prod EU"}, "255": {strings.Repeat("a", 256)}, "control": {"a\x1bb"}, "takes 64": many,
	} {
		if err := ValidateReleaseEnvironments(names); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", names, err)
		}
	}
}
