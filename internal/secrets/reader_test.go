package secrets

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestReaderLookups(t *testing.T) {
	passed := map[string]string{"KEY": "THEIRS", "UNSET": ""}
	inEnv, inRepo, machine := []string{"app", "prod-eu"}, []string{"app"}, []string(nil)
	for _, tc := range []struct {
		what string
		r    Reader
		name string
		want []Lookup
	}{
		{"a job of .latem/jobs.yaml", Reader{}, "app__KEY", []Lookup{{machine, "app__KEY"}}},
		{"no environment", Reader{Repo: "app"}, "KEY", []Lookup{{inRepo, "KEY"}, {machine, "KEY"}}},
		{"an environment", Reader{Repo: "app", Env: "prod-eu"}, "KEY", []Lookup{{inEnv, "KEY"}, {inRepo, "KEY"}, {machine, "KEY"}}},
		{"a released job", Reader{Repo: "app", Env: "prod-eu", Released: true}, "KEY", []Lookup{{inEnv, "KEY"}}},
		{"a released job that was called", Reader{Repo: "app", Env: "prod-eu", From: passed, Released: true}, "KEY", []Lookup{{inEnv, "KEY"}}},
		{"a called one", Reader{Repo: "app", Env: "prod-eu", From: passed}, "key", []Lookup{{inEnv, "key"}, {inRepo, "THEIRS"}, {machine, "THEIRS"}}},
		{"a called one, not passed it", Reader{Repo: "app", Env: "prod-eu", From: passed}, "OTHER", []Lookup{{inEnv, "OTHER"}}},
		{"a called one, passed nothing", Reader{Repo: "app", From: passed}, "UNSET", nil},
		{"a checkout that is no repository here", Reader{Env: "prod-eu", From: passed}, "KEY", []Lookup{{machine, "THEIRS"}}},
	} {
		if got := tc.r.Lookups(tc.name); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q", tc.what, got)
		}
	}
}

