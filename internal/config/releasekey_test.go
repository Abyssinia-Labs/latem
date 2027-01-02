package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

func releaseKeyTable(publicKey, origin string) string {
	return "\n[release_key]\npublic_key = \"" + publicKey + "\"\norigin = \"" + origin + "\"\n"
}

func withReleaseRefs(patterns string) string {
	return strings.Replace(minimalValid, `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\nrelease_refs = ["+patterns+"]", 1)
}

func TestReleaseSettings_AreOffUnlessWritten(t *testing.T) {
	cfg, err := Load(newFixture(t, minimalValid).Opts)
	if err != nil {
		t.Fatal(err)
	}
	if key, err := cfg.ReleaseKey.Key(); key != nil || err != nil || cfg.ReleaseKey.Fingerprint() != "" {
		t.Errorf("a key nobody pinned: %v, %v", key, err)
	}
	if len(cfg.Repos["app"].ReleaseRefs) != 0 || !cfg.Repos["app"].Policy().Trusts("refs/heads/main") {
		t.Errorf("repos.app = %+v", cfg.Repos["app"])
	}
}

func TestReleaseSettings_AWrongOneDoesNotLoad(t *testing.T) {
	key, good := releasetest.New(t).PublicKey(), "https://gatherd.dev"
	for name, tc := range map[string]struct{ body, want string }{
		"a pull request's ref": {withReleaseRefs(`"refs/pull/*/head"`), "A85"},
		"a bad pattern":        {withReleaseRefs(`"fix-["`), "not a valid glob"},
		"a key cut short":      {minimalValid + releaseKeyTable(key[:80], good), "release_key"},
		"a fingerprint":        {minimalValid + releaseKeyTable("2DA4-5F2C-D1F9-C8E6", good), "release_key"},
		"an origin with http":  {minimalValid + releaseKeyTable(key, "http://gatherd.dev"), "release_key"},
		"a key and no origin":  {minimalValid + "\n[release_key]\npublic_key = \"" + key + "\"\n", "release_key"},
		"an origin and no key": {minimalValid + "\n[release_key]\norigin = \"" + good + "\"\n", "release_key"},
		"a key it has not":     {minimalValid + releaseKeyTable(key, good) + "trusted = true\n", "trusted"},
	} {
		if _, err := Load(newFixture(t, tc.body).Opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A machine may take nothing but fixes, and that is a config that can run
// something.
func TestReleaseRefs_AloneAreARepositoryThatCanRun(t *testing.T) {
	body := strings.Replace(withReleaseRefs(`"*-fix-*"`), "allowed_refs = [\"main\"]\n", "", 1)
	if _, err := Load(newFixture(t, body).Opts); err != nil {
		t.Error(err)
	}
}

// A54: pinning a key, or taking it away, needs no restart.
func TestReload_AppliesTheReleaseSettings(t *testing.T) {
	f := newFixture(t, minimalValid)
	cfg, err := Load(f.Opts)
	if err != nil {
		t.Fatal(err)
	}
	r := NewReloader(cfg)
	f.rewrite(t, withReleaseRefs(`"*-fix-*"`)+releaseKeyTable(releasetest.New(t).PublicKey(), "https://gatherd.dev"))
	next, deferred, err := r.Reload()
	if err != nil || len(deferred) != 0 {
		t.Fatalf("deferred %v, %v", deferred, err)
	}
	if next.ReleaseKey.Fingerprint() == "" || !slices.Equal(next.Repos["app"].ReleaseRefs, []string{"*-fix-*"}) {
		t.Errorf("not applied: %+v", next.Repos["app"])
	}
	f.rewrite(t, minimalValid)
	if next, deferred, err = r.Reload(); err != nil || len(deferred) != 0 || next.ReleaseKey != (ReleaseKey{}) || len(next.Repos["app"].ReleaseRefs) != 0 {
		t.Errorf("not taken away: %+v, deferred %v, %v", next.ReleaseKey, deferred, err)
	}
}

func TestReleaseSettings_ChangeWithWhatHoldsAJobAndWithNothingElse(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	of := func(body string) string {
		t.Helper()
		cfg, err := Load(newFixture(t, body).Opts)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.ReleaseSettings()
	}
	with := func(line string) string {
		return strings.Replace(minimalValid, `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\n"+line, 1)
	}
	seen := map[string]string{}
	for name, body := range map[string]string{
		"nothing":             minimalValid,
		"a key":               minimalValid + releaseKeyTable(key, "https://gatherd.dev"),
		"it on another page":  minimalValid + releaseKeyTable(key, "https://gatherd.example"),
		"another key":         minimalValid + releaseKeyTable(releasetest.New(t).PublicKey(), "https://gatherd.dev"),
		"an environment":      with(`release_environments = ["production"]`),
		"two environments":    with(`release_environments = ["production", "store"]`),
		"a branch":            with(`release_refs = ["*-fix-*"]`),
		"a branch by another": with(`release_refs = ["fix-*"]`),
	} {
		got := of(body)
		if other, ok := seen[got]; ok {
			t.Errorf("%s and %s are the same", name, other)
		}
		seen[got] = name
	}
	if of(with(`release_environments = ["store", "Production"]`)) != of(with(`release_environments = ["production", "store"]`)) {
		t.Error("the order or the spelling of an environment is a change")
	}
	if of(minimalValid) != of(minimalValid+"\n# a note\n") {
		t.Error("something else is a change")
	}
}
