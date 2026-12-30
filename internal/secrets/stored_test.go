package secrets

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func TestStoredName(t *testing.T) {
	for want, l := range map[string]Lookup{
		// As they have always been stored.
		"KEY":                        {nil, "KEY"},
		"_KEY":                       {nil, "_KEY"},
		"latem_cloud__KEY":           {[]string{"latem-cloud"}, "KEY"},
		"app__production__KEY":       {[]string{"app", "production"}, "KEY"},
		"app__prod_eu__KEY":          {[]string{"app", "prod-eu"}, "KEY"},
		"app__staging_samples__KEY_": {[]string{"app", "staging-samples"}, "KEY_"},
		// The ones that would have had two readings.
		"latem___MY_0_0KEY":                  {nil, "MY__KEY"},
		"latem___app__MY_0_0KEY":             {[]string{"app"}, "MY__KEY"},
		"latem___app___0KEY":                 {[]string{"app"}, "_KEY"},
		"latem___app__prod_0eu__MY_0_0KEY":   {[]string{"app", "prod-eu"}, "MY__KEY"},
		"latem___app__pro_0_0duction__KEY":   {[]string{"app", "pro--duction"}, "KEY"},
		"latem___app_0__production__KEY":     {[]string{"app-", "production"}, "KEY"},
		"latem___latem_0_0_0MY_000_0_0KEY":   {nil, "latem___MY_00__KEY"},
		"latem___app_0_0production_0_0TOKEN": {nil, "app__production__TOKEN"},
	} {
		if got := l.String(); got != want {
			t.Errorf("%q is stored as %s, want %s", l, got, want)
		}
	}
}

// Two scopes and names that are not the same as they are stored never have
// the same stored name, and of those that had one before A131, one at most
// still reads it: the others are refused it. Every small one, and random ones
// of what is awkward.
func TestNoTwoLookupsShareAStoredName(t *testing.T) {
	owners := map[string]string{} // by stored name
	// who has each plain form, and who still reads it.
	had, reads := map[string]map[string]bool{}, map[string]map[string]bool{}
	put := func(m map[string]map[string]bool, plain, parts string) {
		if m[plain] == nil {
			m[plain] = map[string]bool{}
		}
		m[plain][parts] = true
	}

	add := func(l Lookup) {
		if validName(l.Name) != nil {
			return
		}
		parts := strings.Join(append(foldAll(l.Scope), l.Name), "|")
		stored, plain := l.String(), ScopedName(l.Name, l.Scope...)
		if prev, ok := owners[stored]; ok && prev != parts {
			t.Fatalf("%s and %s are both stored as %s", prev, parts, stored)
		}
		owners[stored] = parts
		put(had, plain, parts)
		if stored == plain {
			put(reads, plain, parts)
		}
		scope, name, ok := ParseStored(stored)
		if !ok || name != l.Name || !slices.Equal(scope, foldAll(l.Scope)) {
			t.Fatalf("%q is stored as %s, which reads back as %q, %q, %v", l, stored, scope, name, ok)
		}
	}

	var small []string
	for _, a := range []string{"", "a", "_", "-"} {
		for _, b := range []string{"", "a", "_", "-"} {
			for _, c := range []string{"a", "_", "-"} {
				small = append(small, a+b+c)
			}
		}
	}
	for _, name := range small {
		add(Lookup{Name: name})
		for _, repo := range small {
			add(Lookup{[]string{repo}, name})
			for _, env := range small {
				add(Lookup{[]string{repo, env}, name})
			}
		}
	}

	pieces := []string{"latem", "latem___", "_", "__", "_0", "0", "-", "--", ".", "a", "KEY", "é", " ", "app"}
	random := func() string {
		var b strings.Builder
		for range 1 + rand.IntN(4) {
			b.WriteString(pieces[rand.IntN(len(pieces))])
		}
		return b.String()
	}
	for range 300_000 {
		scope := make([]string, rand.IntN(3))
		for i := range scope {
			scope[i] = random()
		}
		add(Lookup{scope, strings.ReplaceAll(ScopedName("", random()), "é", "_")})
	}

	shared := 0
	for plain, all := range had {
		if len(all) > 1 {
			shared++
		}
		if len(reads[plain]) > 1 {
			t.Fatalf("%s is read by each of %v", plain, reads[plain])
		}
	}
	if len(owners) < 10_000 || shared < 1_000 {
		t.Fatalf("only %d stored names, and %d that two of them had: this tests little", len(owners), shared)
	}
}

