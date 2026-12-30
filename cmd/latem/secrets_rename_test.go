package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
)

const oldValue = "the-value-that-is-never-shown"

func writeSecretsEnv(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The command a refused run names makes that run's lookup answer, from either
// store, and shows names and no value.
func TestSecretsRename_MakesTheRefusedLookupAnswer(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		stored string
		l      secrets.Lookup
	}{
		{"app__production__MY__KEY", secrets.Lookup{Scope: []string{"app", "production"}, Name: "MY__KEY"}},
		{"latem_cloud__MY__KEY", secrets.Lookup{Scope: []string{"latem-cloud"}, Name: "MY__KEY"}},
		{"app__pro__duction__KEY", secrets.Lookup{Scope: []string{"app", "pro--duction"}, Name: "KEY"}},
		{"ODD__NAME", secrets.Lookup{Name: "ODD__NAME"}},
	} {
		t.Run(tc.stored, func(t *testing.T) {
			dir := configDirWith(t, secretsConfig)
			kc := fakeStores(t, true)
			kc.items[tc.stored] = oldValue
			env := writeSecretsEnv(t, dir, "# mine\n"+tc.stored+"=\""+oldValue+"\"\nOTHER=stays\n")
			file := secrets.NewFileProvider(env)

			for _, p := range []secrets.Provider{file, kc} {
				var unclear *secrets.UnclearNameError
				if _, err := secrets.NewChain(p).ResolveIn(ctx, tc.l.Scope, tc.l.Name); !errors.As(err, &unclear) {
					t.Fatalf("%s before: %v, want it refused", p.Name(), err)
				}
			}
			// The command as the refusal prints it.
			argv := strings.Fields(strings.TrimPrefix(secrets.RenameCommand(tc.stored, tc.l), "latem "))
			out, err := latemIn(t, dir, "", argv...)
			if err != nil {
				t.Fatalf("%v: %v", argv, err)
			}
			if !strings.Contains(out, tc.stored) || !strings.Contains(out, tc.l.String()) || strings.Contains(out, oldValue) {
				t.Errorf("rename said:\n%s", out)
			}
			for _, p := range []secrets.Provider{file, kc} {
				if v, err := secrets.NewChain(p).ResolveIn(ctx, tc.l.Scope, tc.l.Name); err != nil || string(v) != oldValue {
					t.Errorf("%s after: %q, %v", p.Name(), v, err)
				}
				if _, err := p.Resolve(ctx, tc.stored); !errors.Is(err, secrets.ErrNotFound) {
					t.Errorf("%s still has %s: %v", p.Name(), tc.stored, err)
				}
			}
			if body, _ := os.ReadFile(env); !strings.Contains(string(body), "# mine\n") || !strings.Contains(string(body), "OTHER=stays\n") {
				t.Errorf("secrets.env lost another line:\n%s", body)
			}
		})
	}
}

// brokenKeychain fails in one place, so that a rename is seen to keep the old
// name until the new one reads back.
type brokenKeychain struct {
	*memoryKeychain
	set      error
	readBack string
}

func (b *brokenKeychain) Set(ctx context.Context, name string, v secrets.Value) error {
	if b.set != nil {
		return b.set
	}
	return b.memoryKeychain.Set(ctx, name, v)
}

func (b *brokenKeychain) Resolve(ctx context.Context, name string) (secrets.Value, error) {
	if b.readBack != "" && name != "ODD__NAME" {
		return secrets.Value(b.readBack), nil
	}
	return b.memoryKeychain.Resolve(ctx, name)
}

func TestSecretsRename_KeepsTheOldNameUntilTheNewOneReadsBack(t *testing.T) {
	for what, broken := range map[string]*brokenKeychain{
		"the write fails":        {set: errors.New("the keychain is locked")},
		"it reads back as other": {readBack: "cut short"},
	} {
		t.Run(what, func(t *testing.T) {
			dir := configDirWith(t, secretsConfig)
			broken.memoryKeychain = &memoryKeychain{items: map[string]string{"ODD__NAME": oldValue}}
			prev := newSecretStores
			newSecretStores = func(p config.Paths) (secretStores, error) {
				return secretStores{file: secrets.NewFileStore(p.SecretsEnv), keychain: broken, keychainReader: broken}, nil
			}
			t.Cleanup(func() { newSecretStores = prev })

			out, err := latemIn(t, dir, "", "secrets", "rename", "--stored", "ODD__NAME", "ODD__NAME")
			if err == nil || !strings.Contains(err.Error(), "ODD__NAME is as it was") {
				t.Errorf("got %v", err)
			}
			if strings.Contains(out, oldValue) || err != nil && strings.Contains(err.Error(), oldValue) {
				t.Errorf("the value was shown: %s %v", out, err)
			}
			if broken.items["ODD__NAME"] != oldValue {
				t.Errorf("the old name is gone: %v", broken.items)
			}
		})
	}
}

