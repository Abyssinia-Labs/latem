package config

import (
	"slices"
	"strings"
	"testing"
)

// withReleaseEnvironments writes the list into repos.app, with its name on
// GitHub.
func withReleaseEnvironments(names string) string {
	return strings.Replace(minimalValid, `allowed_refs = ["main"]`,
		"allowed_refs = [\"main\"]\ngithub = \"Acme/App\"\nrelease_environments = ["+names+"]", 1)
}

func TestReleaseEnvironments_AWrongListDoesNotLoad(t *testing.T) {
	noName := strings.Replace(strings.Replace(withReleaseEnvironments(`"production"`), "github = \"Acme/App\"\n", "", 1),
		"git@github.com:me/app.git", "git@git.example.com:me/app.git", 1)
	for name, tc := range map[string]struct{ body, want string }{
		"no name on GitHub": {noName, "needs the repository's name on GitHub"},
		"two spellings":     {withReleaseEnvironments(`"Prod EU", "prod_eu"`), "one environment here"},
		"an empty name":     {withReleaseEnvironments(`" "`), "empty name"},
	} {
		if _, err := Load(newFixture(t, tc.body).Opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if cfg, err := Load(newFixture(t, withReleaseEnvironments(`"production"`)).Opts); err != nil || !cfg.NeedsRelease("acme/app", "production") {
		t.Errorf("a good one: %v", err)
	}
}

func TestNeedsRelease_ByTheRepositorysNameOnGitHub(t *testing.T) {
	c := &Config{Repos: map[string]*Repo{
		"app":    {GitHub: "Acme/App", ReleaseEnvironments: []string{"Prod EU"}},
		"app-2":  {URL: "https://github.com/acme/app.git", ReleaseEnvironments: []string{"prod_eu", "store"}},
		"plain":  {GitHub: "acme/App"},
		"other":  {GitHub: "acme/other"},
		"nohost": {URL: "https://git.example.com/acme/app.git"},
	}}
	if got := c.ReleaseEnvironmentsOf("ACME/app"); !slices.Equal(got, []string{"Prod EU", "store"}) {
		t.Errorf("the list = %q", got)
	}
	for _, tc := range []struct {
		repository, environment string
		want                    bool
	}{
		{"acme/app", "prod eu", true},
		{"acme/app", "PROD-EU", true},
		{"Acme/App", "Store", true},
		{"acme/app", "staging", false},
		{"acme/app", "", false},
		{"acme/other", "store", false},
		{"", "store", false},
	} {
		if got := c.NeedsRelease(tc.repository, tc.environment); got != tc.want {
			t.Errorf("NeedsRelease(%q, %q) = %v", tc.repository, tc.environment, got)
		}
	}
	want := map[string]string{"app": "acme/app", "app-2": "acme/app", "plain": "acme/app", "other": "acme/other"}
	got := c.GitHubOf()
	if len(got) != len(want) {
		t.Errorf("GitHubOf = %v", got)
	}
	for key, slug := range want {
		if got[key] != slug {
			t.Errorf("GitHubOf[%s] = %q", key, got[key])
		}
	}
}

func TestReload_AppliesTheReleaseEnvironments(t *testing.T) {
	f := newFixture(t, minimalValid)
	cfg, err := Load(f.Opts)
	if err != nil {
		t.Fatal(err)
	}
	r := NewReloader(cfg)
	f.rewrite(t, withReleaseEnvironments(`"production"`))
	next, deferred, err := r.Reload()
	if err != nil || len(deferred) != 0 || !next.NeedsRelease("acme/app", "production") {
		t.Errorf("deferred %v, %v", deferred, err)
	}
}
