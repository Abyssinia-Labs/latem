// Package release verifies that a machine's owner signed exactly one job
// (amendment A129).
//
// A fix ships from its own branch, which an agent wrote. The control plane
// holds that deploy until the owner's passkey has signed what would run, and
// sends the signature with the job. This package is the machine's half: it
// checks the signature against a public key that a person pinned at the
// machine's terminal, and compares what was signed with the job in hand. So
// the control plane can carry a release and cannot make one.
//
// It takes a frame's content from outside the trust boundary, so nothing here
// is lenient: sizes come first ([protocol.Release]), each encoding has one
// accepted form, and what does not parse in exactly one way is refused.
//
// It reads no file and no clock and knows no run. internal/run decides when it
// is asked, and what a refusal does.
package release

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// DefaultOrigin is where the owner's passkey signs: Gatherd's page.
const DefaultOrigin = "https://gatherd.dev"

// Key is the passkey a machine takes releases from: its public key, and the
// one page it may have signed on.
type Key struct {
	public      *ecdsa.PublicKey
	origin      string
	relyingID   string
	fingerprint string
}

// ParseKey reads a pinned key: the passkey's COSE bytes as base64url, and the
// origin that asks for its signatures.
func ParseKey(publicKey, origin string) (*Key, error) {
	host, err := originHost(origin)
	if err != nil {
		return nil, err
	}
	raw, err := decode(publicKey)
	if err != nil {
		return nil, fmt.Errorf("the public key is not base64url: %w", err)
	}
	x, y, err := parseCOSE(raw)
	if err != nil {
		return nil, fmt.Errorf("the public key is not a passkey's ES256 key: %w", err)
	}
	// Uncompressed SEC 1. This is also what refuses a point that is not on the
	// curve, and the point at infinity.
	public, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		return nil, errors.New("the public key is not a point on P-256")
	}
	return &Key{public: public, origin: origin, relyingID: host, fingerprint: fingerprint(raw)}, nil
}

// Fingerprint is the key in a few characters, for a person to compare on two
// screens: the first 8 bytes of the SHA-256 of its COSE bytes, as Gatherd and
// Latem show it. It is enough to notice a mistake, and too short against
// somebody who can choose the key, so nothing is ever looked up by it.
func (k *Key) Fingerprint() string { return k.fingerprint }

// Origin is the page the key signs on.
func (k *Key) Origin() string { return k.origin }

func fingerprint(cose []byte) string {
	sum := sha256.Sum256(cose)
	h := strings.ToUpper(hex.EncodeToString(sum[:8]))
	return h[0:4] + "-" + h[4:8] + "-" + h[8:12] + "-" + h[12:16]
}

// originHost checks an origin as a browser writes one into client data, and
// returns its host, which is the passkey's relying party id.
func originHost(origin string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" ||
		origin != "https://"+u.Host || origin != strings.ToLower(origin) {
		return "", fmt.Errorf("origin %q is not one: write it as %s, with no path and in small letters", origin, DefaultOrigin)
	}
	return u.Hostname(), nil
}

// decode reads base64url as WebAuthn's JSON has it. One text for one value:
// no padding, no other alphabet, no bits left over, and none of the line
// breaks that encoding/base64 skips.
func decode(s string) ([]byte, error) {
	if s == "" {
		return nil, errors.New("it is empty")
	}
	if strings.ContainsAny(s, "\r\n") {
		return nil, errors.New("it has a line break in it")
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, errors.New("it has a character that does not belong, or padding")
	}
	return b, nil
}
