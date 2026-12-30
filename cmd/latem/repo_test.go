package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// lsRemoteCall is one probe the fake saw.
type lsRemoteCall struct {
	url       string
	keepAgent bool
}

// fakeLsRemote answers `git ls-remote` without a network. answer is given
// whether the probe kept the ssh agent, which is the distinction verifyRepo
// draws.
func fakeLsRemote(t *testing.T, answer func(keepAgent bool) (string, error)) *[]lsRemoteCall {
	t.Helper()
	var calls []lsRemoteCall
	prev := lsRemote
	lsRemote = func(_ context.Context, url string, keepAgent bool) (string, error) {
		calls = append(calls, lsRemoteCall{url, keepAgent})
		return answer(keepAgent)
	}
	t.Cleanup(func() { lsRemote = prev })
	return &calls
}

func readable(head string) func(bool) (string, error) {
	return func(bool) (string, error) {
		return "ref: refs/heads/" + head + "\tHEAD\n0123456789abcdef0123456789abcdef01234567\tHEAD\n", nil
	}
}

func TestRepoAdd_WritesTheTableAndKeepsTheRestOfTheFile(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	calls := fakeLsRemote(t, readable("trunk"))
	reloads := noAgentRunning(t)

	out, err := latemIn(t, dir, "", "repo", "add", "Me/Latem-Cloud")
	if err != nil {
		t.Fatalf("repo add: %v\n%s", err, out)
	}
	if want := []lsRemoteCall{{"https://github.com/Me/Latem-Cloud.git", false}}; !slices.Equal(*calls, want) {
		t.Errorf("probes = %v, want one without the ssh agent: %v", *calls, want)
	}
	if *reloads != 1 {
		t.Errorf("asked the agent to reload %d times", *reloads)
	}

	body := readConfigFile(t, dir)
	if !strings.Contains(body, "# The operator's own note") {
		t.Error("the operator's comment was lost")
	}
	cfg := loadConfigIn(t, dir)
	r, ok := cfg.Repos["latem-cloud"]
	if !ok {
		t.Fatalf("no repos.latem-cloud:\n%s", body)
	}
	if r.URL != "https://github.com/Me/Latem-Cloud.git" {
		t.Errorf("url = %q", r.URL)
	}
	// The default branch the remote named, not a guessed "main".
	if want := []string{"trunk", "refs/pull/*/merge", "refs/pull/*/head"}; !slices.Equal(r.AllowedRefs, want) {
		t.Errorf("allowed_refs = %v, want %v", r.AllowedRefs, want)
	}
	if strings.Index(body, "[repos.latem-cloud]") > strings.Index(body, "[[runner]]") {
		t.Errorf("the new repo was not filed with the others:\n%s", body)
	}
	for _, want := range []string{"added repos.latem-cloud", "no agent is running", "latem workflows check", "latem secrets set --repo latem-cloud", "latem repo release-refs --help"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// The state `latem setup` leaves a machine in: a runner, and no repo yet.
func TestRepoAdd_IntoAConfigWithNoRepos(t *testing.T) {
	dir := configDirWith(t, "schema_version = 1\n\n[[runner]]\nname = \"linux\"\nexecutor = \"docker\"\nlabels = [\"linux\"]\n")
	fakeLsRemote(t, readable("main"))
	noAgentRunning(t)

	if out, err := latemIn(t, dir, "", "repo", "add", "me/app", "--key", "web", "--require-approval"); err != nil {
		t.Fatalf("repo add: %v\n%s", err, out)
	}
	r := loadConfigIn(t, dir).Repos["web"]
	if r == nil || !r.RequireApprovalOtherwise {
		t.Fatalf("repos.web = %+v", r)
	}
}

// A repository your shell can read and a service cannot is refused, because
// that is exactly the one that fails every run at fetch while every check
// typed by hand says it is fine.
func TestRepoAdd_RefusesWhatOnlyYourShellCanRead(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	fakeLsRemote(t, func(keepAgent bool) (string, error) {
		if keepAgent {
			return "", nil
		}
		return "git@github.com: Permission denied (publickey).\n", errors.New("exit status 128")
	})
	calls := noAgentRunning(t)

	_, err := latemIn(t, dir, "", "repo", "add", "me/private")
	if err == nil || !strings.Contains(err.Error(), "readable from your shell and not from a service") {
		t.Fatalf("want the shell-only diagnosis, got %v", err)
	}
	if readConfigFile(t, dir) != baseConfig {
		t.Error("a refused repo was written anyway")
	}
	if *calls != 0 {
		t.Error("the agent was asked to reload after nothing changed")
	}
}

func TestRepoAdd_RefusesAnUnreadableRepository(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	fakeLsRemote(t, func(bool) (string, error) {
		return "remote: Repository not found.\nfatal: repository 'https://github.com/me/nope.git/' not found\n",
			errors.New("exit status 128")
	})
	noAgentRunning(t)

	_, err := latemIn(t, dir, "", "repo", "add", "me/nope")
	if err == nil || !strings.Contains(err.Error(), "nothing was written") || !strings.Contains(err.Error(), "--no-verify") {
		t.Fatalf("want a refusal naming --no-verify, got %v", err)
	}
	if readConfigFile(t, dir) != baseConfig {
		t.Error("an unreadable repo was written anyway")
	}
}

// An account with no GitHub login at all: git wants a username for the https
// URL and may not ask. The advice is to log in, not the ssh-key advice for a
// failure nothing here involved — what a fresh macOS account was told.
func TestRepoAdd_AnAccountWithNoGitHubLogin(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	fakeLsRemote(t, func(bool) (string, error) {
		return "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n",
			errors.New("exit status 128")
	})
	noAgentRunning(t)

	_, err := latemIn(t, dir, "", "repo", "add", "me/private")
	if err == nil || !strings.Contains(err.Error(), "gh auth login --hostname github.com --git-protocol https") {
		t.Fatalf("want the login named as the fix, got %v", err)
	}
	if strings.Contains(err.Error(), "deploy key") || strings.Contains(err.Error(), "ssh agent") {
		t.Errorf("the deploy-key note is for ssh failures, not a missing login: %v", err)
	}
}

func TestRepoAdd_NoVerifyAndExplicitRefs(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	calls := fakeLsRemote(t, readable("main"))
	noAgentRunning(t)

	if out, err := latemIn(t, dir, "", "repo", "add", "https://github.com/me/site.git", "--no-verify",
		"--allowed-refs", "main,release/*"); err != nil {
		t.Fatalf("repo add: %v\n%s", err, out)
	}
	if len(*calls) != 0 {
		t.Errorf("--no-verify still probed: %v", *calls)
	}
	if got := loadConfigIn(t, dir).Repos["site"].AllowedRefs; !slices.Equal(got, []string{"main", "release/*"}) {
		t.Errorf("allowed_refs = %v", got)
	}
}

func TestRepoAdd_RefusesADuplicate(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	fakeLsRemote(t, readable("main"))
	noAgentRunning(t)

	if _, err := latemIn(t, dir, "", "repo", "add", "other/app"); err == nil || !strings.Contains(err.Error(), "already in") {
		t.Errorf("a second repos.app: %v", err)
	}
	if _, err := latemIn(t, dir, "", "repo", "add", "ME/APP", "--key", "again"); err == nil ||
		!strings.Contains(err.Error(), "already allowed, as repos.app") {
		t.Errorf("the same repository under a second key: %v", err)
	}
	if readConfigFile(t, dir) != baseConfig {
		t.Error("a refused duplicate changed the file")
	}
}

func TestRepoAdd_UsageErrors(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	for _, args := range [][]string{{"repo", "add"}, {"repo", "add", "not-a-slug"}, {"repo", "add", "https://gitlab.com/a/b.git"}} {
		if _, err := latemIn(t, dir, "", args...); exitCode(err) != ExitUsage {
			t.Errorf("%v: exit %d, want usage (%v)", args, exitCode(err), err)
		}
	}
}

func TestRepoList(t *testing.T) {
	dir := configDirWith(t, baseConfig+"\n[repos.local]\nurl = \"/srv/git/local.git\"\nallowed_refs = [\"main\"]\nrequire_approval_otherwise = true\nrelease_refs = [\"*-incident-fix-*\"]\n")
	out, err := latemIn(t, dir, "", "repo", "list", "--no-color")
	if err != nil {
		t.Fatal(err)
	}
	want := "KEY\tREPOSITORY\tALLOWED REFS\tURL\tRELEASE REFS\tRELEASE ENVIRONMENTS\n" +
		"app\tme/app\tmain\thttps://github.com/me/app.git\t-\t-\n" +
		"local\t-\tmain (+approval)\t/srv/git/local.git\t*-incident-fix-*\t-\n"
	if out != want {
		t.Errorf("repo list =\n%s\nwant\n%s", out, want)
	}
}

func TestRepoRemove(t *testing.T) {
	body := baseConfig + `
[repos.site]
url          = "https://github.com/me/site.git"
allowed_refs = ["main"]

[repos.site.environments.production.vars]
URL = "https://example.com"
`
	t.Run("by owner/name, with its environments", func(t *testing.T) {
		dir := configDirWith(t, body)
		calls := noAgentRunning(t)
		out, err := latemIn(t, dir, "", "repo", "remove", "me/site")
		if err != nil {
			t.Fatalf("repo remove: %v\n%s", err, out)
		}
		got := readConfigFile(t, dir)
		if strings.Contains(got, "site") {
			t.Errorf("repos.site survived:\n%s", got)
		}
		if !strings.Contains(got, "# The operator's own note") || loadConfigIn(t, dir).Repos["app"] == nil {
			t.Errorf("the rest of the file did not survive:\n%s", got)
		}
		if *calls != 1 {
			t.Errorf("reloads = %d", *calls)
		}
	})
	t.Run("an unknown repo", func(t *testing.T) {
		dir := configDirWith(t, body)
		noAgentRunning(t)
		_, err := latemIn(t, dir, "", "repo", "remove", "nope")
		if err == nil || !strings.Contains(err.Error(), "it has app, site") {
			t.Errorf("want the keys named, got %v", err)
		}
	})
}

func TestParseGitHubSlugAndRepoKey(t *testing.T) {
	for in, want := range map[string]string{
		"me/app":                        "me/app",
		"me/app.git":                    "me/app",
		"https://github.com/me/app":     "me/app",
		"git@github.com:me/Next.js.git": "me/Next.js",
	} {
		if got, err := parseGitHubSlug(in); err != nil || got != want {
			t.Errorf("parseGitHubSlug(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		"me/App":          "app",
		"me/Next.js":      "next.js",
		"me/my_repo":      "my_repo",
		"me/.dotfiles":    "dotfiles",
		"me/start-convex": "start-convex",
	} {
		if got := repoKeyFor(in); got != want {
			t.Errorf("repoKeyFor(%q) = %q, want %q", in, got, want)
		}
	}
}

// The probe is the agent's git, not the operator's shell: no ssh agent, no
// prompt, and none of the variables that point git at another repository.
func TestServiceGitEnv(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv("GIT_DIR", "/elsewhere/.git")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	env := serviceGitEnv(false)
	for _, kv := range env {
		for _, banned := range []string{"SSH_AUTH_SOCK=", "GIT_DIR=", "GIT_TERMINAL_PROMPT=1"} {
			if strings.HasPrefix(kv, banned) {
				t.Errorf("the service environment carries %s", kv)
			}
		}
	}
	if !slices.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Error("prompting is not turned off")
	}
	if !slices.Contains(serviceGitEnv(true), "SSH_AUTH_SOCK=/tmp/agent.sock") {
		t.Error("keepAgent did not keep the agent")
	}
}

// While a command waits for its turn, another one can file the repository
// under another key and give the old key away.
func TestRepoCommands_FindTheEntryOnceItIsTheirTurn(t *testing.T) {
	entry := func(key, name, more string) string {
		return "\n[repos." + key + "]\nurl = \"https://github.com/me/" + name + ".git\"\nallowed_refs = [\"main\"]\n" + more
	}
	rest := strings.Replace(baseConfig, "[repos.app]\nurl          = \"https://github.com/me/app.git\"\nallowed_refs = [\"main\"]\n", "", 1)
	const vars = "\n[repos.app.vars]\nV = \"theirs\"\n"
	moved := rest + entry("app", "other", vars) + entry("mine", "app", "\n[repos.mine.vars]\nV = \"1\"\n")
	gone := rest + entry("app", "other", vars)
	for name, args := range map[string][]string{
		"repo remove": {"repo", "remove", "me/app"},
		"vars set":    {"vars", "set", "--repo", "me/app", "V", "2"},
		"vars rm":     {"vars", "rm", "--repo", "me/app", "V"},
	} {
		during := func(t *testing.T, changed string) (*config.Config, error) {
			dir := configDirWith(t, baseConfig)
			noAgentRunning(t)
			paths := loadConfigIn(t, dir).Paths
			held, done := make(chan struct{}), make(chan error)
			go func() {
				done <- changeConfig(paths, func() error {
					close(held)
					time.Sleep(200 * time.Millisecond) // the command has read the config by then
					writeConfigFile(t, dir, changed)
					return nil
				})
			}()
			<-held
			_, err := latemIn(t, dir, "", args...)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			cfg := loadConfigIn(t, dir)
			if app := cfg.Repos["app"]; app == nil || app.Vars["V"] != "theirs" {
				t.Errorf("me/other's entry is %+v", app)
			}
			return cfg, err
		}
		t.Run(name, func(t *testing.T) {
			cfg, err := during(t, moved)
			if err != nil {
				t.Fatal(err)
			}
			if mine := cfg.Repos["mine"]; mine != nil && mine.Vars["V"] == "1" || mine == nil && args[1] != "remove" {
				t.Errorf("me/app's entry is %+v", mine)
			}
			if _, err := during(t, gone); err == nil || !strings.Contains(err.Error(), `no repo "me/app"`) {
				t.Errorf("me/app is gone: %v", err)
			}
		})
	}

	// By its key, it is the entry that had the key when the command began.
	dir := configDirWith(t, baseConfig)
	before := loadConfigIn(t, dir)
	writeConfigFile(t, dir, moved)
	if _, err := editRepo(before, "app", func(string, string) (string, error) { return "", nil }); err == nil ||
		!strings.Contains(err.Error(), "given to another repository meanwhile") || readConfigFile(t, dir) != moved {
		t.Errorf("by its key: %v", err)
	}
	bun, err := tools.Parse("bun-1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := giveRepoTool(before, "app", bun); err == nil || readConfigFile(t, dir) != moved {
		t.Errorf("a tool for another repository: %v", err)
	}
}
