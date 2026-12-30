package secrets

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A Store is somewhere `latem secrets set` puts a value and the chain later
// finds it (A54). Two exist: [KeychainStore], the default on macOS, and
// [FileStore], secrets.env, everywhere else. Each writes exactly where its
// provider in [New]'s chain reads, so a value set here resolves on the next
// run with no reload.
//
// Names is the only way anything leaves a store, and it is names: listing
// secrets never reads a value, and neither does `latem workflows check`
// asking whether one is set.
type Store interface {
	Name() string
	Set(ctx context.Context, name string, value Value) error
	// Remove reports whether there was anything to remove.
	Remove(ctx context.Context, name string) (bool, error)
	// Rename has the value stored as from stored as to instead. It is
	// [ErrNotFound] when there is no from and [ErrTaken] when there is a to,
	// which keeps its value. After any other error from is as it was, and to
	// is not there but where removing it again failed too. [ErrOldStays] is a
	// value that is stored as to, and from could not be removed.
	Rename(ctx context.Context, from, to string) error
	// CanRename is the error that Rename would return, as far as it can be
	// known without changing anything: a command that renames in two stores
	// asks both before it changes the first.
	CanRename(ctx context.Context, from, to string) error
	Names(ctx context.Context) ([]string, error)
}

// ErrTaken is a name that a store has a value for already, where a new one was
// to be stored.
var ErrTaken = errors.New("a value is stored under that name already")

// ErrOldStays is a rename that is done but for removing the old name.
var ErrOldStays = errors.New("the old name is still there")

// InputRunner is a [Runner] that can also feed a child its stdin.
// [ExecRunner] is one.
type InputRunner interface {
	Runner
	RunInput(ctx context.Context, argv []string, stdin []byte) (stdout, stderr []byte, err error)
}

// FileStore writes secrets.env, the file [FileProvider] reads (§15).
type FileStore struct {
	provider *FileProvider
}

var _ Store = (*FileStore)(nil)

// NewFileStore writes path, conventionally ~/.latem/secrets.env.
func NewFileStore(path string) *FileStore { return &FileStore{provider: NewFileProvider(path)} }

// Name identifies the store in output.
func (s *FileStore) Name() string { return "file" }

// Path is the file this store writes.
func (s *FileStore) Path() string { return s.provider.Path() }

// Names lists the names the file declares. A missing file declares none.
func (s *FileStore) Names(context.Context) ([]string, error) {
	names, err := s.provider.Names()
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return names, err
}

// Set writes name=value, replacing the line that held name or appending one.
//
// Every other line — comments, blank lines, other secrets — is kept as it was.
// The file is read through the same checks [FileProvider] applies (mode 0600,
// not a symlink, not over [MaxFileSize]), and one that does not parse is
// refused rather than rewritten: rewriting a file this code cannot read is how
// a credential on a malformed line gets lost.
func (s *FileStore) Set(_ context.Context, name string, value Value) error {
	if err := validName(name); err != nil {
		return err
	}
	lines, entries, err := s.load()
	if err != nil {
		return err
	}
	defer zeroLines(lines)
	line := encodeFileLine(name, value)
	defer zero(line)

	if e, ok := entries[name]; ok {
		zero(lines[e.line-1])
		lines[e.line-1] = line
		// Setting a name defined twice is how one says which value is meant.
		lines = deleteLines(lines, e.also)
	} else {
		if n := len(lines); n > 0 && len(lines[n-1]) == 0 {
			// The file's trailing newline produced an empty last element; the
			// new line goes before it so the file still ends in one newline.
			lines = slices.Insert(lines, n-1, line)
		} else {
			lines = append(lines, line, nil)
		}
	}
	return s.write(lines)
}

// Remove deletes name's line.
func (s *FileStore) Remove(_ context.Context, name string) (bool, error) {
	if err := validName(name); err != nil {
		return false, err
	}
	lines, entries, err := s.load()
	if err != nil {
		return false, err
	}
	defer zeroLines(lines)
	e, ok := entries[name]
	if !ok {
		return false, nil
	}
	lines = deleteLines(lines, append([]int{e.line}, e.also...))
	return true, s.write(lines)
}

// Rename changes the name on from's line, and installs the file once: whoever
// reads it finds one name or the other, and never both or none. The value is
// left as it is written.
func (s *FileStore) Rename(_ context.Context, from, to string) error {
	lines, err := s.renamed(from, to)
	if err != nil {
		return err
	}
	defer zeroLines(lines)
	return s.write(lines)
}

