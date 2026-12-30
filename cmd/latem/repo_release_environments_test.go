package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/logstream"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

const askedWhetherAnyIsLeft = "is nothing of these left running? [y/N]"

func releaseEnvironments(t *testing.T, s terminalSession, dir string, args ...string) (screen, stderr string, err error) {
	t.Helper()
	return atTerminal(t, s, append([]string{"repo", "release-environments", "--config-dir", dir}, args...)...)
}

// databaseIn is the machine's database in dir, for a test to put runs into.
func databaseIn(t *testing.T, dir string) *store.DB {
	t.Helper()
	db, err := store.Open(t.Context(), loadConfigIn(t, dir).Paths.DB, logstream.NewRedactor())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestReleaseEnvironments_AreWrittenOnceAPersonSaysYes(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	reloads := noAgentRunning(t)
	for name, s := range map[string]terminalSession{
		"enter":     {prompt: askedToWrite, answer: ""},
		"too early": {typeAhead: "y", prompt: askedToWrite, answer: ""},
	} {
		if _, _, err := releaseEnvironments(t, s, dir, "app", "production"); exitCode(err) != ExitFailure || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%s: exit %d (%v), or it wrote", name, exitCode(err), err)
		}
	}
	screen, stderr, err := releaseEnvironments(t, saysYes, dir, "me/app", "production", "Prod EU")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, screen, stderr)
	}
	if got := loadConfigIn(t, dir).Repos["app"].ReleaseEnvironments; !slices.Equal(got, []string{"production", "Prod EU"}) {
		t.Errorf("the list = %q", got)
	}
	lacks(t, screen, "me/app, repos.app", "production, Prod EU", "each push to main", "`latem run`")
	lacks(t, stderr, "wrote release_environments of repos.app", "no release can run yet: no passkey is pinned", releaseKeySetCommand)

	// Another one is added to them, and one that is there, however it is
	// spelled, asks nothing.
	if _, _, err := releaseEnvironments(t, saysYes, dir, "app", "PRODUCTION", "store"); err != nil {
		t.Fatal(err)
	}
	if got := loadConfigIn(t, dir).Repos["app"].ReleaseEnvironments; !slices.Equal(got, []string{"production", "Prod EU", "store"}) {
		t.Errorf("the list = %q", got)
	}
	if _, stderr, err := releaseEnvironments(t, terminalSession{}, dir, "app", "prod_eu"); err != nil || !strings.Contains(stderr, "nothing was changed") {
		t.Errorf("one that is there: %v\n%s", err, stderr)
	}
	if *reloads != 3 {
		t.Errorf("%d reloads", *reloads)
	}
}

func TestReleaseEnvironments_OffTakesThemOutOfEveryEntryOfTheRepository(t *testing.T) {
	body := strings.Replace(baseConfig, `allowed_refs = ["main"]`,
		"allowed_refs = [\"main\"]\nrelease_environments = [\"production\", \"store\"]\n\n[repos.app-2]\nurl = \"https://github.com/Me/App\"\n"+
			"allowed_refs = [\"main\"]\nrelease_environments = [\"Production\"]", 1)
	dir := configDirWith(t, body)
	noAgentRunning(t)

	screen, _, err := releaseEnvironments(t, terminalSession{prompt: askedToWrite, answer: ""}, dir, "me/app", "--off", "production")
	if err == nil || readConfigFile(t, dir) != body {
		t.Fatalf("Enter took it away: %v", err)
	}
	lacks(t, screen, "without your passkey")
	if _, _, err := releaseEnvironments(t, saysYes, dir, "me/app", "--off", "production"); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfigIn(t, dir)
	if got := cfg.ReleaseEnvironmentsOf("me/app"); !slices.Equal(got, []string{"store"}) || cfg.Repos["app-2"].ReleaseEnvironments != nil {
		t.Errorf("left: %q, %+v", got, cfg.Repos["app-2"])
	}
	if _, stderr, err := releaseEnvironments(t, terminalSession{}, dir, "app", "--off", "prodution"); err != nil || !strings.Contains(stderr, "the ones that do: store") {
		t.Errorf("one that isn't there: %v\n%s", err, stderr)
	}
	if _, _, err := releaseEnvironments(t, saysYes, dir, "app-2", "--off", "store"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readConfigFile(t, dir), "release_environments") {
		t.Error("an older latem would not start with this file")
	}
}