// One value under every stored name there is of a few, and each lookup gets
// its own or none, from a bare store and from a chain alike.
func TestAFlatStoreAnswersEachLookupWithItsOwn(t *testing.T) {
	ctx := context.Background()
	flat := &stubProvider{name: "file", values: map[string]string{
		"app__production__KEY":   "production's",
		"latem___app__MY_0_0KEY": "MY__KEY of app",
		"app__MY__KEY":           "KEY of environment MY",
		"ODD__NAME":              "nobody knows whose",
	}}
	for _, p := range []Provider{flat, NewChain(flat)} {
		for _, tc := range []struct {
			l     Lookup
			value string
			stops string
		}{
			{Lookup{[]string{"app", "production"}, "KEY"}, "production's", ""},
			{Lookup{[]string{"app"}, "MY__KEY"}, "MY__KEY of app", ""},
			{Lookup{[]string{"app", "MY"}, "KEY"}, "KEY of environment MY", ""},
			{Lookup{nil, "app__production__KEY"}, "", "app__production__KEY"},
			{Lookup{[]string{"app"}, "production__KEY"}, "", "app__production__KEY"},
			{Lookup{nil, "ODD__NAME"}, "", "ODD__NAME"},
			{Lookup{nil, "latem___app__MY_0_0KEY"}, "", "latem___app__MY_0_0KEY"},
			{Lookup{nil, "NOT__THERE"}, "", ""},
		} {
			v, _, err := resolveLookup(ctx, p, tc.l)
			var unclear *UnclearNameError
			switch {
			case tc.value != "":
				if err != nil || string(v) != tc.value {
					t.Errorf("%s: %q got %q, %v", p.Name(), tc.l, v, err)
				}
			case tc.stops != "":
				if !errors.As(err, &unclear) || unclear.Stored != tc.stops || v != nil {
					t.Errorf("%s: %q got %q, %v", p.Name(), tc.l, v, err)
				}
			case !errors.Is(err, ErrNotFound):
				t.Errorf("%s: %q got %q, %v", p.Name(), tc.l, v, err)
			}
		}
	}
}

// The vault is asked by the parts, so its answer to MY__KEY has one reading
// and no store after it is asked.
func TestAScopedStoreIsAskedForAnUnclearNameByItsParts(t *testing.T) {
	flat := &stubProvider{name: "file", values: map[string]string{"app__MY__KEY": "whose?"}}
	vault := partsProvider{"app|MY__KEY": "the vault's"}
	v, _, err := NewChain(vault, flat).ResolveInFrom(context.Background(), []string{"app"}, "MY__KEY")
	if err != nil || string(v) != "the vault's" {
		t.Errorf("got %q, %v", v, err)
	}
}

type partsProvider map[string]string

func (p partsProvider) Name() string { return "vault" }
func (p partsProvider) Resolve(ctx context.Context, name string) (Value, error) {
	return p.ResolveIn(ctx, nil, name)
}
func (p partsProvider) ResolveIn(_ context.Context, scope []string, name string) (Value, error) {
	if v, ok := p[strings.Join(append(slices.Clone(scope), name), "|")]; ok {
		return Value(v), nil
	}
	return nil, ErrNotFound
}

func TestUnclearNameErrorSaysWhatToDoAndInWhichStore(t *testing.T) {
	odd := Lookup{[]string{"app", "it's here"}, "MY__KEY"}
	for store, want := range map[string]string{
		"file":     `types: latem secrets rename --stored app__it_s_here__MY__KEY --repo app --env 'it'\''s here' MY__KEY`,
		"keychain": `types: latem secrets rename --stored `,
		"env":      `renames the variable to LATEM_SECRET_latem___app__it_0s_0here__MY_0_0KEY`,
		"command":  `renames it there to latem___app__it_0s_0here__MY_0_0KEY`,
	} {
		err := &UnclearNameError{Stored: "app__it_s_here__MY__KEY", Store: store, Asked: odd}
		if !strings.HasSuffix(err.Error(), want) && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %s", store, err)
		}
	}
	clearly := &UnclearNameError{Stored: "app__production__KEY", Store: "file", Asked: Lookup{Name: "app__production__KEY"}}
	if want := "It is how KEY of repository app in its environment production is stored: if that is what it is, leave it"; !strings.Contains(clearly.Error(), want) {
		t.Errorf("%s", clearly)
	}
}
