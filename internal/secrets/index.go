package secrets

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// An Index answers for a store of flat names from its listing: it says which
// names the store has, and never what they hold. In a [Chain] in the store's
// place it lets [Reader.Find] go the way a run goes without reading a value.
type Index struct {
	store string
	names map[string]indexed
}

// indexed is what a listing shows of one name.
type indexed struct {
	// empty is a name with no value, which a run passes over.
	empty bool
	// err is why the store gives no value for it, whatever a run asks.
	err error
}

var _ Provider = (*Index)(nil)

// held stands for a value that an index does not have.
var held = []byte{0}

// NewIndex is the index of a store that has names.
func NewIndex(store string, names ...string) *Index {
	x := &Index{store: store, names: make(map[string]indexed, len(names))}
	for _, n := range names {
		x.names[n] = indexed{}
	}
	return x
}

// IndexOf lists s.
func IndexOf(ctx context.Context, s Store) (*Index, error) {
	if f, ok := s.(*FileStore); ok {
		return f.index()
	}
	names, err := s.Names(ctx)
	if err != nil {
		return nil, err
	}
	return NewIndex(s.Name(), names...), nil
}

// Name is the store's.
func (x *Index) Name() string { return x.store }

// Names is every name the store has, sorted.
func (x *Index) Names() []string { return slices.Sorted(maps.Keys(x.names)) }

// Resolve says whether the store has name. The value is a stand-in.
func (x *Index) Resolve(_ context.Context, name string) (Value, error) {
	n, ok := x.names[name]
	switch {
	case !ok:
		return nil, fmt.Errorf("%s: no %s: %w", x.store, name, ErrNotFound)
	case n.err != nil:
		return nil, n.err
	case n.empty:
		return nil, nil
	}
	return slices.Clone(held), nil
}

// index lists the file, with what a listing of names leaves out: the names
// that have no value, and the ones defined twice.
func (s *FileStore) index() (*Index, error) {
	x := NewIndex(s.Name())
	buf, err := s.provider.read()
	if errors.Is(err, ErrNotFound) {
		return x, nil
	}
	if err != nil {
		return nil, err
	}
	defer zero(buf)
	entries, err := parseSecretsFile(buf)
	for name, e := range entries {
		n := indexed{empty: len(e.value) == 0}
		zero(e.value)
		if len(e.also) > 0 {
			n.err = s.provider.definedTwice(name, e)
		}
		x.names[name] = n
	}
	if err != nil {
		return nil, err
	}
	return x, nil
}

// A VaultIndex is the vault's listing of the repositories it was asked about.
// Like an [Index] it answers in the vault's place in a [Chain], and it is asked
// as the vault is, by a secret's parts: an entry prod-eu/KEY is not prod_eu's.
type VaultIndex struct {
	// Absent are the repositories that this machine has no collection for,
	// sorted.
	Absent []string

	collections map[string][]ovListed
}

var _ FileScopedProvider = (*VaultIndex)(nil)

// VaultEntry is one entry of a collection: "KEY", "production/KEY".
type VaultEntry struct {
	Name string
	// File is one that is a file (A88), and not a secret or a variable.
	File bool
}

// NewVaultIndex is an index of the entries in collections, by repository.
func NewVaultIndex(collections map[string][]VaultEntry, absent ...string) *VaultIndex {
	x := &VaultIndex{Absent: absent, collections: map[string][]ovListed{}}
	for repo, entries := range collections {
		x.collections[repo] = []ovListed{}
		for _, e := range entries {
			kind := ovSecret
			if e.File {
				kind = ovFile
			}
			x.collections[repo] = append(x.collections[repo], ovListed{name: e.Name, kind: kind})
		}
	}
	return x
}