// An index in a store's place gives the answers that the store gives.
func TestReaderFindOverIndexes(t *testing.T) {
	ctx := context.Background()
	file := newFileStore(t, "EMPTY=\nTWICE=a\napp__EMPTY=x\nTWICE=b\nMY__KEY=old\n")
	x, err := IndexOf(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVaultIndex(map[string][]VaultEntry{"app": {
		{Name: "prod-eu/KEY"}, {Name: "prod-eu/certs/up.jks", File: true}, {Name: "a.txt", File: true}, {Name: "b/a.txt", File: true},
		{Name: "twice/x.p8", File: true}, {Name: "twice/sub/x.p8", File: true},
	}})
	p := NewChain(vault, x, NewIndex("keychain", "latem___MY_0_0KEY", "app__prod_eu__KEY"))
	for _, tc := range []struct {
		env, name string
		want      Found
		says      string
	}{
		{"", "EMPTY", Found{Held: true, Store: "file"}, ""},
		{"", "TWICE", Found{}, "on lines 2 and 4"},
		{"", "NONE", Found{}, ""},
		// The file is asked first, for either name.
		{"", "MY__KEY", Found{}, "MY__KEY"},
		// The vault has prod-eu's own, and the Keychain one of both.
		{"prod-eu", "KEY", Found{Held: true, Store: VaultStore}, ""},
		{"prod_eu", "KEY", Found{Held: true, Store: "keychain"}, ""},
		{"prod-eu", "UP_JKS", Found{Held: true, Store: VaultStore, File: true}, ""},
		{"prod_eu", "UP_JKS", Found{}, ""},
		{"", "A_TXT", Found{Held: true, Store: VaultStore, File: true}, ""},
		{"twice", "X_P8", Found{}, "would both set X_P8"},
	} {
		got, err := Reader{Repo: "app", Env: tc.env}.Find(ctx, p, tc.name)
		if got != tc.want || (err == nil) != (tc.says == "") || (err != nil && !strings.Contains(err.Error(), tc.says)) {
			t.Errorf("%s in %q: %+v, %v", tc.name, tc.env, got, err)
		}
	}
	var unclear *UnclearNameError
	if _, err := (Reader{}).Find(ctx, p, "MY__KEY"); !errors.As(err, &unclear) || unclear.Store != "file" {
		t.Errorf("a job of .latem/jobs.yaml: %v", err)
	}
}

// What a person is told to type is typed with the parts the name is made of.
func TestFileProvider_SaysHowToMendANameDefinedTwice(t *testing.T) {
	for name, set := range map[string]string{
		"KEY":                  "latem secrets set --store file KEY",
		"app__KEY":             "latem secrets set --store file --repo app KEY",
		"app__production__KEY": "latem secrets set --store file --repo app --env production KEY",
		// Its key may be latem-cloud.
		"latem_cloud__KEY":       "latem secrets set --store file --repo R KEY",
		"latem___app__MY_0_0KEY": "latem secrets set --store file --repo app MY__KEY",
		"A__B__C__KEY":           "latem secrets set --store file [--repo R] [--env E] NAME",
	} {
		s := newFileStore(t, name+"=1\n"+name+"=2\n")
		_, err := NewFileProvider(s.Path()).Resolve(context.Background(), name)
		if err == nil || !strings.Contains(err.Error(), "`"+set+"`") ||
			!strings.Contains(err.Error(), "`latem secrets rm --store file --stored "+name+"`") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A name that has no exact form a store takes needs another name, and the
// command has to be one that works.
func TestANameTooLongToStore(t *testing.T) {
	long := Lookup{Name: "MY__" + strings.Repeat("A", 116)}
	if long.TooLong() == "" || (Lookup{Name: "MY__" + strings.Repeat("A", 114)}).TooLong() != "" {
		t.Errorf("%d bytes: %q", len(long.String()), long.TooLong())
	}
	_, _, err := resolveLookup(context.Background(), NewIndex("file", long.Name), long)
	var unclear *UnclearNameError
	if !errors.As(err, &unclear) {
		t.Fatalf("got %v", err)
	}
	want := "latem secrets rename --stored " + long.Name + " SHORTER_NAME"
	if !strings.Contains(err.Error(), "gives it a shorter name in the workflow") || !strings.HasSuffix(err.Error(), want) {
		t.Error(err)
	}
	fixes := unclear.Fixes()
	if len(fixes) != 2 || !strings.HasSuffix(fixes[1], want) || strings.Contains(fixes[0], "beside it") {
		t.Errorf("fixes: %q", fixes)
	}
	if fix := SetFix(long); !strings.HasPrefix(fix, "# give it a shorter name in the workflow") {
		t.Errorf("where nothing is stored: %s", fix)
	}
}

// app__MY__KEY may be the environment MY's own KEY, which moving it would take
// from the jobs that read it. So nothing is moved before a person has looked,
// and there is a way to mend the job without moving anything.
func TestUnclearName_FixesMoveNothingUnlooked(t *testing.T) {
	const (
		look = " is. If it is KEY of repository app in its environment MY, leave it, and store this one beside it:"
		only = "# only if it is meant as MY__KEY of repository app, and no job reads it as the other: "
	)
	for store, want := range map[string][]string{
		"file": {"# find out first which of the two the value in secrets.env" + look,
			"latem secrets set --store file --repo app MY__KEY", only + "latem secrets rename --stored app__MY__KEY --repo app MY__KEY"},
		"keychain": {"# find out first which of the two the value in the Keychain" + look,
			"latem secrets set --repo app MY__KEY", only + "latem secrets rename --stored app__MY__KEY --repo app MY__KEY"},
		"command": {"# find out first which of the two the value in [secrets.commands]" + look,
			"latem secrets set --repo app MY__KEY", only + "whoever runs this machine renames it there to latem___app__MY_0_0KEY"},
		"env": {"# find out first which of the two the value in the agent's environment" + look,
			"# set LATEM_SECRET_latem___app__MY_0_0KEY where the agent gets its environment",
			only + "whoever runs this machine renames the variable to LATEM_SECRET_latem___app__MY_0_0KEY"},
	} {
		e := &UnclearNameError{Stored: "app__MY__KEY", Store: store, Asked: Lookup{[]string{"app"}, "MY__KEY"}}
		if got := e.Fixes(); !slices.Equal(got, want) {
			t.Errorf("%s: %q", store, got)
		}
	}

	// app__pro__duction__KEY is no secret's proper name.
	e := &UnclearNameError{Stored: "app__pro__duction__KEY", Store: "file", Asked: Lookup{[]string{"app", "pro--duction"}, "KEY"}}
	if got := e.Fixes(); !slices.Equal(got, []string{"latem secrets rename --stored app__pro__duction__KEY --repo app --env pro--duction KEY"}) {
		t.Errorf("%q", got)
	}
}
