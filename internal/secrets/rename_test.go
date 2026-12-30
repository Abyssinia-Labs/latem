package secrets

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Only the name on the line changes: not the value's quoting, and no other line.
func TestFileStore_RenameChangesTheNameAndNothingElse(t *testing.T) {
	ctx := context.Background()
	big := strings.Repeat("k", MaxFileSize/2)
	initial := "# app__MY__KEY is the deploy key\n\n  app__MY__KEY = 'it\\n stays \"so\"'\nOTHER=\"two\"\r\nBIG=" + big + "\n"
	s := newFileStore(t, initial)
	for from, to := range map[string]string{"app__MY__KEY": "latem___app__MY_0_0KEY", "OTHER": "LAST", "BIG": "HUGE"} {
		if err := s.Rename(ctx, from, to); err != nil {
			t.Fatalf("%s: %v", from, err)
		}
	}
	want := "# app__MY__KEY is the deploy key\n\n  latem___app__MY_0_0KEY = 'it\\n stays \"so\"'\nLAST=\"two\"\r\nHUGE=" + big + "\n"
	if got, _ := os.ReadFile(s.Path()); string(got) != want {
		t.Errorf("the file is %d bytes, %.150q", len(got), got)
	}
	if info, err := os.Stat(s.Path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", info.Mode(), err)
	}
}

func TestFileStore_RenameLeavesTheFileWhenItCannot(t *testing.T) {
	const initial = "FROM=1\nTAKEN=2\nTWICE=3\nTWICE=4\n"
	for _, tc := range []struct {
		from, to string
		is       error
		says     string
	}{
		{"FROM", "TAKEN", ErrTaken, "TAKEN"},
		{"GONE", "NEW", ErrNotFound, "GONE"},
		{"TWICE", "NEW", nil, "on lines 3 and 4"},
		{"FROM", "TWICE", ErrTaken, "TWICE"},
		{"FROM", "BAD-NAME", nil, "must match"},
	} {
		s := newFileStore(t, initial)
		err := s.Rename(context.Background(), tc.from, tc.to)
		if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s to %s: %v", tc.from, tc.to, err)
		}
		if got, _ := os.ReadFile(s.Path()); string(got) != initial {
			t.Errorf("%s to %s left %q", tc.from, tc.to, got)
		}
	}
}

// A file that is too large is read by nobody, so none is ever written.
func TestFileStore_NeverWritesAFileItCouldNotRead(t *testing.T) {
	ctx := context.Background()
	s := newFileStore(t, "")
	half := Value(strings.Repeat("v", 530_000))
	if err := s.Set(ctx, "FIRST", half); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(s.Path())
	err := s.Set(ctx, "SECOND", half)
	if err == nil || !strings.Contains(err.Error(), "it was left as it was") || strings.Contains(err.Error(), "vvv") {
		t.Errorf("a second one of 530000 bytes: %v", err)
	}
	if after, _ := os.ReadFile(s.Path()); !bytes.Equal(before, after) {
		t.Errorf("the file changed: %d bytes, then %d", len(before), len(after))
	}
	if v, err := NewFileProvider(s.Path()).Resolve(ctx, "FIRST"); err != nil || !bytes.Equal(v, half) {
		t.Errorf("FIRST is no longer read: %v", err)
	}
	// A longer name can be what is too much.
	full := newFileStore(t, "A="+strings.Repeat("v", MaxFileSize-3)+"\n")
	if err := full.Rename(ctx, "A", "LONGER"); err == nil || !strings.Contains(err.Error(), "left as it was") {
		t.Errorf("a longer name in a full file: %v", err)
	}
	if v, err := NewFileProvider(full.Path()).Resolve(ctx, "A"); err != nil || len(v) != MaxFileSize-3 {
		t.Errorf("A is no longer read: %v", err)
	}
}