func TestReleaseEnvironments_AsksForTheNameOnGitHubFirst(t *testing.T) {
	body := strings.Replace(baseConfig, "https://github.com/me/app.git", "/srv/git/app.git", 1)
	dir := configDirWith(t, body)
	noAgentRunning(t)
	const asked = "owner/name: "
	for _, answer := range []string{"", "app"} {
		if _, _, err := releaseEnvironments(t, terminalSession{prompt: asked, answer: answer}, dir, "app", "production"); err == nil || readConfigFile(t, dir) != body {
			t.Errorf("with %q for a name: %v, or it wrote", answer, err)
		}
	}
	s := terminalSession{prompt: asked, answer: "me/app", later: []terminalAnswer{{askedToWrite, "y"}}}
	if screen, stderr, err := releaseEnvironments(t, s, dir, "app", "production"); err != nil {
		t.Fatalf("%v\n%s\n%s", err, screen, stderr)
	}
	if cfg := loadConfigIn(t, dir); cfg.Repos["app"].GitHub != "me/app" || !cfg.NeedsRelease("me/app", "production") {
		t.Errorf("repos.app = %+v", cfg.Repos["app"])
	}
}

func TestReleaseEnvironments_RefusesWhatIsNoChange(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	for name, c := range map[string]struct {
		args []string
		code int
		says string
	}{
		"nothing to write":  {[]string{"app"}, ExitUsage, "give the environments"},
		"off what":          {[]string{"app", "--off"}, ExitUsage, "give the environments"},
		"two spellings":     {[]string{"app", "Prod EU", "prod_eu"}, ExitUsage, "one environment here"},
		"close and a name":  {[]string{"app", "--close", "production"}, ExitUsage, "--close goes alone"},
		"another machine's": {[]string{"other", "production"}, ExitFailure, "no repo"},
	} {
		_, _, err := releaseEnvironments(t, terminalSession{}, dir, c.args...)
		if exitCode(err) != c.code || !strings.Contains(err.Error(), c.says) || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%s: exit %d (%v)", name, exitCode(err), err)
		}
	}
	for _, args := range [][]string{{"production"}, {"--off", "Prod EU"}, {"--close"}} {
		_, err := latemIn(t, dir, "y\n", append([]string{"repo", "release-environments", "app"}, args...)...)
		if exitCode(err) != ExitNoTerminal || readConfigFile(t, dir) != baseConfig {
			t.Errorf("%v without a terminal: exit %d (%v)", args, exitCode(err), err)
		}
	}
}

func TestReleaseEnvironments_FailWhileTheRunningAgentHasTheOldOnes(t *testing.T) {
	for name, c := range notTakenBy {
		dir := configDirWith(t, baseConfig)
		fakeReload(t, func(config.Paths) (agent.ReloadStatus, error) { return c.status, c.err })
		// The second time the file has it already, and that is no success.
		for _, s := range []terminalSession{saysYes, {}} {
			_, _, err := releaseEnvironments(t, s, dir, "app", "production")
			if exitCode(err) != ExitFailure || !loadConfigIn(t, dir).NeedsRelease("me/app", "production") {
				t.Fatalf("%s: exit %d (%v)", name, exitCode(err), err)
			}
			lacks(t, err.Error(), "goes by the release_environments it had", c.do)
		}
	}
}

