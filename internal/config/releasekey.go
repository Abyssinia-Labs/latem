package config

import (
	"fmt"

	"github.com/Abyssinia-Labs/latem/internal/release"
)

// ReleaseKey is the owner's passkey, whose signature lets one deploy of a ref
// in a repository's release_refs run here (A129). Empty until a person pins one
// at the machine's terminal with `latem release-key set`, and every release is
// refused until then. Nothing from off the machine writes it or suggests one.
type ReleaseKey struct {
	// PublicKey is the passkey's, in COSE's form as base64url. The whole key,
	// and not its fingerprint, because that is short enough to match on
	// purpose.
	PublicKey string `toml:"public_key"`
	// Origin is the page it signs on.
	Origin string `toml:"origin"`
}

// Key is the pinned key, or nil when there is none.
func (k ReleaseKey) Key() (*release.Key, error) {
	if k == (ReleaseKey{}) {
		return nil, nil
	}
	return release.ParseKey(k.PublicKey, k.Origin)
}

// Fingerprint is the pinned key's, or "" when there is none.
func (k ReleaseKey) Fingerprint() string {
	key, err := k.Key()
	if key == nil || err != nil {
		return ""
	}
	return key.Fingerprint()
}

func validateReleaseKey(cfg *Config) []error {
	if _, err := cfg.ReleaseKey.Key(); err != nil {
		return []error{fmt.Errorf("release_key: %w; `latem release-key set` writes both of its lines", err)}
	}
	return nil
}
