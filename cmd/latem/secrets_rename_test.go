package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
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

// lockedKeychain lists its names and changes nothing, as the Keychain does
// while it is locked.
type lockedKeychain struct{ *memoryKeychain }

func (lockedKeychain) Rename(context.Context, string, string) error {
	return errors.New("the keychain is locked")
}

// failing is a store that says it can rename, and then renames only once *is
// is false. leaves is what a failure does to it.
type failing struct {
	secrets.Store
	is     *bool
	err    error
	leaves func()
}

func (f failing) Rename(ctx context.Context, from, to string) error {
	if !*f.is {
		return f.Store.Rename(ctx, from, to)
	}
	if f.leaves != nil {
		f.leaves()
	}
	return f.err
}

// Both stores are asked before the first is changed.
func TestSecretsRename_WhatTheSecondStoreRefusesChangesNeither(t *testing.T) {
	for name, tc := range map[string]struct{ env, says string }{
		"defined twice":   {"ODD__NAME=1\nODD__NAME=2\n", "on lines 1 and 2"},
		"a file too full": {"ODD__NAME=" + strings.Repeat("v", secrets.MaxFileSize-11) + "\n", "left as it was"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := configDirWith(t, secretsConfig)
			kc := fakeStores(t, true)
			kc.items["ODD__NAME"] = oldValue
			env := writeSecretsEnv(t, dir, tc.env)
			_, err := latemIn(t, dir, "", "secrets", "rename", "--stored", "ODD__NAME", "ODD__NAME")
			if err == nil || !strings.Contains(err.Error(), "nothing was changed: the secrets.env") || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("got %.300v", err)
			}
			if body, _ := os.ReadFile(env); string(body) != tc.env || len(kc.items) != 1 || kc.items["ODD__NAME"] != oldValue {
				t.Errorf("something changed: %.60q, %v", body, kc.items)
			}
		})
	}
}

// A write that fails after all leaves a message that is true of each store,
// and commands that finish it as they are printed.
func TestSecretsRename_AFailureHalfwayNamesWhatFinishesIt(t *testing.T) {
	const from, to = "app__MY__KEY", "latem___app__MY_0_0KEY"
	for name, tc := range map[string]struct {
		keychain bool // where it fails, or else in the file
		err      error
		leaves   string // what the failure adds to the Keychain as to
		says     []string
	}{
		"the file": {err: errors.New("no space left"), says: []string{"the Keychain has it as " + to, "the secrets.env still has it as " + from}},
		"the old one stays": {keychain: true, err: fmt.Errorf("removing: %w", secrets.ErrOldStays), leaves: oldValue,
			says: []string{"the Keychain has it as " + to + ", and still as " + from, "the secrets.env still has it as " + from}},
		"the new one is another": {keychain: true, err: errors.New("it reads back as another value"), leaves: "cut",
			says: []string{"the Keychain has it as " + from + ", and something that may not be it as " + to}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := configDirWith(t, secretsConfig)
			kc := &memoryKeychain{items: map[string]string{from: oldValue}}
			env := writeSecretsEnv(t, dir, from+"="+oldValue+"\n")
			broken := true
			prev := newSecretStores
			newSecretStores = func(p config.Paths) (secretStores, error) {
				s := secretStores{file: secrets.NewFileStore(p.SecretsEnv), keychain: kc}
				if tc.keychain {
					s.keychain = failing{kc, &broken, tc.err, func() { kc.items[to] = tc.leaves }}
				} else {
					s.file = failing{s.file, &broken, tc.err, nil}
				}
				return s, nil
			}
			t.Cleanup(func() { newSecretStores = prev })

			_, err := latemIn(t, dir, "", "secrets", "rename", "--stored", from, "--repo", "app", "MY__KEY")
			if err == nil {
				t.Fatal("it didn't fail")
			}
			for _, want := range append(tc.says, tc.err.Error()) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("no %q in:\n%v", want, err)
				}
			}
			if strings.Contains(err.Error(), oldValue) {
				t.Errorf("it shows the value:\n%v", err)
			}
			broken = false
			ran := 0
			for line := range strings.Lines(err.Error()) {
				if command, ok := strings.CutPrefix(line, "  latem "); ok {
					ran++
					if out, err := latemIn(t, dir, "", strings.Fields(command)...); err != nil {
						t.Errorf("%s: %v\n%s", line, err, out)
					}
				}
			}
			body, _ := os.ReadFile(env)
			if ran == 0 || string(body) != to+"="+oldValue+"\n" || len(kc.items) != 1 || kc.items[to] != oldValue {
				t.Errorf("after the %d commands of\n%v\nthe stores have %q and %v", ran, err, body, kc.items)
			}
		})
	}
}

