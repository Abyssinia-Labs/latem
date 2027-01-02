package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/Abyssinia-Labs/latem/internal/registry"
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

// ReleaseSettings is a digest of what cfg says about releases: the pinned key,
// each entry's release_refs, and each repository's release_environments. Two
// configs with the same one hold the same jobs and take the same releases. A
// digest, because the lists have no small bound and the agent's status file,
// which it is for, has one.
func (c *Config) ReleaseSettings() string {
	said := struct {
		Key          ReleaseKey
		Refs         map[string][]string
		Environments map[string][]string
	}{c.ReleaseKey, map[string][]string{}, map[string][]string{}}
	of := c.GitHubOf()
	for key, r := range c.Repos {
		if len(r.ReleaseRefs) > 0 {
			said.Refs[key+" "+of[key]] = r.ReleaseRefs
		}
	}
	for _, slug := range of {
		var names []string
		for _, n := range c.ReleaseEnvironmentsOf(slug) {
			names = append(names, registry.FoldEnvironment(n))
		}
		if slices.Sort(names); len(names) > 0 {
			said.Environments[slug] = names
		}
	}
	// Strings in maps and slices, which always encode, and maps in order.
	b, _ := json.Marshal(said)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
