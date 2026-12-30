package release_test

import (
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

var now = time.Unix(1_800_000_000, 0)

func pinned(t *testing.T, p *releasetest.Passkey) *release.Key {
	t.Helper()
	k, err := release.ParseKey(p.PublicKey(), releasetest.Origin)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	return k
}

func intent() releasetest.Intent {
	return releasetest.NewIntent(now).With("ref", "refs/heads/fix").
		With("sha", strings.Repeat("a", 40)).With("workflowSha256", strings.Repeat("1", 64))
}

func TestOpen_TakesWhatTheOwnerSigned(t *testing.T) {
	p := releasetest.New(t)
	i, err := pinned(t, p).Open(*p.Release(intent().Text()))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if i.ApprovalID != "approval1" || i.Environment != "production" || i.Attempt != 1 || !i.ShownAt.Equal(now) {
		t.Errorf("it read %+v", i)
	}
}

// Latem Cloud's own vector (testdata/README.md): the same text gives the same
// challenge there and here. Its text is from before an intent named its event,
// so with a signature it is refused for that and for nothing before it.
func TestOpen_AgreesWithLatemCloudOnTheChallenge(t *testing.T) {
	raw, err := os.ReadFile("testdata/latem-cloud-release-intent.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct{ JCS, SHA256, Challenge string }
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	// Its digest is over what the challenge is over, written in hexadecimal.
	sum := sha256.Sum256([]byte("latem.release.v1\x00" + vector.JCS))
	if hex.EncodeToString(sum[:]) != vector.SHA256 || releasetest.Encode(sum[:]) != vector.Challenge {
		t.Fatal("the vector does not agree with itself")
	}
	p := releasetest.New(t)
	a := releasetest.Honest(vector.JCS)
	a.Client["challenge"] = vector.Challenge // theirs, not the helper's own
	_, err = pinned(t, p).Open(*p.Sign(vector.JCS, a))
	if err == nil || !strings.Contains(err.Error(), "it has no event") {
		t.Errorf("got %v, want the challenge taken and the event missed", err)
	}
	whole := strings.Replace(vector.JCS, `"expiresAt"`, `"event":"push","expiresAt"`, 1)
	i, err := pinned(t, p).Open(*p.Release(whole))
	if err != nil {
		t.Fatalf("with an event: %v", err)
	}
	if i.Repository != "test/app" || i.Inputs["artifact"] != "b2" || i.Ref != "refs/tags/incident/i1-1" {
		t.Errorf("it read %+v", i)
	}
}

func TestOpen_RefusesAnAnswerThatIsNotTheOwnersToThisPage(t *testing.T) {
	p := releasetest.New(t)
	text := intent().Text()
	key := pinned(t, p)
	client := func(name string, v any) func(*releasetest.Answer) {
		return func(a *releasetest.Answer) { a.Client[name] = v }
	}
	for name, change := range map[string]func(*releasetest.Answer){
		"made, not asked for":             client("type", "webauthn.create"),
		"another page":                    client("origin", "https://gatherd.dev.example"),
		"another scheme":                  client("origin", "http://gatherd.dev"),
		"a page inside another":           client("crossOrigin", true),
		"a crossOrigin that is no answer": client("crossOrigin", "false"),
		"a page around it":                client("topOrigin", "https://example.com"),
		"another challenge":               client("challenge", strings.Repeat("A", 43)),
		"a padded challenge": func(a *releasetest.Answer) {
			a.Client["challenge"] = a.Client["challenge"].(string) + "="
		},
		"no challenge":        func(a *releasetest.Answer) { delete(a.Client, "challenge") },
		"a passkey elsewhere": func(a *releasetest.Answer) { a.Host = "example.com" },
		"nobody there":        func(a *releasetest.Answer) { a.Flags = 0x04 },
		"nobody checked":      func(a *releasetest.Answer) { a.Flags = 0x01 },
		"more than it says":   func(a *releasetest.Answer) { a.Extra = []byte{0xa0} },
		"a field twice": func(a *releasetest.Answer) {
			b, _ := json.Marshal(a.Client)
			a.ClientText = strings.Replace(string(b), "{", `{"origin":"https://example.com",`, 1)
		},
		"a page that is no JSON": func(a *releasetest.Answer) { a.ClientText = "{" },
	} {
		t.Run(name, func(t *testing.T) {
			a := releasetest.Honest(text)
			change(&a)
			if _, err := key.Open(*p.Sign(text, a)); err == nil {
				t.Error("it was taken")
			}
		})
	}
}

// What a passkey may add is no reason to refuse: a browser's own field, and
// extensions that the flags announce.
func TestOpen_TakesWhatAPasskeyMayAdd(t *testing.T) {
	p := releasetest.New(t)
	text := intent().Text()
	a := releasetest.Honest(text)
	a.Client["other_keys_can_be_added_here"] = "do not compare clientDataJSON against a template"
	delete(a.Client, "crossOrigin")
	a.Flags, a.Extra = a.Flags|0x80, []byte{0xa0}
	if _, err := pinned(t, p).Open(*p.Sign(text, a)); err != nil {
		t.Error(err)
	}
}

func TestOpen_RefusesASignatureThatIsNotThePinnedKeysOverTheseBytes(t *testing.T) {
	p := releasetest.New(t)
	text := intent().Text()
	key := pinned(t, p)
	good := p.Release(text)
	if _, err := key.Open(*good); err != nil {
		t.Fatal(err)
	}
	der, err := base64.RawURLEncoding.DecodeString(good.Assertion.Signature)
	if err != nil {
		t.Fatal(err)
	}
	var rs struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &rs); err != nil {
		t.Fatal(err)
	}
	raw := append(rs.R.FillBytes(make([]byte, 32)), rs.S.FillBytes(make([]byte, 32))...)

	for name, change := range map[string]func(*protocol.Release){
		"another key":              func(r *protocol.Release) { *r = *releasetest.New(t).Release(text) },
		"cut off":                  func(r *protocol.Release) { r.Assertion.Signature = releasetest.Encode(der[:len(der)-1]) },
		"with more after it":       func(r *protocol.Release) { r.Assertion.Signature = releasetest.Encode(append(der, 0)) },
		"as 64 raw bytes":          func(r *protocol.Release) { r.Assertion.Signature = releasetest.Encode(raw) },
		"padded":                   func(r *protocol.Release) { r.Assertion.Signature += "=" },
		"with a line break":        func(r *protocol.Release) { r.Assertion.Signature += "\n" },
		"in the other alphabet":    func(r *protocol.Release) { r.Assertion.ClientData = "+/" + r.Assertion.ClientData[2:] },
		"over another intent":      func(r *protocol.Release) { r.Intent = intent().With("sha", strings.Repeat("b", 40)).Text() },
		"over the same, spaced":    func(r *protocol.Release) { r.Intent = " " + r.Intent },
		"with another page's data": func(r *protocol.Release) { r.Assertion.ClientData = p.Release("{}").Assertion.ClientData },
		"with cut passkey data": func(r *protocol.Release) {
			r.Assertion.AuthenticatorData = r.Assertion.AuthenticatorData[:40]
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := *p.Release(text)
			change(&r)
			if _, err := key.Open(r); err == nil {
				t.Error("it was taken")
			}
		})
	}
}

