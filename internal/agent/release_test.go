package agent

import (
	"slices"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

// What the heartbeat says of releases (A129): whose this machine takes, on
// which page, and for which refs. Never the key itself, and nothing at all
// where none is set.
func TestHealth_SaysWhoseReleasesThisMachineTakes(t *testing.T) {
	cfg := newConfigDir(t, configOptions{})
	ta := newTestAgent(t, cfg, nil)
	if h := ta.health(t.Context()); h.ReleaseKey != "" || h.ReleaseOrigin != "" || h.Repos[0].ReleaseRefs != nil {
		t.Errorf("without either setting: %+v", h)
	}

	cfg = newConfigDir(t, configOptions{})
	key := config.ReleaseKey{PublicKey: releasetest.New(t).PublicKey(), Origin: releasetest.Origin}
	cfg.ReleaseKey, cfg.Repos["app"].ReleaseRefs = key, []string{"*-fix-*"}
	h := newTestAgent(t, cfg, nil).health(t.Context())
	if h.ReleaseKey != key.Fingerprint() || h.ReleaseOrigin != releasetest.Origin || !slices.Equal(h.Repos[0].ReleaseRefs, []string{"*-fix-*"}) {
		t.Errorf("health = %q, %q, %+v", h.ReleaseKey, h.ReleaseOrigin, h.Repos)
	}
}