// A new name that something else stored between the look and the rename is
// somebody's value, and so is the old one: neither is said to be removed.
func TestSecretsRename_ANameTakenMeanwhileIsNobodysToRemove(t *testing.T) {
	const from, to, theirs = "app__MY__KEY", "latem___app__MY_0_0KEY", "another-value"
	for name, tc := range map[string]struct {
		keychain bool // where it is taken, or else in the file
		says     string
		items    map[string]string
		env      string
	}{
		"in the Keychain": {true, "the Keychain has both: this value as " + from + ", and as " + to,
			map[string]string{from: oldValue, to: theirs}, from + "=" + oldValue + "\n"},
		"in the file": {false, "the secrets.env has both: this value as " + from + ", and as " + to,
			map[string]string{to: oldValue}, from + "=" + oldValue + "\n" + to + "=" + theirs + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := configDirWith(t, secretsConfig)
			kc := &memoryKeychain{items: map[string]string{from: oldValue}}
			env := writeSecretsEnv(t, dir, from+"="+oldValue+"\n")
			taken := true
			err := fmt.Errorf("an item for %s: %w", to, secrets.ErrTaken)
			prev := newSecretStores
			newSecretStores = func(p config.Paths) (secretStores, error) {
				s := secretStores{file: secrets.NewFileStore(p.SecretsEnv), keychain: kc}
				if tc.keychain {
					s.keychain = failing{kc, &taken, err, func() { kc.items[to] = theirs }}
				} else {
					s.file = failing{s.file, &taken, err, func() { writeSecretsEnv(t, dir, tc.env) }}
				}
				return s, nil
			}
			t.Cleanup(func() { newSecretStores = prev })

			_, got := latemIn(t, dir, "", "secrets", "rename", "--stored", from, "--repo", "app", "MY__KEY")
			if got == nil || !strings.Contains(got.Error(), tc.says) || !strings.Contains(got.Error(), "No value was removed") {
				t.Fatalf("got %v", got)
			}
			if strings.Contains(got.Error(), "latem secrets") || strings.Contains(got.Error(), oldValue) || strings.Contains(got.Error(), theirs) {
				t.Errorf("it gives a command, or a value:\n%v", got)
			}
			if body, _ := os.ReadFile(env); string(body) != tc.env || !maps.Equal(kc.items, tc.items) {
				t.Errorf("the stores have %q and %v", body, kc.items)
			}
		})
	}
}

// What fails says so, and is asked before secrets.env, so that nothing has
// changed yet.
func TestSecretsRename_AFailureLeavesBothStores(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	kc := lockedKeychain{&memoryKeychain{items: map[string]string{"ODD__NAME": oldValue}}}
	env := writeSecretsEnv(t, dir, "ODD__NAME="+oldValue+"\n")
	prev := newSecretStores
	newSecretStores = func(p config.Paths) (secretStores, error) {
		return secretStores{file: secrets.NewFileStore(p.SecretsEnv), keychain: kc}, nil
	}
	t.Cleanup(func() { newSecretStores = prev })

	out, err := latemIn(t, dir, "", "secrets", "rename", "--stored", "ODD__NAME", "ODD__NAME")
	if err == nil || !strings.Contains(err.Error(), "the keychain is locked") || strings.Contains(out+err.Error(), oldValue) {
		t.Errorf("got %v\n%s", err, out)
	}
	if body, _ := os.ReadFile(env); string(body) != "ODD__NAME="+oldValue+"\n" || kc.items["ODD__NAME"] != oldValue {
		t.Errorf("something changed: %q, %v", body, kc.items)
	}
}

// Two values renamed to one name at once: one is, and the other one stays
// where it was.
func TestSecretsRename_TwoAtOnceToOneName(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	cfg := loadConfigIn(t, dir)
	for i := range 40 {
		env := writeSecretsEnv(t, dir, "FIRST=1\nSECOND=2\n")
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.SetOut(io.Discard)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for n, from := range []string{"FIRST", "SECOND"} {
			wg.Go(func() {
				errs[n] = renameStored(cmd, cfg, []secrets.Store{secrets.NewFileStore(env)}, from, secrets.Lookup{Name: "DEST"})
			})
		}
		wg.Wait()
		body, _ := os.ReadFile(env)
		got := string(body)
		switch {
		case errs[0] == nil && errs[1] != nil && got == "DEST=1\nSECOND=2\n":
		case errs[1] == nil && errs[0] != nil && got == "FIRST=1\nDEST=2\n":
		default:
			t.Fatalf("round %d: %v, and the file has %q", i, errs, got)
		}
	}
}

