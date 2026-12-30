package release

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Authenticator data (WebAuthn §6.1): the hash of the relying party's id, one
// byte of flags, and a counter of four, before anything optional.
const (
	authDataBytes = 32 + 1 + 4

	flagUserPresent  = 1 << 0
	flagUserVerified = 1 << 2
	flagExtraData    = 1<<6 | 1<<7 // a credential, or extensions, follow
)

// Open verifies a release's signature and returns what was signed.
//
// The counter in the authenticator data is not looked at, on purpose. It is
// there to notice a copied authenticator, a passkey that is synchronized
// between devices always answers 0, and one that counts would only make this
// machine refuse a release because another machine had seen a later one. What
// keeps a release from being used twice is its approvalId, which the caller
// spends.
func (k *Key) Open(r protocol.Release) (*Intent, error) {
	clientData, err := decode(r.Assertion.ClientData)
	if err != nil {
		return nil, fmt.Errorf("its client_data is not base64url: %w", err)
	}
	authData, err := decode(r.Assertion.AuthenticatorData)
	if err != nil {
		return nil, fmt.Errorf("its authenticator_data is not base64url: %w", err)
	}
	signature, err := decode(r.Assertion.Signature)
	if err != nil {
		return nil, fmt.Errorf("its signature is not base64url: %w", err)
	}

	if err := k.checkClientData(string(clientData), challenge(r.Intent)); err != nil {
		return nil, err
	}
	if err := k.checkAuthenticatorData(authData); err != nil {
		return nil, err
	}
	// What a passkey signs: its own data, then the hash of the page's.
	clientHash := sha256.Sum256(clientData)
	signed := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	// ASN.1 DER and nothing else, which is WebAuthn's form for ES256: the 64
	// raw bytes that JOSE writes are refused. A signature has a second valid
	// form with the other s. Neither gets a second run, so it does not matter.
	if !ecdsa.VerifyASN1(k.public, signed[:], signature) {
		return nil, fmt.Errorf("it is not signed by the passkey pinned on this machine (%s)", k.fingerprint)
	}

	i, err := readIntent(r.Intent)
	if err != nil {
		return nil, fmt.Errorf("what was signed is not a release this machine can read: %w", err)
	}
	return i, nil
}

// challenge is the WebAuthn challenge of an intent: SHA-256 over the version,
// a zero byte and the text, so that a signature for anything else the owner's
// passkey signs is never one for a release.
func challenge(intent string) string {
	sum := sha256.Sum256([]byte(version + "\x00" + intent))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// checkClientData reads what the browser says of the page that asked.
func (k *Key) checkClientData(text, want string) error {
	o, err := parseObject(text)
	if err != nil {
		return fmt.Errorf("its client_data cannot be read: %w", err)
	}
	if t, err := o.text("type"); err != nil || t != "webauthn.get" {
		return errors.New("it is not a passkey's answer to being asked to sign")
	}
	if origin, err := o.text("origin"); err != nil || origin != k.origin {
		return fmt.Errorf("it was signed on %q, and this machine takes one signed on %s", origin, k.origin)
	}
	// A page inside another one shows the owner less than they think they see.
	if cross, ok := o["crossOrigin"]; o.has("topOrigin") || ok && cross != false {
		return errors.New("it was signed on a page inside another page")
	}
	got, err := o.text("challenge")
	if err != nil || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return errors.New("the passkey signed something else than this intent")
	}
	return nil
}

// checkAuthenticatorData reads what the passkey says of itself.
func (k *Key) checkAuthenticatorData(data []byte) error {
	if len(data) < authDataBytes {
		return errors.New("its authenticator_data is cut short")
	}
	flags := data[32]
	if len(data) > authDataBytes && flags&flagExtraData == 0 {
		return errors.New("its authenticator_data has more in it than it says")
	}
	if host := sha256.Sum256([]byte(k.relyingID)); subtle.ConstantTimeCompare(data[:32], host[:]) != 1 {
		return fmt.Errorf("the passkey that signed it is not one of %s", k.relyingID)
	}
	if flags&flagUserPresent == 0 {
		return errors.New("nobody was there when the passkey signed it")
	}
	if flags&flagUserVerified == 0 {
		return errors.New("the passkey did not check who signed it, by face, finger or code")
	}
	return nil
}
