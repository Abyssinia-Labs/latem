package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
)

// checkedSecrets is what `latem workflows check` finds of a job's secrets.
func checkedSecrets(cfg *config.Config, inv inventory, who secrets.Reader, names ...string) jobReport {
	jr := jobReport{runner: "linux-x64"}
	job := &registry.Job{Environment: who.Env, Secrets: names, SecretsFrom: who.From}
	checkSecrets(context.Background(), cfg, inv, who, job, &jr)
	return jr
}

func indexes(x ...*secrets.Index) inventory { return inventory{flat: x} }

// `latem workflows check` says beforehand what the run would say.
func TestWorkflowsCheck_NamesTheStoredNameARunWouldRefuse(t *testing.T) {
	cfg := testConfig(t.TempDir())
	app := func(env string) secrets.Reader { return secrets.Reader{Repo: "app", Env: env} }
	stored := indexes(secrets.NewIndex("file", "app__staging__KEY", "KEY"), secrets.NewIndex("keychain", "app__production__MY__KEY"),
		secrets.NewIndex("command", "MY__CMD"))
	bothForms := indexes(secrets.NewIndex("file", "MY__KEY"), secrets.NewIndex("keychain", "latem___MY_0_0KEY"))
	for _, tc := range []struct {
		inv       inventory
		who       secrets.Reader
		name, fix string
	}{
		{stored, app("production"), "MY__KEY", "latem secrets rename --stored app__production__MY__KEY --repo app --env production MY__KEY"},
		// It is staging's KEY, as it is stored: that is said first.
		{stored, app(""), "staging__KEY", "# only if it is meant as staging__KEY of repository app, and no job reads it as the other: " +
			"latem secrets rename --stored app__staging__KEY --repo app staging__KEY"},
		{stored, app(""), "app__staging__KEY", "# only if it is meant as app__staging__KEY of the whole machine, and no job reads it as the other: " +
			"latem secrets rename --stored app__staging__KEY app__staging__KEY"},
		{stored, app("staging"), "KEY", ""},
		{stored, app("production"), "KEY", ""},
		{stored, app(""), "MY__CMD", "# only if it is meant as MY__CMD of the whole machine, and no job reads it as the other: " +
			"whoever runs this machine renames it there to latem___MY_0_0CMD"},
		// Both forms are stored, and the store that is asked first has the old
		// one: that is where a run stops.
		{bothForms, app(""), "MY__KEY", "# only if it is meant as MY__KEY of the whole machine, and no job reads it as the other: " +
			"latem secrets rename --stored MY__KEY MY__KEY"},
		{indexes(bothForms.flat[1], bothForms.flat[0]), app(""), "MY__KEY", ""},
		// A job of .latem/jobs.yaml reads the machine's, whatever a repository has.
		{indexes(secrets.NewIndex("file", "latem___MY_0_0KEY", "app__MY__KEY")), secrets.Reader{}, "MY__KEY", ""},
		{indexes(secrets.NewIndex("file", "app__MY__KEY")), secrets.Reader{}, "MY__KEY", "latem secrets set MY__KEY"},
		{indexes(secrets.NewIndex("file", "app__MY__KEY")), secrets.Reader{}, "app__MY__KEY", "# only if it is meant as app__MY__KEY of the whole machine, and no job reads it as the other: " +
			"latem secrets rename --stored app__MY__KEY app__MY__KEY"},
		// It has no token minted for it either.
		{indexes(), secrets.Reader{}, "GITHUB_TOKEN", "latem secrets set GITHUB_TOKEN"},
		{indexes(), app(""), "GITHUB_TOKEN", ""},
	} {
		for _, called := range []bool{false, true} {
			who := tc.who
			if called {
				who.From = map[string]string{strings.ToUpper(tc.name): tc.name}
			}
			got := ""
			for _, f := range checkedSecrets(cfg, tc.inv, who, tc.name).findings {
				if last := len(f.fixes) - 1; last >= 0 {
					got += f.fixes[last]
				}
				if len(f.fixes) == 1 && strings.Contains(tc.fix, "only if") {
					t.Errorf("%+v: the other reading isn't said: %q", tc, f.fixes)
				}
				if f.level != levelFail {
					t.Errorf("%+v: %+v is no failure", tc, f)
				}
			}
			if got != tc.fix {
				t.Errorf("%s of %+v (called %v): fixes %q, want %q", tc.name, tc.who, called, got, tc.fix)
			}
		}
	}
}