// It names what still runs, and what a person has to look for.
func TestReleaseEnvironments_NamesWhatIsNotOver(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	noAgentRunning(t)
	db := databaseIn(t, dir)
	run := func(id, repo string, begin bool) {
		t.Helper()
		if err := db.Create(t.Context(), store.Run{ID: id, Repo: repo, Ref: "main", Job: "deploy", State: protocol.StateQueued, CreatedAt: time.Now(),
			Workflow: &store.WorkflowRun{Workflow: ".github/workflows/deploy.yml"}}); err != nil {
			t.Fatal(err)
		}
		if err := db.Enqueue(t.Context(), id, 0); err != nil {
			t.Fatal(err)
		}
		if !begin {
			return
		}
		if err := db.Claim(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		for _, s := range []protocol.RunState{protocol.StatePreparing, protocol.StateRunning} {
			if err := db.Transition(t.Context(), id, s, protocol.Update{State: s, Runner: "linux"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Begin(t.Context(), id, "me/"+repo); err != nil {
			t.Fatal(err)
		}
	}
	run("r_going", "app", true)
	run("r_queued", "app", false)
	run("r_other", "other", true)
	for _, c := range []store.OpenCleanup{
		{RunID: "r_left", Repo: "app", GitHub: "me/app", Runner: "old-mac", What: "the agent stopped while it ran", At: time.Now()},
		{RunID: "r_elsewhere", Repo: "other", GitHub: "me/other", Runner: "old-mac", What: "x", At: time.Now()},
		{RunID: store.RunnerCleanup("linux"), Runner: "linux", What: "no answer", At: time.Now()},
	} {
		if err := db.RecordCleanup(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}

	_, stderr, err := releaseEnvironments(t, saysYes, dir, "app", "production")
	if err != nil {
		t.Fatal(err)
	}
	lacks(t, stderr, "r_going  deploy of .github/workflows/deploy.yml, on linux", "r_left on old-mac", "the agent stopped while it ran",
		"earlier jobs of any repository on linux", "latem repo release-environments me/app --close")
	if strings.Contains(stderr, "r_queued") || strings.Contains(stderr, "r_other") || strings.Contains(stderr, "r_elsewhere") {
		t.Errorf("it names what isn't this repository's, or hasn't begun:\n%s", stderr)
	}

	cfg := loadConfigIn(t, dir)
	got := newTestDoctor("linux", t.TempDir(), nil, cfg, nil).checkReleases(t.Context())
	if len(got) != 1 || got[0].Level != levelWarn {
		t.Fatalf("doctor: %+v", got)
	}
	lacks(t, strings.Join(slices.Concat([]string{got[0].Detail}, got[0].Fix, got[0].Manual, got[0].Notes), "\n"),
		"production", releaseKeySetCommand, "r_left on old-mac", "--close")

	open := func() int {
		t.Helper()
		list, err := db.OpenCleanups(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	screen, _, err := releaseEnvironments(t, terminalSession{prompt: askedWhetherAnyIsLeft, answer: ""}, dir, "app", "--close")
	if err == nil || open() != 3 {
		t.Errorf("Enter closed them: %v, %d open", err, open())
	}
	lacks(t, screen, "r_left on old-mac", "earlier jobs of any repository")
	if _, _, err := releaseEnvironments(t, terminalSession{prompt: askedWhetherAnyIsLeft, answer: "y"}, dir, "me/app", "--close"); err != nil || open() != 1 {
		t.Errorf("closing them: %v, %d open", err, open())
	}
	if _, stderr, err := releaseEnvironments(t, terminalSession{}, dir, "app", "--close"); err != nil || !strings.Contains(stderr, "no clean-up is open") {
		t.Errorf("twice: %v\n%s", err, stderr)
	}
}

func TestRepoList_AndTheKeySayWhichEnvironmentsNeedARelease(t *testing.T) {
	body := strings.Replace(baseConfig, `allowed_refs = ["main"]`,
		"allowed_refs = [\"main\"]\nrelease_environments = [\"production\"]\n\n[repos.app-2]\nurl = \"https://github.com/me/app\"\nallowed_refs = [\"main\"]", 1) + pinnedKey(t)
	dir := configDirWith(t, body)
	out, err := latemIn(t, dir, "", "repo", "list")
	if err != nil || strings.Count(out, "\tproduction\n") != 2 {
		t.Errorf("repo list: %v\n%s", err, out)
	}
	if out, err = latemIn(t, dir, "", "release-key", "show"); err != nil || !strings.Contains(out, "me/app    environments production") {
		t.Errorf("release-key show: %v\n%s", err, out)
	}
	var b strings.Builder
	setupReleases(&b, loadConfigIn(t, dir))
	lacks(t, b.String(), "me/app: release environments production — signed by ")
	// A machine that never ran anything has nothing open, and gets no database.
	if got := newTestDoctor("linux", t.TempDir(), nil, loadConfigIn(t, dir), nil).checkReleases(t.Context()); len(got) != 1 || got[0].Level != levelPass {
		t.Errorf("doctor: %+v", got)
	}
	if found, _ := filepath.Glob(filepath.Join(dir, "*.db")); len(found) != 0 {
		t.Errorf("doctor made %v", found)
	}
}

// saysYesAfter is a person who says yes once another command has changed
// old to new in config.toml.
func saysYesAfter(t *testing.T, dir, old, changed string) terminalSession {
	s := saysYes
	s.meanwhile = func() {
		body := readConfigFile(t, dir)
		if !strings.Contains(body, old) {
			t.Errorf("%q is not in config.toml", old)
		}
		writeConfigFile(t, dir, strings.Replace(body, old, changed, 1))
	}
	return s
}

func TestReleaseEnvironments_WhatChangedDuringTheQuestionStays(t *testing.T) {
	refs := `allowed_refs = ["main"]`
	with := func(names string) string { return refs + "\nrelease_environments = [" + names + "]" }
	for name, c := range map[string]struct {
		before, during string
		args           []string
		want           []string
	}{
		"one added to an empty list":     {refs, with(`"testing"`), []string{"app", "staging"}, []string{"testing", "staging"}},
		"one added to a list":            {with(`"production"`), with(`"production", "testing"`), []string{"app", "staging"}, []string{"production", "testing", "staging"}},
		"the same one":                   {refs, with(`"Staging"`), []string{"app", "staging"}, []string{"Staging"}},
		"one that is gone is asked for":  {with(`"staging"`), refs, []string{"app", "staging", "store"}, []string{"staging", "store"}},
		"one added while another is off": {with(`"production", "staging"`), with(`"production", "staging", "testing"`), []string{"app", "--off", "staging"}, []string{"production", "testing"}},
		"one added while the last is off": {with(`"staging"`), with(`"staging", "testing"`), []string{"app", "--off", "staging"},
			[]string{"testing"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := configDirWith(t, strings.Replace(baseConfig, refs, c.before, 1))
			noAgentRunning(t)
			if screen, stderr, err := releaseEnvironments(t, saysYesAfter(t, dir, c.before, c.during), dir, c.args...); err != nil {
				t.Fatalf("%v\n%s\n%s", err, screen, stderr)
			}
			if got := loadConfigIn(t, dir).Repos["app"].ReleaseEnvironments; !slices.Equal(got, c.want) {
				t.Errorf("the list = %q, want %q", got, c.want)
			}
		})
	}
}

func TestReleaseEnvironments_WritesNothingForARepositoryNobodyWasAskedAbout(t *testing.T) {
	listed := strings.Replace(baseConfig, `allowed_refs = ["main"]`, "allowed_refs = [\"main\"]\nrelease_environments = [\"staging\"]", 1)
	for name, args := range map[string][]string{"add": {"app", "production"}, "off": {"app", "--off", "staging"}} {
		dir := configDirWith(t, listed)
		noAgentRunning(t)
		_, _, err := releaseEnvironments(t, saysYesAfter(t, dir, "github.com/me/app", "github.com/me/other"), dir, args...)
		if err == nil || !strings.Contains(err.Error(), "nothing was written") ||
			readConfigFile(t, dir) != strings.Replace(listed, "github.com/me/app", "github.com/me/other", 1) {
			t.Errorf("%s: %v\n%s", name, err, readConfigFile(t, dir))
		}
	}
}

// Without a name on GitHub an entry is known by its URL alone.
func TestReleaseEnvironments_AnUnnamedEntryIsItsURL(t *testing.T) {
	body := strings.Replace(baseConfig, "https://github.com/me/app.git", "/srv/git/app.git", 1)
	for name, c := range map[string]struct {
		during string
		writes bool
	}{
		"another repository":        {strings.Replace(body, "/srv/git/app.git", "/srv/git/other.git", 1), false},
		"the name that was typed":   {strings.Replace(body, "/srv/git/app.git\"", "/srv/git/app.git\"\ngithub = \"me/app\"", 1), true},
		"another name than typed":   {strings.Replace(body, "/srv/git/app.git\"", "/srv/git/app.git\"\ngithub = \"me/other\"", 1), false},
		"the same with another ref": {strings.Replace(body, `["main"]`, `["main", "next"]`, 1), true},
	} {
		dir := configDirWith(t, body)
		noAgentRunning(t)
		s := terminalSession{prompt: "owner/name: ", answer: "me/app", later: []terminalAnswer{{askedToWrite, "y"}},
			meanwhile: func() { writeConfigFile(t, dir, c.during) }}
		_, _, err := releaseEnvironments(t, s, dir, "app", "production")
		if c.writes && (err != nil || !loadConfigIn(t, dir).NeedsRelease("me/app", "production")) ||
			!c.writes && (err == nil || !strings.Contains(err.Error(), "nothing was written") || readConfigFile(t, dir) != c.during) {
			t.Errorf("%s: %v\n%s", name, err, readConfigFile(t, dir))
		}
	}
}