// What CanRename lets through Rename does, and what Rename would refuse it
// refuses, with everything as it was.
func TestStores_CanRenameSaysWhatRenameWould(t *testing.T) {
	ctx := context.Background()
	const initial = "FROM=1\nTAKEN=2\nTWICE=3\nTWICE=4\n"
	file := newFileStore(t, initial)
	security, keychain := newFakeSecurity(t, map[string]string{
		"FROM": "1", "TAKEN": "2", "BIG": strings.Repeat("v", (keychainMaxLine-len(keychainPrefix("BIG"))-1)/2),
	})
	full := newFileStore(t, "A="+strings.Repeat("v", MaxFileSize-3)+"\n")
	shut := newFileStore(t, initial)
	if err := os.Chmod(filepath.Dir(shut.Path()), 0o500); err != nil { //nolint:gosec // a directory that takes no new file
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(shut.Path()), 0o700) }) //nolint:gosec // for its removal
	for _, tc := range []struct {
		what     string
		s        Store
		from, to string
		says     string
	}{
		{"a taken name", file, "FROM", "TAKEN", "already"},
		{"a missing one", file, "GONE", "NEW", "GONE"},
		{"one that is there twice", file, "TWICE", "NEW", "on lines 3 and 4"},
		{"a full file", full, "A", "LONGER", "left as it was"},
		{"a directory that can't be written", shut, "FROM", "NEW", "permission denied"},
		{"a taken item", keychain, "FROM", "TAKEN", "already"},
		{"a missing item", keychain, "GONE", "NEW", "GONE"},
		{"a value that fits the old name alone", keychain, "BIG", "LONGER", "--store file"},
		{"the file", file, "FROM", "NEW", ""},
		{"the Keychain", keychain, "FROM", "NEW", ""},
	} {
		if tc.s == shut && os.Getuid() == 0 {
			continue // root writes anywhere
		}
		before, items := contentOf(t, file), maps.Clone(security.items)
		asked := tc.s.CanRename(ctx, tc.from, tc.to)
		if (asked == nil) != (tc.says == "") || asked != nil && !strings.Contains(asked.Error(), tc.says) {
			t.Errorf("%s: %v", tc.what, asked)
		}
		if contentOf(t, file) != before || !maps.Equal(security.items, items) {
			t.Fatalf("%s: asking changed something", tc.what)
		}
		if err := tc.s.Rename(ctx, tc.from, tc.to); (err == nil) != (asked == nil) {
			t.Errorf("%s: asked %v, and then %v", tc.what, asked, err)
		}
	}
	if left, _ := os.ReadDir(filepath.Dir(file.Path())); len(left) != 1 {
		t.Errorf("beside secrets.env: %v", left)
	}
}