// Index lists what OpenVault holds for repos. Nothing is decrypted: OpenVault
// lists from its index.
func (p *OpenVaultProvider) Index(ctx context.Context, repos []string) (*VaultIndex, error) {
	have, err := p.Collections(ctx)
	if err != nil {
		return nil, err
	}
	x := &VaultIndex{collections: map[string][]ovListed{}}
	for _, repo := range slices.Sorted(slices.Values(repos)) {
		if !slices.Contains(have, repo) {
			x.Absent = append(x.Absent, repo)
			continue
		}
		if x.collections[repo], err = p.listing(ctx, repo); err != nil {
			return nil, err
		}
	}
	return x, nil
}

// Name is the vault's.
func (x *VaultIndex) Name() string { return VaultStore }

// Resolve is the machine-wide name, which the vault does not hold.
func (x *VaultIndex) Resolve(ctx context.Context, name string) (Value, error) {
	return x.ResolveIn(ctx, nil, name)
}

// ResolveIn says whether the vault has name under scope, as a secret or a
// variable. The value is a stand-in.
func (x *VaultIndex) ResolveIn(_ context.Context, scope []string, name string) (Value, error) {
	e, err := x.find(scope, name)
	if err != nil {
		return nil, err
	}
	if e.kind != ovSecret && e.kind != ovVar {
		return nil, fmt.Errorf("vault: %s/%s is no secret: %w", scope[0], e.name, ErrNotFound)
	}
	return slices.Clone(held), nil
}

func (x *VaultIndex) find(scope []string, name string) (ovListed, error) {
	if err := validName(name); err != nil {
		return ovListed{}, fmt.Errorf("vault: %w", err)
	}
	collection, entry, err := OpenVaultEntry(scope, name)
	if err != nil {
		return ovListed{}, fmt.Errorf("vault: %w", err)
	}
	for _, e := range x.collections[collection] {
		if e.name == entry {
			return e, nil
		}
	}
	return ovListed{}, fmt.Errorf("vault: %s has no %s: %w", collection, entry, ErrNotFound)
}

// ResolveFileIn is the file that sets name under scope, without its bytes.
func (x *VaultIndex) ResolveFileIn(_ context.Context, scope []string, name string) (File, error) {
	if len(scope) == 0 {
		return File{}, fmt.Errorf("vault: files are read for a repository: %w", ErrNotFound)
	}
	e, err := pickFile(x.collections[scope[0]], scope, name, VaultCommand)
	if err != nil {
		return File{}, err
	}
	return File{Name: e.fileName(), Data: slices.Clone(held)}, nil
}

// Entry is the entry that answers for name under scope, as the vault's command
// names it: "app/production/KEY". It is "" when none does.
func (x *VaultIndex) Entry(scope []string, name string) string {
	e, err := x.find(scope, name)
	if err != nil || (e.kind != ovSecret && e.kind != ovVar) {
		if len(scope) == 0 {
			return ""
		}
		if e, err = pickFile(x.collections[scope[0]], scope, name, VaultCommand); err != nil {
			return ""
		}
	}
	return scope[0] + "/" + e.name
}

// Listed is every secret the index can answer for, by its parts as the vault
// has them. A file is listed by the name its path is set in (A88),
// [FileVariable] of its name, under the folder it is in. An entry that no
// lookup could reach is left out.
func (x *VaultIndex) Listed() []Lookup {
	var out []Lookup
	for repo, entries := range x.collections {
		for _, e := range entries {
			env, name, nested := strings.Cut(e.name, "/")
			if !nested {
				env, name = "", e.name
			}
			reached := e.kind == ovSecret || e.kind == ovVar
			if e.kind == ovFile {
				name, reached = FileVariable(e.name), true
			}
			l := Lookup{Scope: scopeOf(repo, env), Name: name}
			// A name with a "/" is in a folder of a folder, which only a file is
			// read from.
			if !reached || validName(name) != nil || (nested && env == "") {
				continue
			}
			out = append(out, l)
		}
	}
	order := func(a, b Lookup) int {
		return cmp.Or(slices.Compare(a.Scope, b.Scope), strings.Compare(a.Name, b.Name))
	}
	slices.SortFunc(out, order)
	return slices.CompactFunc(out, func(a, b Lookup) bool { return order(a, b) == 0 })
}