// CanRename implements [Store]. The file is the size it would be, and its
// directory takes a new file, which is how it is replaced.
func (s *FileStore) CanRename(_ context.Context, from, to string) error {
	lines, err := s.renamed(from, to)
	if err != nil {
		return err
	}
	defer zeroLines(lines)
	size := len(lines) - 1
	for _, l := range lines {
		size += len(l)
	}
	if err := s.fits(size); err != nil {
		return err
	}
	tmp, err := s.temp()
	if err != nil {
		return err
	}
	_ = tmp.Close()
	return os.Remove(tmp.Name())
}

// renamed is the file's lines with from called to, for the caller to zero.
func (s *FileStore) renamed(from, to string) (lines [][]byte, err error) {
	for _, name := range []string{from, to} {
		if err := validName(name); err != nil {
			return nil, err
		}
	}
	lines, entries, err := s.load()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			zeroLines(lines)
		}
	}()
	e, ok := entries[from]
	if _, taken := entries[to]; taken {
		return nil, fmt.Errorf("file: %s has %s: %w", s.Path(), to, ErrTaken)
	}
	switch {
	case !ok:
		return nil, fmt.Errorf("file: %s holds no %s: %w", s.Path(), from, ErrNotFound)
	case len(e.also) > 0:
		return nil, s.provider.definedTwice(from, e)
	}
	// The name is the first thing on its line but spaces, as the parse found.
	old := lines[e.line-1]
	at := bytes.Index(old, []byte(from))
	defer zero(old)
	lines[e.line-1] = slices.Concat(old[:at], []byte(to), old[at+len(from):])
	return lines, nil
}

// deleteLines zeroes and removes the 1-based line numbers nums, which are in
// ascending order.
func deleteLines(lines [][]byte, nums []int) [][]byte {
	for i := len(nums) - 1; i >= 0; i-- {
		n := nums[i]
		zero(lines[n-1])
		lines = slices.Delete(lines, n-1, n)
	}
	return lines
}

