package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The request a control plane reads (A121), pinned byte for byte. A field
// renamed here is a decode failure in latem-cloud's gateway, which reads it
// strictly; this is the diff that says so first.
func TestIDTokenRequest_Encoding(t *testing.T) {
	b, err := json.Marshal(IDTokenRequest{
		RunID:    "r7k9m2p4q6r8s0t2",
		Audience: "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/latem/providers/latem",
	})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"run_id":"r7k9m2p4q6r8s0t2","audience":"//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/latem/providers/latem"}`
	if string(b) != want {
		t.Errorf("encoded\n%s\nwant\n%s", b, want)
	}
	if IDTokenFrameKind != "id_token" {
		t.Errorf("IDTokenFrameKind = %q, want id_token", IDTokenFrameKind)
	}
}

func TestIDTokenRequest_Accepts(t *testing.T) {
	for _, body := range []string{
		`{"run_id":"r1","audience":"//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/latem/providers/latem"}`,
		`{"run_id":"r1","audience":"https://apple-broker.example/testflight"}`,
		`{"run_id":"r1","audience":"sts.amazonaws.com"}`,
		// Printable ASCII includes the space; an allowlist decides whether it
		// is anybody's audience.
		`{"run_id":"r1","audience":"a b"}`,
		`{"run_id":"r1","audience":"` + strings.Repeat("a", MaxAudienceLength) + `"}`,
	} {
		var r IDTokenRequest
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Errorf("refused %s: %v", body, err)
		}
	}
}

// A request names a run and one audience, and nothing else: no claim, no
// lifetime, no second audience. A job that could say more could write its own
// token.
func TestIDTokenRequest_Refuses(t *testing.T) {
	tests := map[string]string{
		"no audience":               `{"run_id":"r1"}`,
		"an empty audience":         `{"run_id":"r1","audience":""}`,
		"an audience too long":      `{"run_id":"r1","audience":"` + strings.Repeat("a", MaxAudienceLength+1) + `"}`,
		"an audience with a tab":    `{"run_id":"r1","audience":"a\tb"}`,
		"an audience with a NUL":    `{"run_id":"r1","audience":"a\u0000b"}`,
		"an audience with DEL":      `{"run_id":"r1","audience":"a\u007fb"}`,
		"a non-ASCII audience":      `{"run_id":"r1","audience":"https://exämple.com"}`,
		"a list of audiences":       `{"run_id":"r1","audience":["a","b"]}`,
		"no run id":                 `{"audience":"a"}`,
		"a run id that traverses":   `{"run_id":"../../x","audience":"a"}`,
		"a run id with a dot":       `{"run_id":"r.1","audience":"a"}`,
		"a claim of its own":        `{"run_id":"r1","audience":"a","sub":"repo:acme/app:ref:refs/heads/main"}`,
		"a lifetime of its own":     `{"run_id":"r1","audience":"a","expires_in":86400}`,
		"a repository of its own":   `{"run_id":"r1","audience":"a","repository":"acme/app"}`,
		"an environment of its own": `{"run_id":"r1","audience":"a","environment":"production"}`,
		"not an object":             `"r1"`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			var r IDTokenRequest
			if err := json.Unmarshal([]byte(body), &r); err == nil {
				t.Fatalf("accepted %s, want refusal", body)
			}
		})
	}
}

func TestValidateAudience_Boundaries(t *testing.T) {
	if err := ValidateAudience(strings.Repeat("a", MaxAudienceLength)); err != nil {
		t.Errorf("an audience of exactly %d bytes was refused: %v", MaxAudienceLength, err)
	}
	if err := ValidateAudience(strings.Repeat("a", MaxAudienceLength+1)); err == nil {
		t.Errorf("an audience of %d bytes was accepted", MaxAudienceLength+1)
	}
	// Every printable ASCII character, space to tilde, is allowed.
	var all strings.Builder
	for c := byte(' '); c <= '~'; c++ {
		all.WriteByte(c)
	}
	if err := ValidateAudience(all.String()); err != nil {
		t.Errorf("printable ASCII was refused: %v", err)
	}
}

// The control plane's hello decides whether the frame is sent at all. Compared
// as numbers: 2.10 is after 2.9, and 2.11 is the first that takes it.
func TestSupportsIDToken(t *testing.T) {
	tests := map[string]bool{
		"2.11": true,
		"2.12": true,
		"2.20": true,
		"3.0":  true,
		"2.10": false,
		"2.9":  false,
		"2.1":  false, // not 2.10, and not 2.11 read as text
		"1.99": false,
		"":     false,
		"2":    false,
		"2.":   false,
		"x.y":  false,
		"2.x":  false,
		"-3.0": false,
		"2.-1": false,
	}
	for v, want := range tests {
		if got := SupportsIDToken(v); got != want {
			t.Errorf("SupportsIDToken(%q) = %v, want %v", v, got, want)
		}
	}
	if !SupportsIDToken(Version) {
		t.Errorf("this package's own Version, %s, does not support id_token", Version)
	}
}

// An ack answering an id_token request, pinned: the token and its expiry on an
// acceptance, a code on a refusal, and neither field on any other ack.
func TestAck_IDTokenEncoding(t *testing.T) {
	exp := time.Date(2026, 12, 14, 14, 5, 12, 0, time.UTC)
	tests := []struct {
		ack  Ack
		want string
	}{
		{
			Ack{OK: true, RunID: "r1", IDToken: "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.c2ln", ExpiresAt: &exp},
			`{"ok":true,"run_id":"r1","id_token":"eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.c2ln","expires_at":"2026-12-14T14:05:12Z"}`,
		},
		{
			Ack{RunID: "r1", Code: ErrIDTokenAudience, Error: "audience is not in this repository's allowlist"},
			`{"ok":false,"run_id":"r1","code":"E_ID_TOKEN_AUDIENCE","error":"audience is not in this repository's allowlist"}`,
		},
		{
			Ack{OK: true, RunID: "r1"},
			`{"ok":true,"run_id":"r1"}`,
		},
	}
	for _, tt := range tests {
		b, err := json.Marshal(tt.ack)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tt.want {
			t.Errorf("encoded\n%s\nwant\n%s", b, tt.want)
		}
		var back Ack
		if err := json.Unmarshal(b, &back); err != nil {
			t.Errorf("decoding what was encoded: %v\n%s", err, b)
		}
	}
}

func TestAck_Accepts(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6ImsxIn0.eyJpc3MiOiJodHRwczovL3Rva2VuLmxhdGVtLmRldiJ9.c2lnbmF0dXJl"
	for _, body := range []string{
		`{"ok":true}`,
		`{"ok":false,"run_id":"r1","code":"E_INTERNAL","error":"refused"}`,
		`{"ok":true,"run_id":"r1","id_token":"` + jwt + `","expires_at":"2026-12-14T14:05:12Z"}`,
		`{"ok":true,"run_id":"r1","id_token":"` + jwt + `","expires_at":"2026-12-14T14:05:12.345+01:00"}`,
		`{"ok":true,"id_token":"` + strings.Repeat("a", MaxIDTokenBytes) + `","expires_at":"2026-12-14T14:05:12Z"}`,
		`{"ok":false,"run_id":"r1","code":"E_ID_TOKEN_PERMISSION","error":"the job does not have id-token: write"}`,
	} {
		var a Ack
		if err := json.Unmarshal([]byte(body), &a); err != nil {
			t.Errorf("refused %s: %v", body, err)
		}
	}
}

// A token is only ever the answer to "yes". On a refusal, without its expiry,
// or in any shape but one printable word, it is refused, so the agent never
// hands a job something it would have to guess about.
func TestAck_Refuses(t *testing.T) {
	tests := map[string]string{
		"a token on a refusal":          `{"ok":false,"code":"E_ID_TOKEN_AUDIENCE","id_token":"a.b.c","expires_at":"2026-12-14T14:05:12Z"}`,
		"an expiry on a refusal":        `{"ok":false,"code":"E_ID_TOKEN_AUDIENCE","expires_at":"2026-12-14T14:05:12Z"}`,
		"a token with no expiry":        `{"ok":true,"id_token":"a.b.c"}`,
		"an expiry with no token":       `{"ok":true,"expires_at":"2026-12-14T14:05:12Z"}`,
		"a token with a space":          `{"ok":true,"id_token":"a.b c","expires_at":"2026-12-14T14:05:12Z"}`,
		"a token with a newline":        `{"ok":true,"id_token":"a.b\nc","expires_at":"2026-12-14T14:05:12Z"}`,
		"a non-ASCII token":             `{"ok":true,"id_token":"a.b.ç","expires_at":"2026-12-14T14:05:12Z"}`,
		"a token too long":              `{"ok":true,"id_token":"` + strings.Repeat("a", MaxIDTokenBytes+1) + `","expires_at":"2026-12-14T14:05:12Z"}`,
		"an expiry that is not RFC3339": `{"ok":true,"id_token":"a.b.c","expires_at":"14:05:12"}`,
		"an expiry in seconds":          `{"ok":true,"id_token":"a.b.c","expires_at":1797256512}`,
		"a token that is not a string":  `{"ok":true,"id_token":{"value":"a.b.c"},"expires_at":"2026-12-14T14:05:12Z"}`,
		"an unknown field":              `{"ok":true,"refresh_token":"x"}`,
		"a command smuggled in an ack":  `{"ok":true,"command":{"kind":"run"}}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			var a Ack
			if err := json.Unmarshal([]byte(body), &a); err == nil {
				t.Fatalf("accepted %s, want refusal", body)
			}
		})
	}
}