func contentOf(t *testing.T, s *FileStore) string {
	t.Helper()
	b, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func keychainPrefix(name string) string {
	return (&KeychainStore{service: KeychainService}).addPrefix(name, "")
}

// fakeSecurity is security(1) as the Keychain's store uses it.
type fakeSecurity struct {
	fakeRunner
	items map[string]string
	// mangle is a name whose value is not kept as it is given, and stuck one
	// that can't be deleted.
	mangle, stuck string
}

func newFakeSecurity(t *testing.T, items map[string]string) (*fakeSecurity, *KeychainStore) {
	t.Helper()
	f := &fakeSecurity{items: items}
	f.fn = f.run
	s, err := NewKeychainStore("", f)
	if err != nil {
		t.Fatal(err)
	}
	return f, s
}

func (f *fakeSecurity) run(argv []string) ([]byte, []byte, error) {
	if argv[1] == "dump-keychain" {
		var out strings.Builder
		for name := range f.items {
			out.WriteString("keychain: \"login\"\nclass: \"genp\"\n    \"acct\"<blob>=\"" + name + "\"\n    \"svce\"<blob>=\"" + KeychainService + "\"\n")
		}
		return []byte(out.String()), nil, nil
	}
	name := argv[5]
	value, ok := f.items[name]
	switch {
	case !ok || name == f.stuck && argv[1] == "delete-generic-password":
		return nil, nil, &CommandError{Program: "security", ExitCode: keychainNotFound + len(value), Err: errors.New("exit")}
	case argv[1] == "find-generic-password":
		return nil, []byte("password: 0x" + strings.ToUpper(hex.EncodeToString([]byte(value))) + "  \"…\"\n"), nil
	}
	delete(f.items, name)
	return nil, nil, nil
}

func (f *fakeSecurity) RunInput(_ context.Context, _ []string, stdin []byte) ([]byte, []byte, error) {
	words := strings.Fields(string(stdin))
	replace := slices.Contains(words, "-U")
	name, value := words[slices.Index(words, "-a")+1], words[slices.Index(words, "-X")+1]
	if _, there := f.items[name]; there && !replace {
		return nil, []byte("security: SecKeychainItemCreateFromContent (<default>): The specified item already exists in the keychain.\n"), nil
	}
	b, err := hex.DecodeString(value)
	if name == f.mangle {
		b = b[:3]
	}
	f.items[name] = string(b)
	return nil, nil, err
}

func TestKeychainStore_Rename(t *testing.T) {
	const pem = "-----BEGIN KEY-----\nabc\n"
	for _, tc := range []struct {
		what          string
		mangle, stuck string
		from, to      string
		is            error
		says          string
		want          map[string]string
	}{
		{what: "it moves", from: "OLD", to: "NEW", want: map[string]string{"NEW": pem, "OTHER": "x"}},
		{what: "the new name is taken", from: "OLD", to: "OTHER", is: ErrTaken, says: "OTHER", want: map[string]string{"OLD": pem, "OTHER": "x"}},
		{what: "there is no old one", from: "GONE", to: "NEW", is: ErrNotFound, says: "GONE", want: map[string]string{"OLD": pem, "OTHER": "x"}},
		{what: "it reads back as another value", mangle: "NEW", from: "OLD", to: "NEW", says: "reads back as another",
			want: map[string]string{"OLD": pem, "OTHER": "x"}},
		{what: "the old one can't be removed", stuck: "OLD", from: "OLD", to: "NEW", says: "NEW holds the value now",
			want: map[string]string{"OLD": pem, "NEW": pem, "OTHER": "x"}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			f, s := newFakeSecurity(t, map[string]string{"OLD": pem, "OTHER": "x"})
			f.mangle, f.stuck = tc.mangle, tc.stuck
			err := s.Rename(context.Background(), tc.from, tc.to)
			if (err == nil) != (tc.says == "") || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("got %v", err)
			}
			if err != nil && (!strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "BEGIN")) {
				t.Errorf("got %v, want %q and no value", err, tc.says)
			}
			if len(f.items) != len(tc.want) {
				t.Errorf("the Keychain has %q", f.items)
			}
			for name, v := range tc.want {
				if f.items[name] != v {
					t.Errorf("%s is %q", name, f.items[name])
				}
			}
			for _, call := range f.calls {
				if strings.Contains(strings.Join(call, " "), "BEGIN") {
					t.Errorf("the value reached argv: %q", call)
				}
			}
		})
	}
}

// Two commands take turns, also when they are two processes: a lock is an open
// file's, and each call opens its own.
func TestChange_OneAtATime(t *testing.T) {
	dir := t.TempDir() + "/new"
	ctx := context.Background()
	in, out := make(chan struct{}), make(chan struct{})
	first := make(chan error)
	go func() {
		first <- Change(ctx, dir, func() error { close(in); <-out; return errors.New("its own") })
	}()
	<-in
	ran := false
	if err := change(ctx, dir, 50*time.Millisecond, func() error { ran = true; return nil }); err == nil || ran ||
		!strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("while another one holds it: ran %v, %v", ran, err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := Change(stopped, dir, func() error { ran = true; return nil }); !errors.Is(err, context.Canceled) || ran {
		t.Errorf("stopped while waiting: ran %v, %v", ran, err)
	}
	close(out)
	if err := <-first; err == nil || err.Error() != "its own" {
		t.Errorf("the first: %v", err)
	}
	if err := Change(ctx, dir, func() error { ran = true; return nil }); err != nil || !ran {
		t.Errorf("after it: ran %v, %v", ran, err)
	}
}
