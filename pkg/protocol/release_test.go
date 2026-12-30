package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func releaseCommand(release string) string {
	return `{"kind":"run","run":{"id":"r1","repo":"app","workflow_run_id":"w1","workflow":".github/workflows/deploy.yml","job":"deploy","ref":"refs/heads/fix-1",
		"sha":"0123456789012345678901234567890123456789",
		"event":{"name":"push","ref":"refs/heads/fix-1","sha":"0123456789012345678901234567890123456789"},"release":` + release + `}}`
}

const wholeAssertion = `{"authenticator_data":"YQ","client_data":"Yg","signature":"Yw"}`

func TestCommandUnmarshal_ARunMayCarryTheTextThatWasSigned(t *testing.T) {
	// Every byte of it counts, so what JSON escaped comes out as it was.
	const signed = `{"a":"<é & \"quotes\">","b":1}`
	text, _ := json.Marshal(signed)
	var c Command
	if err := json.Unmarshal([]byte(releaseCommand(`{"intent":`+string(text)+`,"assertion":`+wholeAssertion+`}`)), &c); err != nil {
		t.Fatal(err)
	}
	if c.Run.Release == nil || c.Run.Release.Intent != signed || c.Run.Release.Assertion.Signature != "Yw" {
		t.Fatalf("release = %+v", c.Run.Release)
	}
	back, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var again Command
	if err := json.Unmarshal(back, &again); err != nil || *again.Run.Release != *c.Run.Release {
		t.Errorf("it does not come back the same: %+v, %v", again.Run.Release, err)
	}
}

// Its size and its shape are refused before anything in it is decoded, and
// such a command never becomes a run.
func TestCommandUnmarshal_RefusesAReleaseThatIsTooLargeOrNotWhole(t *testing.T) {
	assertion := func(n int) string {
		return `{"authenticator_data":"YQ","client_data":"` + strings.Repeat("a", n-4) + `","signature":"Yw"}`
	}
	intent := func(n int) string {
		return `{"intent":"` + strings.Repeat("a", n) + `","assertion":` + wholeAssertion + `}`
	}
	for name, tc := range map[string]struct {
		release string
		ok      bool
	}{
		"the largest intent":     {intent(MaxReleaseIntentBytes), true},
		"a larger intent":        {intent(MaxReleaseIntentBytes + 1), false},
		"the largest assertion":  {`{"intent":"{}","assertion":` + assertion(MaxReleaseAssertionBytes) + `}`, true},
		"a larger assertion":     {`{"intent":"{}","assertion":` + assertion(MaxReleaseAssertionBytes+1) + `}`, false},
		"no intent":              {`{"assertion":` + wholeAssertion + `}`, false},
		"no assertion":           {`{"intent":"{}"}`, false},
		"no signature":           {`{"intent":"{}","assertion":{"authenticator_data":"YQ","client_data":"Yg"}}`, false},
		"nothing":                {`{}`, false},
		"a field nobody knows":   {`{"intent":"{}","command":"id","assertion":` + wholeAssertion + `}`, false},
		"one in the assertion":   {`{"intent":"{}","assertion":{"authenticator_data":"YQ","client_data":"Yg","signature":"Yw","key":"x"}}`, false},
		"an intent not as text":  {`{"intent":{"v":"latem.release.v1"},"assertion":` + wholeAssertion + `}`, false},
		"a signature as numbers": {`{"intent":"{}","assertion":{"authenticator_data":"YQ","client_data":"Yg","signature":[1,2]}}`, false},
	} {
		var c Command
		if err := json.Unmarshal([]byte(releaseCommand(tc.release)), &c); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A release names a job of a workflow. A jobs.yaml job has none to name.
func TestCommandUnmarshal_RefusesAReleaseWithoutAWorkflow(t *testing.T) {
	const bare = `{"kind":"run","run":{"id":"r1","repo":"app","job":"deploy","ref":"fix-1"`
	var c Command
	if err := json.Unmarshal([]byte(bare+`}}`), &c); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(bare+`,"release":{"intent":"{}","assertion":`+wholeAssertion+`}}}`), &c); err == nil {
		t.Error("accepted")
	}
}