// Signed by the right key, and still not something to read: a page that could
// be made to show one thing while the machine reads another.
func TestOpen_RefusesASignedTextThatReadsInMoreThanOneWay(t *testing.T) {
	p := releasetest.New(t)
	key := pinned(t, p)
	text := intent().Text()
	first := func(field string) string { return "{" + field + "," + text[1:] }
	for name, signed := range map[string]string{
		"a field twice":            first(`"sha":"` + strings.Repeat("b", 40) + `"`),
		"a field twice, escaped":   first(`"\u0073ha":"` + strings.Repeat("b", 40) + `"`),
		"a field twice, deep":      first(`"live":[{"a":1,"a":2}]`),
		"another version":          intent().With("v", "latem.release.v2").Text(),
		"another audience":         intent().With("aud", "https://app.latem.example").Text(),
		"another action":           intent().With("action", "back").Text(),
		"an attempt in quotes":     intent().With("attempt", "1").Text(),
		"an attempt with a point":  strings.Replace(text, `"attempt":1`, `"attempt":1.0`, 1),
		"an attempt as a power":    strings.Replace(text, `"attempt":1`, `"attempt":1e0`, 1),
		"an attempt below nothing": strings.Replace(text, `"attempt":1`, `"attempt":-1`, 1),
		"a number nobody reads":    first(`"pr":1.5`),
		"a number readers round":   first(`"pr":9007199254740993`),
		"a number past all":        first(`"pr":99999999999999999999`),
		"a name in other capitals": strings.Replace(text, `"sha"`, `"SHA"`, 1),
		"an input that is no text": intent().With("inputs", map[string]any{"a": 1}).Text(),
		"no inputs":                intent().With("inputs", nil).Text(),
		"an empty approval":        intent().With("approvalId", "").Text(),
		"an endless approval":      intent().With("approvalId", strings.Repeat("a", 257)).Text(),
		"something after it":       text + "{}",
		"a list":                   "[" + text + "]",
		"a comma too many":         text[:len(text)-1] + ",}",
		"bytes that are no text":   strings.Replace(text, "approval1", "approval\xff", 1),
		"objects without an end":   first(`"x":` + strings.Repeat("[", 40) + strings.Repeat("]", 40)),
		"nothing":                  "null",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := key.Open(*p.Release(signed)); err == nil {
				t.Error("it was taken")
			}
		})
	}
	// A field it does not know is no reason: Latem Cloud's page has more.
	if _, err := key.Open(*p.Release(first(`"new":{"a":[1,null,true]}`))); err != nil {
		t.Errorf("a new field: %v", err)
	}
}