func TestSecretsRename_Refusals(t *testing.T) {
	dir := configDirWith(t, secretsConfig+"\n[secrets.commands]\nMY__CMD = \"op read op://ci/x\"\n")
	kc := fakeStores(t, true)
	kc.items["ODD__NAME"], kc.items["latem___ODD_0_0NAME"] = oldValue, "another"
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"KEY"}, ExitUsage, "--stored is required"},
		{[]string{"--stored", "X", "BAD-NAME"}, ExitUsage, "must match"},
		{[]string{"--stored", "NOT__HERE", "KEY"}, ExitFailure, "nothing is stored as NOT__HERE"},
		{[]string{"--stored", "MY__CMD", "MY__CMD"}, ExitFailure, "rename it there to latem___MY_0_0CMD"},
		{[]string{"--stored", "ODD__NAME", "ODD__NAME"}, ExitFailure, "latem secrets rm --store keychain --stored ODD__NAME"},
	} {
		_, err := latemIn(t, dir, "", append([]string{"secrets", "rename"}, tc.args...)...)
		if err == nil || exitCode(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: exit %d, %v; want %d with %q", tc.args, exitCode(err), err, tc.code, tc.want)
		}
	}
	if kc.items["ODD__NAME"] != oldValue || kc.items["latem___ODD_0_0NAME"] != "another" {
		t.Errorf("a refused rename changed something: %v", kc.items)
	}

	// What the last refusal says to type.
	if _, err := latemIn(t, dir, "", "secrets", "rm", "--store", "keychain", "--stored", "ODD__NAME"); err != nil {
		t.Fatal(err)
	}
	if _, ok := kc.items["ODD__NAME"]; ok || len(kc.items) != 1 {
		t.Errorf("rm --stored left %v", kc.items)
	}
	if _, err := latemIn(t, dir, "", "secrets", "rm", "--stored", "--repo", "app", "X"); exitCode(err) != ExitUsage {
		t.Errorf("rm --stored --repo: %v", err)
	}
}

// What `secrets set` files is what a run reads, for a name with two readings
// too, and a leftover that would get in its way is named.
func TestSecretsSet_FilesAnUnclearNameUnderOneWithOneReading(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	kc := fakeStores(t, true)
	writeSecretsEnv(t, dir, "app__MY__KEY=old\n")
	out, err := latemIn(t, dir, "a-new-value\n", "secrets", "set", "--repo", "app", "MY__KEY")
	if err != nil {
		t.Fatal(err)
	}
	if kc.items["latem___app__MY_0_0KEY"] != "a-new-value" {
		t.Errorf("stored %v", kc.items)
	}
	if !strings.Contains(out, "latem secrets rm --store file --stored app__MY__KEY") {
		t.Errorf("nothing said of the old one:\n%s", out)
	}
	out, err = latemIn(t, dir, "", "secrets", "list", "--no-color")
	if err != nil || !strings.Contains(out, "app\tMY__KEY\tkeychain\n") {
		t.Errorf("list: %v\n%s", err, out)
	}
	if _, err = latemIn(t, dir, "", "secrets", "rm", "--repo", "app", "MY__KEY"); err != nil || len(kc.items) != 0 {
		t.Errorf("rm: %v, left %v", err, kc.items)
	}
}

// An environment comes back from a store as it is stored, and is found by the
// name it has in the workflow.
func TestSecretsList_FindsAnEnvironmentWithAHyphen(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	kc := fakeStores(t, true)
	kc.items["app__prod_eu__KEY"] = "x"
	for _, env := range []string{"prod-eu", "prod_eu"} {
		out, err := latemIn(t, dir, "", "secrets", "list", "--no-color", "--repo", "app", "--env", env)
		if err != nil || !strings.Contains(out, "app / prod_eu\tKEY\tkeychain\n") {
			t.Errorf("--env %s: %v\n%s", env, err, out)
		}
	}
}

func TestDoctorNamesTheStoredSecretsNoJobIsGiven(t *testing.T) {
	dir := privateDir(t)
	cfg := testConfig(dir)
	kc := &memoryKeychain{items: map[string]string{
		"PLAIN": "x", "app__KEY": "x", "app__production__KEY": "x", "app__production__MY__KEY": oldValue, "gone__KEY": "x",
	}}
	d := newTestDoctor("linux", dir, healthyRunner("linux"), cfg, nil)
	d.stores = func(config.Paths) (secretStores, error) {
		return secretStores{file: secrets.NewFileStore(filepath.Join(dir, "secrets.env")), keychain: kc}, nil
	}
	got := map[string]check{}
	for _, c := range d.checkStoredNames(context.Background()) {
		got[c.ID] = c
	}
	for _, name := range []string{"app__production__MY__KEY", "gone__KEY"} {
		c, ok := got["secrets.names."+name]
		if !ok || c.Level != levelWarn || !strings.Contains(strings.Join(c.Fix, "\n"), "latem secrets rename --stored "+name) {
			t.Errorf("%s: %+v", name, c)
		}
	}
	if len(got) != 2 {
		t.Errorf("got %v, want those two and no more", got)
	}
}

// `latem workflows check` says beforehand what the run would say.
func TestWorkflowsCheck_NamesTheStoredNameARunWouldRefuse(t *testing.T) {
	inv := inventory{byName: map[string][]string{
		"app__production__MY__KEY": {"keychain"}, "app__staging__KEY": {"file"}, "KEY": {"file"},
	}}
	for _, tc := range []struct{ env, name, fix string }{
		{"production", "MY__KEY", "latem secrets rename --stored app__production__MY__KEY --repo app --env production MY__KEY"},
		{"", "staging__KEY", "latem secrets rename --stored app__staging__KEY --repo app staging__KEY"},
		{"", "app__staging__KEY", "latem secrets rename --stored app__staging__KEY app__staging__KEY"},
		{"staging", "KEY", ""},
		{"production", "KEY", ""},
	} {
		for _, called := range []bool{false, true} {
			job := &registry.Job{Environment: tc.env, Secrets: []string{tc.name}}
			if called {
				job.SecretsFrom = map[string]string{strings.ToUpper(tc.name): tc.name}
			}
			var jr jobReport
			checkSecrets(checkTarget{repoKey: "app"}, inv, job, &jr)
			got := ""
			for _, f := range jr.findings {
				got += strings.Join(f.fixes, "\n")
				if f.level != levelFail {
					t.Errorf("%+v: %+v is no failure", tc, f)
				}
			}
			if got != tc.fix {
				t.Errorf("%+v (called %v): fixes %q", tc, called, got)
			}
		}
	}
}