// .latem/jobs.yaml goes through the check as its run does: the machine's own,
// and advice that a person can follow.
func TestWorkflowsCheck_JobsYAMLReadsTheMachines(t *testing.T) {
	dir := configDirWith(t, baseConfig)
	kc := fakeStores(t, true)
	noAgentRunning(t)
	fakeOrigin(t, "git@github.com:me/app.git")
	repo := checkout(t, map[string]string{"ci.yml": "on: [push]\njobs: {}\n"})
	if err := os.MkdirAll(filepath.Join(repo, ".latem"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".latem", "jobs.yaml"),
		[]byte("version: 1\njobs:\n  peek:\n    runs_on: [linux]\n    secrets: [MY__KEY, OTHER]\n    steps:\n      - run: ./x.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kc.items["latem___MY_0_0KEY"], kc.items["app__MY__KEY"], kc.items["app__OTHER"] = "x", "x", "x"
	out, _ := latemIn(t, dir, "", "workflows", "check", repo, "--no-color")
	if strings.Contains(out, "MY__KEY") || !strings.Contains(out, "latem secrets set OTHER") {
		t.Errorf("MY__KEY is stored for the machine, and OTHER for a repository alone:\n%s", out)
	}
}

// The vault keeps an environment's name as it is, and finds it as that.
func TestSecrets_TheVaultsEnvironmentIsTheOneItIsCalled(t *testing.T) {
	dir := configDirWith(t, secretsConfig+"\n[secrets]\nopenvault = true\n")
	kc := withOpenVaultStores(t, &fakeOpenVault{names: map[string][]string{"app": {"prod-eu/KEY", "prod-eu/up.jks"}, "latem-cloud": nil}})
	kc.items["app__prod_eu__OTHER"] = "x"
	for env, want := range map[string][]string{
		"prod-eu": {"app / prod-eu\tKEY\tvault\n", "app / prod-eu\tUP_JKS\tvault\n", "app / prod_eu\tOTHER\tkeychain\n"},
		"prod_eu": {"app / prod_eu\tOTHER\tkeychain\n"},
	} {
		out, err := latemIn(t, dir, "", "secrets", "list", "--no-color", "--repo", "app", "--env", env)
		if err != nil || strings.Count(out, "app /") != len(want) {
			t.Errorf("--env %s: %v\n%s", env, err, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("--env %s lacks %q:\n%s", env, w, out)
			}
		}
	}

	cfg := loadConfigIn(t, dir)
	stores, _ := newSecretStores(cfg.Paths)
	inv, err := secretInventory(context.Background(), cfg, stores)
	if err != nil {
		t.Fatal(err)
	}
	native := testConfig(dir)
	native.Runners[0].Executor = config.ExecutorNative
	for _, tc := range []struct {
		cfg       *config.Config
		env, name string
		missing   bool
		says      string
	}{
		{cfg, "prod-eu", "KEY", false, ""},
		{cfg, "prod_eu", "KEY", true, "no value"},
		{cfg, "prod-eu", "OTHER", false, ""},
		{native, "prod-eu", "UP_JKS", false, ""},
		{cfg, "prod-eu", "UP_JKS", false, "a vault file, which reaches a step only on a native runner"},
	} {
		jr := checkedSecrets(tc.cfg, inv, secrets.Reader{Repo: "app", Env: tc.env}, tc.name)
		text := ""
		for _, f := range jr.findings {
			text += f.text
		}
		if (len(jr.secrets) > 0) != tc.missing || (text == "") != (tc.says == "") || !strings.Contains(text, tc.says) {
			t.Errorf("%s in %s: missing %v, %q", tc.name, tc.env, jr.secrets, text)
		}
		if tc.says == "" && jr.fromVault != (tc.name != "OTHER") {
			t.Errorf("%s in %s: from the vault %v", tc.name, tc.env, jr.fromVault)
		}
	}
}

// A job that `latem try` starts has no token of its own, and stops at one that
// is stored under a name with two readings.
func TestCheckOwnToken_OnlyATryLooksItUp(t *testing.T) {
	who := secrets.Reader{Repo: "app", Env: "pro--duction"}
	job := &registry.Job{Environment: who.Env, Secrets: []string{workflow.TokenSecret}}
	for stored, want := range map[string]int{"app__pro__duction__GITHUB_TOKEN": 1, "app__GITHUB_TOKEN": 0, "KEY": 0} {
		inv := indexes(secrets.NewIndex("file", stored))
		var jr jobReport
		checkOwnToken(context.Background(), inv, who, job, &jr)
		if len(jr.findings) != want {
			t.Errorf("%s: %+v", stored, jr.findings)
		}
		if jr := checkedSecrets(testConfig(t.TempDir()), inv, who, workflow.TokenSecret); len(jr.findings) != 0 {
			t.Errorf("%s, minted: %+v", stored, jr.findings)
		}
	}
}

// partsVault is the vault with values, asked by the parts.
type partsVault map[string]string

func (partsVault) Name() string { return secrets.VaultStore }
func (p partsVault) Resolve(ctx context.Context, name string) (secrets.Value, error) {
	return p.ResolveIn(ctx, nil, name)
}

func (p partsVault) ResolveIn(_ context.Context, scope []string, name string) (secrets.Value, error) {
	if v, ok := p[strings.Join(append(slices.Clone(scope), name), "/")]; ok {
		return secrets.Value(v), nil
	}
	return nil, secrets.ErrNotFound
}

type heard struct{}

func (heard) Register([]byte) {}

// Over any stores and any job, the check says "refused" exactly when the run is
// refused, "no value" exactly when it finds none, and never takes one store's
// answer for another's. The run's side is what internal/run calls, over the
// values; [TestTheCheckSaysWhatARunDoes] there has whole runs.
func TestWorkflowsCheck_SaysWhatTheRunDoesForAnyStores(t *testing.T) {
	ctx := context.Background()
	rnd := rand.New(rand.NewPCG(61, 131)) //nolint:gosec // a test's
	cfg := testConfig(t.TempDir())
	cfg.Secrets.Vault = true
	pick := func(from ...string) string { return from[rnd.IntN(len(from))] }
	env := func() string { return pick("", "production", "prod-eu", "prod_eu", "pro--duction", "MY", "e_") }
	name := func() string { return pick("KEY", "MY__KEY", "_KEY", "MY", "app__KEY", "production__KEY") }
	repo := func() string { return pick("app", "app", "app-", "MY") }
	stored := func() string {
		l := secrets.Lookup{Name: name()}
		if rnd.IntN(4) > 0 {
			l.Scope = []string{repo()}
			if e := env(); e != "" {
				l.Scope = append(l.Scope, e)
			}
		}
		if rnd.IntN(2) == 0 {
			return secrets.ScopedName(l.Name, l.Scope...)
		}
		return l.String()
	}
	seen := map[string]int{}
	for i := range 6000 {
		dir := cfg.Paths.Dir
		var lines []string
		for range rnd.IntN(12) {
			lines = append(lines, stored()+"="+pick("", "of-the-file", "of-the-file"))
		}
		path := writeSecretsEnv(t, dir, strings.Join(lines, "\n")+"\n")
		kc := &memoryKeychain{items: map[string]string{}}
		for range rnd.IntN(10) {
			kc.items[stored()] = "of-the-keychain"
		}
		vault, entries := partsVault{}, map[string][]string{"app": {}}
		for range rnd.IntN(3) {
			entry := name()
			if e := env(); e != "" {
				entry = e + "/" + entry
			}
			vault["app/"+entry], entries["app"] = "of-the-vault", append(entries["app"], entry)
		}
		inv, err := secretInventory(ctx, cfg, secretStores{
			file: secrets.NewFileStore(path), keychain: kc, openvault: &fakeOpenVault{names: entries},
		})
		if err != nil {
			t.Fatal(err)
		}
		chain := secrets.NewChain(vault, secrets.NewFileProvider(path), kc)

		who, read := secrets.Reader{Repo: "app", Env: env()}, name()
		if rnd.IntN(3) == 0 {
			who.From = map[string]string{strings.ToUpper(read): pick("", name(), name())}
		}
		var missing []string
		if rnd.IntN(4) == 0 {
			who = secrets.Reader{}
			_, err = secrets.ResolveAll(ctx, chain, heard{}, []string{read})
			var e *secrets.Error
			if errors.As(err, &e) && e.Err == nil {
				missing, err = []string{read}, nil // none of them has it
			}
		} else {
			_, missing, err = secrets.ResolveAs(ctx, chain, heard{}, []string{read}, who.Lookups)
		}
		run := "it gets one"
		switch {
		case err != nil:
			run = "refused"
		case len(missing) > 0:
			run = "no value"
		}

		check := "it gets one"
		for _, f := range checkedSecrets(cfg, inv, who, read).findings {
			switch {
			case strings.HasPrefix(f.text, "this job is refused"):
				check = "refused"
			case strings.Contains(f.text, "no value") || strings.Contains(f.text, "does not pass"):
				check = "no value"
			}
		}
		if check != run {
			t.Fatalf("round %d: %s for %+v: the check says %q and the run %q (%v)\nfile %q\nkeychain %v\nvault %v",
				i, read, who, check, run, err, lines, kc.items, vault)
		}
		seen[fmt.Sprintf("%s, machine %v", run, who.Repo == "")]++
	}
	for _, run := range []string{"it gets one", "no value", "refused"} {
		for _, machine := range []string{"true", "false"} {
			if seen[run+", machine "+machine] < 100 {
				t.Errorf("only %v: this tests little", seen)
			}
		}
	}
}
