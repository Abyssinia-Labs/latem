package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSelfUpdate_ACommandRoundTrips(t *testing.T) {
	for _, action := range []SelfUpdateAction{SelfUpdateOn, SelfUpdateOff, SelfUpdateNow, SelfUpdateStop} {
		in := NewSelfUpdateCommand(SelfUpdateRequest{ID: "u_1", Action: action,
			Origin: Origin{Kind: "manual", Actor: "Dana", RequestedAt: time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)}})
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var out Command
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if out.Kind != CommandSelfUpdate || out.SelfUpdate == nil || *out.SelfUpdate != *in.SelfUpdate {
			t.Errorf("%s came back as %+v", action, out.SelfUpdate)
		}
	}
}

// The payload is an id, one of four words and who asked. Anything that would
// say which release, or where from, is a field it does not have (INV-2).
func TestSelfUpdate_NothingElseFits(t *testing.T) {
	const origin = `"origin":{"kind":"manual","requested_at":"2027-01-01T09:00:00Z"}`
	for name, payload := range map[string]string{
		"a version":    `{"id":"u_1","action":"now","version":"v0.1.0",` + origin + `}`,
		"an address":   `{"id":"u_1","action":"now","url":"https://evil.example",` + origin + `}`,
		"a key":        `{"id":"u_1","action":"now","key":"RWQ",` + origin + `}`,
		"no action":    `{"id":"u_1",` + origin + `}`,
		"another word": `{"id":"u_1","action":"install",` + origin + `}`,
		"a bad id":     `{"id":"../u","action":"now",` + origin + `}`,
		"nothing":      `null`,
	} {
		var c Command
		if err := json.Unmarshal([]byte(`{"kind":"self_update","self_update":`+payload+`}`), &c); err == nil {
			t.Errorf("%s was decoded as %+v", name, c.SelfUpdate)
		}
	}
	var c Command
	if err := json.Unmarshal([]byte(`{"kind":"self_update","cancel":{"id":"r_1"},"self_update":{"id":"u_1","action":"now",`+origin+`}}`), &c); err == nil {
		t.Error("a self_update took a cancel along")
	}
}

func TestSelfUpdateAsk_IsAReleasesVersion(t *testing.T) {
	var ask SelfUpdateAsk
	if err := json.Unmarshal([]byte(`{"version":"v0.22.0"}`), &ask); err != nil || ask.Version != "v0.22.0" {
		t.Errorf("%+v, %v", ask, err)
	}
	for _, bad := range []string{`{}`, `{"version":""}`, `{"version":"0.22.0"}`, `{"version":"v0.22"}`, `{"version":"v0.22.0-rc1"}`,
		`{"version":"v0.22.0\n"}`, `{"version":"latest"}`, `{"version":"v0.22.0","url":"x"}`, `{"version":"v` + strings.Repeat("1", 9) + `.0.0"}`} {
		if err := json.Unmarshal([]byte(bad), &SelfUpdateAsk{}); err == nil {
			t.Errorf("%s was decoded", bad)
		}
	}
}

// Both settings are said when off: a control plane tells off from an agent that
// does not say.
func TestSelfUpdateStatus_SaysOffAndNothingMore(t *testing.T) {
	b, err := json.Marshal(SelfUpdateStatus{Installer: SelfUpdateByLatem})
	if want := `{"automatic":false,"web":false,"installer":"latem"}`; err != nil || string(b) != want {
		t.Errorf("%s, %v; want %s", b, err, want)
	}
}

func TestSupportsSelfUpdate(t *testing.T) {
	for v, want := range map[string]bool{"": false, "2.9": false, "2.18": false, "2.19": true, "2.20": true, "3.0": true} {
		if SupportsSelfUpdate(v) != want {
			t.Errorf("%q: %v", v, !want)
		}
	}
}

// None ends a run.
func TestSelfUpdateCodes_AreNoRunOutcome(t *testing.T) {
	for _, c := range []ErrorCode{ErrUpdateOff, ErrUpdateUnavailable, ErrUpdateConfig, ErrUpdateHeld} {
		if c.Valid() {
			t.Errorf("%s counts as a run's", c)
		}
	}
}