// The denial codes answer a request; none of them is a run outcome. A control
// plane that put one in an update would be told so by Valid.
func TestIDTokenDenials(t *testing.T) {
	codes := []ErrorCode{
		ErrIDTokenUnknownJob, ErrIDTokenUnsupported, ErrIDTokenAudience, ErrIDTokenDisabled,
		ErrIDTokenMachine, ErrIDTokenNotRunning, ErrIDTokenNotWorkflow, ErrIDTokenTenant,
		ErrIDTokenPermission, ErrIDTokenFork, ErrIDTokenEnvironment, ErrIDTokenLimit,
	}
	if len(codes) != len(idTokenDenials) {
		t.Errorf("%d codes listed here, %d in idTokenDenials", len(codes), len(idTokenDenials))
	}
	seen := map[ErrorCode]bool{}
	for _, c := range codes {
		if !strings.HasPrefix(string(c), "E_ID_TOKEN_") {
			t.Errorf("%s is not spelled E_ID_TOKEN_*", c)
		}
		if seen[c] {
			t.Errorf("%s is listed twice", c)
		}
		seen[c] = true
		if !c.IDTokenDenial() {
			t.Errorf("%s.IDTokenDenial() = false", c)
		}
		if c.Valid() {
			t.Errorf("%s is a run outcome; it answers an id_token request and never ends a run", c)
		}
	}
	for c := range errorTable {
		if c.IDTokenDenial() {
			t.Errorf("run outcome %s reports itself an id_token denial", c)
		}
	}
}
