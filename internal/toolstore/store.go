// Package toolstore keeps the exact versions of tools that projects pin
// (A125): rust-1.100.1 in a folder of its own under the config directory,
// which only the jobs of the repositories that ask for it find on their PATH.
// The machine's own version of the tool is not touched.
//
// Each comes from its maker over HTTPS, is checked against the SHA-256 the
// maker publishes beside it, and is unpacked as this user. No script of an
// archive runs, and nothing lands under its final name until all of it has:
// a job must not find half a compiler.
package toolstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// Store is where the versions are.
type Store struct {
	// Dir holds a folder for each version, by name.
	Dir string
	// Client fetches; nil is one that stays on HTTPS.
	Client *http.Client
	// Sources replaces the makers' addresses, for a test: the host of a URL
	// to what is asked instead of it.
	Sources map[string]string
	// GOOS and GOARCH are the machine; empty is this one.
	GOOS, GOARCH string
}

// Path is the folder c is kept in, there or not.
func (s Store) Path(c tools.Choice) string { return filepath.Join(s.Dir, c.Name()) }

// Bin is the folder of c's programs, and whether it is there.
func (s Store) Bin(c tools.Choice) (string, bool) {
	bin := filepath.Join(s.Path(c), "bin")
	info, err := os.Stat(filepath.Join(bin, c.Tool.Command))
	return bin, err == nil && !info.IsDir()
}

// Extra is what a project's pin asks for beside the version.
type Extra struct {
	// Targets are the platforms a Rust project compiles for besides this
	// machine's own, as rust-toolchain.toml lists them.
	Targets []string
}

// archive is one download, and where its content goes.
type archive struct {
	url string
	// sums is the maker's file of checksums, and file the archive's name in
	// it. A sums file with one bare sum names no file.
	sums, file string
	zip        bool
	// strip is how many leading folders of each path are dropped.
	strip int
	// under, when set, is the prefix a path has to have after strip, dropped
	// too: the rest of the archive is left out.
	under string
}

// ErrNoVersion is a version its maker does not have for this machine.
var ErrNoVersion = errors.New("its maker has no such version for this machine")

// Install puts c in the store. It reports whether anything was downloaded:
// a version already there, with its extras, is left as it is.
func (s Store) Install(ctx context.Context, w io.Writer, c tools.Choice, extra Extra) (bool, error) {
	if !c.ForProject() {
		return false, fmt.Errorf("%s is not an exact version", c.Name())
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return false, err
	}
	fetched := false
	if _, there := s.Bin(c); !there {
		archives, err := s.archives(c)
		if err != nil {
			return false, err
		}
		finish := func(tree string) error {
			if info, err := os.Stat(filepath.Join(tree, "bin", c.Tool.Command)); err != nil || info.IsDir() {
				return fmt.Errorf("the archive holds no bin/%s", c.Tool.Command)
			}
			if c.Tool.Name == tools.Bun {
				// bunx is bun under another name, which its own installer links.
				return os.Symlink("bun", filepath.Join(tree, "bin", "bunx"))
			}
			return nil
		}
		if err := s.place(ctx, w, archives, "", s.Path(c), finish); err != nil {
			return false, err
		}
		s.Used(c)
		fetched = true
	}
	if c.Tool.Name != tools.Rust {
		return fetched, nil
	}
	for _, target := range extra.Targets {
		// A target is one folder beside the compiler's own.
		rel := filepath.Join("lib", "rustlib", target)
		if !targetPattern.MatchString(target) {
			return fetched, fmt.Errorf("%q is not the name of a Rust target", target)
		}
		dest := filepath.Join(s.Path(c), rel)
		if _, err := os.Stat(dest); err == nil {
			continue
		}
		if err := s.place(ctx, w, []archive{rustArchive("rust-std", "rust-std-"+target, c.Version, target)}, rel, dest, nil); err != nil {
			return fetched, fmt.Errorf("its target %s: %w", target, err)
		}
		fetched = true
	}
	return fetched, nil
}

var targetPattern = regexp.MustCompile(`^[a-z0-9_]+(-[a-z0-9_.]+){1,3}$`)

