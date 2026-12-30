// Package releasetest is a passkey for tests: it signs releases as an owner's
// would, with a key made for the test.
package releasetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Origin and Host are the page the passkey signs on.
const (
	Origin = "https://gatherd.dev"
	Host   = "gatherd.dev"
)

// Passkey is one of the owner's.
type Passkey struct {
	t   testing.TB
	key *ecdsa.PrivateKey
}

// New makes a passkey.
func New(t testing.TB) *Passkey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("making a passkey: %v", err)
	}
	return &Passkey{t: t, key: key}
}

// Point is the public key's two coordinates.
func (p *Passkey) Point() (x, y []byte) {
	p.t.Helper()
	b, err := p.key.PublicKey.Bytes()
	if err != nil {
		p.t.Fatalf("the public key: %v", err)
	}
	return b[1:33], b[33:]
}

// COSE is the public key as WebAuthn has it.
func (p *Passkey) COSE() []byte {
	x, y := p.Point()
	out := append([]byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}, x...)
	return append(append(out, 0x22, 0x58, 0x20), y...)
}

// PublicKey is what a person copies from Gatherd.
func (p *Passkey) PublicKey() string { return Encode(p.COSE()) }

// Encode is base64url without padding.
func Encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Intent is a release's fields, for a test to change one of.
type Intent map[string]any

// With is the intent with one field changed.
func (i Intent) With(name string, v any) Intent {
	out := maps.Clone(i)
	out[name] = v
	return out
}

// Text is the canonical text: encoding/json sorts a map's names, and the tests
// use none that it would escape.
func (i Intent) Text() string {
	b, err := json.Marshal(i)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// NewIntent is a release shown just before now.
func NewIntent(now time.Time) Intent {
	return Intent{
		"v": "latem.release.v1", "aud": "https://app.latem.dev", "action": "ship",
		"approvalId": "approval1", "machineId": "m_1", "repository": "acme/app",
		"environment": "production", "attempt": 1, "jobKey": "deploy", "event": "push",
		"workflowPath": ".github/workflows/deploy.yml", "inputs": map[string]string{},
		"shownAt": now.Unix(), "expiresAt": now.Add(time.Hour).Unix(),
	}
}

// Answer is what the passkey and the browser say, for a test to change.
type Answer struct {
	Client map[string]any
	// ClientText replaces Client when it is set.
	ClientText string
	Host       string
	Flags      byte
	// Extra follows the authenticator data's counter.
	Extra []byte
}

// Honest is the answer to being asked for intent on Origin.
func Honest(intent string) Answer {
	sum := sha256.Sum256([]byte("latem.release.v1\x00" + intent))
	return Answer{
		Client: map[string]any{
			"type": "webauthn.get", "challenge": Encode(sum[:]), "origin": Origin, "crossOrigin": false,
		},
		Host: Host, Flags: 0x05 | 0x18, // present, verified, and synchronized
	}
}

// Release is the owner releasing intent.
func (p *Passkey) Release(intent string) *protocol.Release {
	p.t.Helper()
	return p.Sign(intent, Honest(intent))
}

// Sign signs an answer as it is, so what is wrong in it is signed too.
func (p *Passkey) Sign(intent string, a Answer) *protocol.Release {
	p.t.Helper()
	client := []byte(a.ClientText)
	if a.ClientText == "" {
		var err error
		if client, err = json.Marshal(a.Client); err != nil {
			p.t.Fatalf("client data: %v", err)
		}
	}
	host := sha256.Sum256([]byte(a.Host))
	auth := append(append(host[:], a.Flags, 0, 0, 0, 0), a.Extra...)
	hash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, auth...), hash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	if err != nil {
		p.t.Fatalf("signing: %v", err)
	}
	return &protocol.Release{Intent: intent, Assertion: protocol.ReleaseAssertion{
		AuthenticatorData: Encode(auth), ClientData: Encode(client), Signature: Encode(sig),
	}}
}