// load reads and parses the file. Every parsed value is zeroed before it
// returns: only the raw lines, which the caller zeroes, outlive the call.
func (s *FileStore) load() ([][]byte, map[string]fileEntry, error) {
	buf, err := s.provider.read()
	if errors.Is(err, ErrNotFound) {
		return nil, map[string]fileEntry{}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	entries, perr := parseSecretsFile(buf)
	for _, e := range entries {
		zero(e.value)
	}
	if perr != nil {
		zero(buf)
		return nil, nil, fmt.Errorf("file: %s does not parse (%w), so it was left as it was; fix it first", s.Path(), perr)
	}
	// Copies, so zeroing a line zeroes nothing still in use.
	raw := bytes.Split(buf, []byte("\n"))
	lines := make([][]byte, len(raw))
	for i, l := range raw {
		lines[i] = append([]byte(nil), l...)
	}
	zero(buf)
	return lines, entries, nil
}

// write installs lines through a temporary file in the same directory, at
// 0600 from the moment it exists. A file over [MaxFileSize], which nothing
// could read a secret from again, is refused before it replaces the one there.
func (s *FileStore) write(lines [][]byte) error {
	path := s.Path()
	body := bytes.Join(lines, []byte("\n"))
	defer zero(body)
	if err := s.fits(len(body)); err != nil {
		return err
	}
	tmp, err := s.temp()
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(name) // a no-op once renamed
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("file: %w", err)
	}
	if _, err := tmp.Write(body); err != nil {
		return fmt.Errorf("file: writing %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("file: installing %s: %w", path, err)
	}
	return nil
}

func (s *FileStore) fits(size int) error {
	if size > MaxFileSize {
		return fmt.Errorf("file: %s would be %d bytes, and one over %d is not read; it was left as it was",
			s.Path(), size, MaxFileSize)
	}
	return nil
}

func (s *FileStore) temp() (*os.File, error) {
	tmp, err := os.CreateTemp(filepath.Dir(s.Path()), ".secrets.env-*")
	if err != nil {
		return nil, fmt.Errorf("file: %w", err)
	}
	return tmp, nil
}

// encodeFileLine renders NAME="value" in the quoting [parseSecretsFile]
// reads back to exactly value: \n, \r, \t, \\ and \" escaped, every other byte
// as it is.
func encodeFileLine(name string, value Value) []byte {
	out := make([]byte, 0, len(name)+len(value)+3)
	out = append(out, name...)
	out = append(out, '=', '"')
	for _, b := range value {
		switch b {
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		case '\\':
			out = append(out, '\\', '\\')
		case '"':
			out = append(out, '\\', '"')
		default:
			out = append(out, b)
		}
	}
	return append(out, '"')
}

func zeroLines(lines [][]byte) {
	for _, l := range lines {
		zero(l)
	}
}

// KeychainStore writes generic passwords filed under the service
// [KeychainProvider] reads (§15), in the default keychain.
type KeychainStore struct {
	service string
	runner  InputRunner
	// provider reads back what was written, for Rename.
	provider *KeychainProvider
}

var _ Store = (*KeychainStore)(nil)

// NewKeychainStore writes under service, or [KeychainService] when empty.
func NewKeychainStore(service string, runner InputRunner) (*KeychainStore, error) {
	if service == "" {
		service = KeychainService
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	provider, err := NewKeychainProvider(service, runner)
	if err != nil {
		return nil, err
	}
	return &KeychainStore{service: service, runner: runner, provider: provider}, nil
}

// Name identifies the store in output.
func (s *KeychainStore) Name() string { return "keychain" }

// Set adds or replaces the item for name.
//
// `security add-generic-password -w <value>` would put the value in argv, where
// every user on the machine can read it from the process table. `security -i`
// reads its command from stdin instead, and -X takes the value as hex, so a
// value with a newline or a quote in it — a PEM — needs no quoting and arrives
// byte for byte. [KeychainProvider] reads it back through -g, which says when
// it printed hex.
//
// The item's access list is security(1)'s default: the program that created
// it, which is the same /usr/bin/security the agent reads it with, so a
// LaunchAgent resolves it without a dialog.
func (s *KeychainStore) Set(ctx context.Context, name string, value Value) error {
	return s.add(ctx, name, value, "-U ")
}

// add is an add-generic-password with flags: "-U " replaces an item that is
// there, and without it security refuses to.
func (s *KeychainStore) add(ctx context.Context, name string, value Value, flags string) error {
	if err := validName(name); err != nil {
		return fmt.Errorf("keychain: %w", err)
	}
	prefix := s.addPrefix(name, flags)
	if err := keychainFits(prefix, value); err != nil {
		return err
	}
	encoded := make([]byte, hex.EncodedLen(len(value)))
	hex.Encode(encoded, value)
	defer zero(encoded)
	cmd := make([]byte, 0, len(prefix)+len(encoded)+1)
	cmd = append(cmd, prefix...)
	cmd = append(cmd, encoded...)
	cmd = append(cmd, '\n')
	defer zero(cmd)

	_, stderr, err := s.runner.RunInput(ctx, []string{"security", "-i"}, cmd)
	if exitCodeOf(err) == keychainDuplicate || bytes.Contains(stderr, []byte("already exists in the keychain")) {
		return fmt.Errorf("keychain: an item for %s: %w", name, ErrTaken)
	}
	if err != nil {
		return keychainWriteError(err)
	}
	// `security -i` reports a failed command on stderr and, for some, still
	// exits zero; an add that succeeded prints nothing.
	if msg := strings.TrimSpace(string(stderr)); msg != "" {
		// Whatever security says, it says without the value: a run of hex
		// in its complaint can only be the value echoed back (INV-4).
		return fmt.Errorf("keychain: security did not add the item: %s",
			hexRun.ReplaceAllString(firstLine(msg), "<value elided>"))
	}
	return nil
}

// addPrefix is add's command up to the value. Every word is a constant, the
// validated name, or hex: nothing needs security's quoting.
func (s *KeychainStore) addPrefix(name, flags string) string {
	return "add-generic-password " + flags + "-s " + s.service + " -a " + name + " -X "
}

// keychainFits refuses a value that would not fit after prefix, before
// anything is sent. `security -i` reads a command line of at most 4095 bytes
// and runs what is left over as a command of its own. An add cut there stores a
// truncated value over the good one (-U), and the remainder comes back on
// stderr as `unknown command "<hex of the value>"`.
func keychainFits(prefix string, value Value) error {
	if limit := (keychainMaxLine - len(prefix) - 1) / 2; len(value) > limit {
		return fmt.Errorf("keychain: a value of %d bytes is longer than security(1) can take in one command "+
			"(%d bytes for this name); store it with --store file", len(value), limit)
	}
	return nil
}

// CanRename implements [Store]. It reads from's value, so a Keychain that is
// locked is one that says so here.
func (s *KeychainStore) CanRename(ctx context.Context, from, to string) error {
	if err := validName(to); err != nil {
		return fmt.Errorf("keychain: %w", err)
	}
	value, err := s.provider.Resolve(ctx, from)
	if err != nil {
		return err
	}
	defer value.Zero()
	if err := keychainFits(s.addPrefix(to, ""), value); err != nil {
		return err
	}
	names, err := s.Names(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(names, to) {
		return fmt.Errorf("keychain: an item for %s: %w", to, ErrTaken)
	}
	return nil
}

// keychainDuplicate is what security exits with for errSecDuplicateItem.
const keychainDuplicate = 45

// Rename adds an item for to with from's value, reads it back, and only then
// deletes from: the Keychain has no way to change an item's account that says
// when the new one is taken. The add does, whoever added it.
func (s *KeychainStore) Rename(ctx context.Context, from, to string) error {
	value, err := s.provider.Resolve(ctx, from)
	if err != nil {
		return err
	}
	defer value.Zero()
	if err := s.add(ctx, to, value, ""); err != nil {
		return err
	}
	back, err := s.provider.Resolve(ctx, to)
	defer back.Zero()
	if err == nil && !bytes.Equal(back, value) {
		err = errors.New("keychain: it reads back as another value")
	}
	if err != nil {
		// What is there is what was just added, so nobody else's goes.
		if _, rerr := s.Remove(ctx, to); rerr != nil {
			return fmt.Errorf("checking %s: %w; removing it again failed too: %w", to, err, rerr)
		}
		return fmt.Errorf("checking %s: %w", to, err)
	}
	if _, err := s.Remove(ctx, from); err != nil {
		return fmt.Errorf("%s holds the value now, and removing %s failed: %w: %w", to, from, ErrOldStays, err)
	}
	return nil
}

// keychainMaxLine is the longest command line `security -i` runs whole, its
// newline included, with a margin under the 4095 bytes it reads.
const keychainMaxLine = 4000

// hexRun is sixteen or more hex digits: not something security prints in an
// error of its own.
var hexRun = regexp.MustCompile(`[0-9a-fA-F]{16,}`)

// Remove deletes the item for name.
func (s *KeychainStore) Remove(ctx context.Context, name string) (bool, error) {
	if err := validName(name); err != nil {
		return false, fmt.Errorf("keychain: %w", err)
	}
	_, _, err := s.runner.Run(ctx, []string{"security", "delete-generic-password", "-s", s.service, "-a", name})
	switch {
	case err == nil:
		return true, nil
	case exitCodeOf(err) == keychainNotFound:
		return false, nil
	default:
		return false, keychainWriteError(err)
	}
}

// Names lists the accounts filed under the service, from `security
// dump-keychain` — attributes only, without -d, so no value is decrypted and no
// access dialog is raised.
func (s *KeychainStore) Names(ctx context.Context) ([]string, error) {
	out, _, err := s.runner.Run(ctx, []string{"security", "dump-keychain"})
	if err != nil {
		if notInstalled(err) {
			return nil, nil
		}
		return nil, keychainWriteError(err)
	}
	return parseKeychainDump(out, s.service), nil
}

// parseKeychainDump reads the accounts of generic passwords under service.
// Items are separated by their `keychain:` line; an account printed as 0x… is
// not a name this package could have written, and is skipped.
func parseKeychainDump(out []byte, service string) []string {
	seen := map[string]bool{}
	var names []string
	acct, svce, genp := "", "", false
	flush := func() {
		if genp && svce == service && acct != "" && validName(acct) == nil && !seen[acct] {
			seen[acct] = true
			names = append(names, acct)
		}
		acct, svce, genp = "", "", false
	}
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "keychain: "):
			flush()
		case t == `class: "genp"`:
			genp = true
		case strings.HasPrefix(t, `"acct"<blob>="`):
			acct = strings.TrimSuffix(strings.TrimPrefix(t, `"acct"<blob>="`), `"`)
		case strings.HasPrefix(t, `"svce"<blob>="`):
			svce = strings.TrimSuffix(strings.TrimPrefix(t, `"svce"<blob>="`), `"`)
		}
	}
	flush()
	slices.Sort(names)
	return names
}

// keychainWriteError names the likely cause of a security(1) that did not
// answer: a locked keychain puts an unlock dialog on the Mac's screen, which
// nobody at an ssh session will see.
func keychainWriteError(err error) error {
	var ce *CommandError
	if errors.As(err, &ce) && errors.Is(ce.Err, context.DeadlineExceeded) {
		return fmt.Errorf("keychain: security did not answer — a locked keychain asks to be unlocked "+
			"in a dialog on this Mac's screen; unlock it (security unlock-keychain) and try again: %w", err)
	}
	return fmt.Errorf("keychain: %w", err)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