// place downloads archives, unpacks them over one another, and moves from, a
// path in what they hold, to dest, once finish has passed what is there.
func (s Store) place(ctx context.Context, w io.Writer, archives []archive, from, dest string, finish func(tree string) error) error {
	s.sweep()
	work, err := os.MkdirTemp(s.Dir, workPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	tree := filepath.Join(work, "tree")
	if err := os.Mkdir(tree, 0o755); err != nil { //nolint:gosec // a toolchain is read by whoever builds; the store above is 0700
		return err
	}
	for i, a := range archives {
		path := filepath.Join(work, fmt.Sprintf("archive-%d", i))
		if err := s.download(ctx, w, a, path); err != nil {
			return err
		}
		if err := unpack(path, tree, a); err != nil {
			return fmt.Errorf("unpacking %s: %w", a.file, err)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	if finish != nil {
		if err := finish(tree); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil { //nolint:gosec // see above
		return err
	}
	// Cancelled while it unpacked, which nothing above looks at.
	if err := ctx.Err(); err != nil {
		return err
	}
	// What is at dest is not whole, or it would not have been asked for.
	if _, err := os.Lstat(dest); err == nil {
		if err := os.Rename(dest, filepath.Join(work, "incomplete")); err != nil {
			return err
		}
	}
	return os.Rename(filepath.Join(tree, from), dest)
}

const workPrefix = ".unpacking-"

// sweep removes what an install that was killed left, once it is too old to
// be another still going.
func (s Store) sweep() { s.sweepOlder(24 * time.Hour) }

// SweepAll removes everything an install left half-done. Only for a caller
// that knows none is running: the one that holds the install lock.
func (s Store) SweepAll() { s.sweepOlder(0) }

func (s Store) sweepOlder(than time.Duration) {
	left, _ := filepath.Glob(filepath.Join(s.Dir, workPrefix+"*"))
	for _, dir := range left {
		if info, err := os.Lstat(dir); err == nil && time.Since(info.ModTime()) >= than {
			_ = os.RemoveAll(dir)
		}
	}
}

// Versions are the exact versions of t that are here, by name.
func (s Store) Versions(t tools.Tool) []string {
	var out []string
	for _, c := range s.all() {
		if c.Tool.Name == t.Name {
			out = append(out, c.Name())
		}
	}
	return out
}

// all are the versions here. A folder that is no version of the list is
// somebody else's, and not looked at.
func (s Store) all() []tools.Choice {
	entries, _ := os.ReadDir(s.Dir)
	var out []tools.Choice
	for _, e := range entries {
		if c, err := tools.Parse(e.Name()); err == nil && c.ForProject() && e.IsDir() {
			out = append(out, c)
		}
	}
	return out
}

// Used notes that c was used now, for [Store.Prune].
func (s Store) Used(c tools.Choice) {
	now := time.Now()
	_ = os.Chtimes(s.Path(c), now, now)
}

// Prune removes the versions last used before then, but for those keep names,
// and returns the names of those it removed. For a caller that holds the
// install lock.
func (s Store) Prune(before time.Time, keep []string) []string {
	var out []string
	for _, c := range s.all() {
		info, err := os.Stat(s.Path(c))
		if err != nil || !info.ModTime().Before(before) || slices.Contains(keep, c.Name()) {
			continue
		}
		// Gone from its name at once: a job must not find half of it.
		gone := filepath.Join(s.Dir, workPrefix+c.Name())
		if os.Rename(s.Path(c), gone) == nil {
			_ = os.RemoveAll(gone)
			out = append(out, c.Name())
		}
	}
	return out
}

// archives are what c is made of on this machine.
func (s Store) archives(c tools.Choice) ([]archive, error) {
	goos, goarch := s.GOOS, s.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	if !slices.Contains([]string{"darwin", "linux"}, goos) || !slices.Contains([]string{"arm64", "amd64"}, goarch) {
		return nil, fmt.Errorf("%w: %s on %s", ErrNoVersion, goos, goarch)
	}
	pick := func(arm, amd string) string {
		if goarch == "arm64" {
			return arm
		}
		return amd
	}
	v := c.Version
	switch c.Tool.Name {
	case tools.Node:
		base := "https://nodejs.org/dist/v" + v + "/"
		file := fmt.Sprintf("node-v%s-%s-%s.tar.gz", v, goos, pick("arm64", "x64"))
		return []archive{{url: base + file, sums: base + "SHASUMS256.txt", file: file, strip: 1}}, nil
	case tools.Go:
		file := fmt.Sprintf("go%s.%s-%s.tar.gz", v, goos, goarch)
		url := "https://dl.google.com/go/" + file
		return []archive{{url: url, sums: url + ".sha256", file: file, strip: 1}}, nil
	case tools.Bun:
		base := "https://github.com/oven-sh/bun/releases/download/bun-v" + v + "/"
		file := fmt.Sprintf("bun-%s-%s.zip", goos, pick("aarch64", "x64"))
		return []archive{{url: base + file, sums: base + "SHASUMS256.txt", file: file, strip: 1, zip: true}}, nil
	case tools.Rust:
		triple := pick("aarch64", "x86_64") + map[string]string{"darwin": "-apple-darwin", "linux": "-unknown-linux-gnu"}[goos]
		return []archive{
			rustArchive("rustc", "rustc", v, triple), rustArchive("cargo", "cargo", v, triple),
			rustArchive("rust-std", "rust-std-"+triple, v, triple),
			rustArchive("clippy", "clippy-preview", v, triple), rustArchive("rustfmt", "rustfmt-preview", v, triple),
		}, nil
	}
	return nil, fmt.Errorf("latem does not know where %s comes from", c.Tool.Title)
}

// rustArchive is one component of a Rust release: a folder named after the
// component beside the installer script, which is left out with the rest.
func rustArchive(component, folder, version, triple string) archive {
	file := fmt.Sprintf("%s-%s-%s.tar.gz", component, version, triple)
	url := "https://static.rust-lang.org/dist/" + file
	return archive{url: url, sums: url + ".sha256", file: file, strip: 1, under: folder}
}

// address is url, or where a test serves it.
func (s Store) address(url string) string {
	for host, instead := range s.Sources {
		if rest, ok := strings.CutPrefix(url, "https://"+host); ok {
			return instead + rest
		}
	}
	return url
}