// And of values stored at once none is lost.
func TestSecretsSet_ManyAtOnceAreAllStored(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	path := writeSecretsEnv(t, dir, "")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if err := secrets.Change(context.Background(), dir, func() error {
				return secrets.NewFileStore(path).Set(context.Background(), fmt.Sprintf("S%d", i), secrets.Value("v"))
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if names, err := secrets.NewFileProvider(path).Names(); err != nil || len(names) != 20 {
		t.Errorf("%d are there: %v, %v", len(names), names, err)
	}
}

// set, rm and rename wait for one another.
func TestSecretsCommands_WaitForTheOneThatIsChanging(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	fakeStores(t, false)
	const initial = "GONE=x\nODD__NAME=y\n"
	for _, argv := range [][]string{
		{"secrets", "set", "NEW"}, {"secrets", "rm", "GONE"}, {"secrets", "rename", "--stored", "ODD__NAME", "ODD__NAME"},
	} {
		env := writeSecretsEnv(t, dir, initial)
		held, during := make(chan struct{}), make(chan string)
		go func() {
			var body []byte
			_ = secrets.Change(context.Background(), dir, func() error {
				close(held)
				time.Sleep(100 * time.Millisecond)
				body, _ = os.ReadFile(env)
				return nil
			})
			during <- string(body)
		}()
		<-held
		if _, err := latemIn(t, dir, "a-new-value\n", argv...); err != nil {
			t.Errorf("%v: %v", argv, err)
		}
		if got := <-during; got != initial {
			t.Errorf("%v didn't wait: %q", argv, got)
		}
		if after, _ := os.ReadFile(env); string(after) == initial {
			t.Errorf("%v changed nothing", argv)
		}
	}
}

// The new name has to be free in every store that is asked: the first of them
// would answer for both.
func TestSecretsRename_ANameTakenInTheOtherStore(t *testing.T) {
	const from, to = "ODD__NAME", "latem___ODD_0_0NAME"
	for _, tc := range []struct{ what, file, keychain, says, fix string }{
		{"in the Keychain", from, to, "the Keychain has a value as " + to, "latem secrets rm --store file --stored " + from},
		{"in the file", to, from, "the secrets.env has a value as " + to, "latem secrets rm --store keychain --stored " + from},
	} {
		t.Run(tc.what, func(t *testing.T) {
			dir := configDirWith(t, secretsConfig)
			kc := fakeStores(t, true)
			kc.items[tc.keychain] = oldValue
			env := writeSecretsEnv(t, dir, tc.file+"=another\n")
			_, err := latemIn(t, dir, "", "secrets", "rename", "--stored", from, from)
			if err == nil || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), tc.fix) {
				t.Errorf("got %v", err)
			}
			if body, _ := os.ReadFile(env); string(body) != tc.file+"=another\n" || len(kc.items) != 1 || kc.items[tc.keychain] != oldValue {
				t.Errorf("something changed: %q, %v", body, kc.items)
			}
			// What it says to type settles it.
			if _, err := latemIn(t, dir, "", strings.Fields(strings.TrimPrefix(tc.fix, "latem "))...); err != nil {
				t.Error(err)
			}
		})
	}
	dir := configDirWith(t, secretsConfig+"\n[secrets.commands]\n"+to+" = \"op read op://ci/x\"\n")
	kc := fakeStores(t, true)
	kc.items[from] = oldValue
	if _, err := latemIn(t, dir, "", "secrets", "rename", "--stored", from, from); err == nil ||
		!strings.Contains(err.Error(), "has a command for "+to) || kc.items[from] != oldValue {
		t.Errorf("a command has the name: %v", err)
	}
}

func TestSecrets_ANameTooLongIsSaidToBe(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	kc := fakeStores(t, true)
	long := "MY__" + strings.Repeat("A", 116)
	kc.items[long] = oldValue
	for _, argv := range [][]string{
		{"secrets", "set", long}, {"secrets", "rename", "--stored", long, long},
		{"secrets", "set", "--repo", "app", "--env", "production", strings.Repeat("A", 120)},
	} {
		_, err := latemIn(t, dir, "a-value\n", argv...)
		if err == nil || exitCode(err) != ExitUsage || !strings.Contains(err.Error(), "a shorter name, here and in the workflow") ||
			strings.Contains(err.Error(), "--key") {
			t.Errorf("%v: %v", argv, err)
		}
	}
	if _, err := latemIn(t, dir, "", "secrets", "rename", "--stored", long, "MY__SHORT"); err != nil || kc.items["latem___MY_0_0SHORT"] != oldValue {
		t.Errorf("a shorter one: %v, %v", err, kc.items)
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
	if !strings.Contains(out, "latem secrets set --store file --repo app MY__KEY\nOnly if app__MY__KEY is an old value of this one") ||
		!strings.Contains(out, "latem secrets rm --store file --stored app__MY__KEY") {
		t.Errorf("nothing said of the old one:\n%s", out)
	}
	for _, want := range []string{"app\tMY__KEY\tkeychain (a job that reads it is refused)\n", "app\tMY__KEY\tkeychain\n"} {
		if out, err = latemIn(t, dir, "", "secrets", "list", "--no-color"); err != nil || !strings.Contains(out, want) {
			t.Errorf("list: %v\n%s\nwant %s", err, out, want)
		}
		_, _ = latemIn(t, dir, "", "secrets", "rm", "--store", "file", "--stored", "app__MY__KEY")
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
