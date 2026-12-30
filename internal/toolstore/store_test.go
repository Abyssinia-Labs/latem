package toolstore

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/mirrorlock"
	"github.com/Abyssinia-Labs/latem/internal/tools"
)

type entry struct {
	name, body, link string
	exec             bool
	typ              byte
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.exec {
			h.Mode = 0o755
		}
		if e.link != "" {
			h.Typeflag, h.Linkname = tar.TypeSymlink, e.link
		}
		if e.typ != 0 {
			h.Typeflag, h.Linkname = e.typ, e.link
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// maker serves files by path, and a checksum file for each that has none.
type maker struct {
	files map[string][]byte
	asked []string
}

func (m *maker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.asked = append(m.asked, r.URL.Path)
	data, ok := m.files[r.URL.Path]
	if of, isSum := strings.CutSuffix(r.URL.Path, ".sha256"); !ok && isSum {
		if data, ok = m.files[of]; ok {
			data = []byte(sumOf(data) + "  " + filepath.Base(of) + "\n")
		}
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(data)
}

func sumOf(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func newStore(t *testing.T, goos, goarch string, files map[string][]byte) (Store, *maker) {
	t.Helper()
	m := &maker{files: files}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return Store{Dir: filepath.Join(t.TempDir(), "tools"), GOOS: goos, GOARCH: goarch, Client: srv.Client(),
		Sources: map[string]string{"nodejs.org": srv.URL, "dl.google.com": srv.URL, "github.com": srv.URL,
			"static.rust-lang.org": srv.URL, "go.dev": srv.URL, "api.github.com": srv.URL}}, m
}

func choice(t *testing.T, name string) tools.Choice {
	t.Helper()
	c, err := tools.Parse(name)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// alone fails when an install left anything but want in the store.
func alone(t *testing.T, s Store, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(s.Dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, want) {
		t.Errorf("the store holds %v, want %v", got, want)
	}
}

func TestInstall_NodeWithItsLinks(t *testing.T) {
	file := "node-v24.9.0-darwin-arm64.tar.gz"
	data := tarball(t,
		entry{name: "node-v24.9.0-darwin-arm64/bin/node", body: "node", exec: true},
		entry{name: "node-v24.9.0-darwin-arm64/lib/npm-cli.js", body: "npm", exec: true},
		entry{name: "node-v24.9.0-darwin-arm64/bin/npm", link: "../lib/npm-cli.js"},
		entry{name: "node-v24.9.0-darwin-arm64/README.md", body: "read me"})
	s, m := newStore(t, "darwin", "arm64", map[string][]byte{
		"/dist/v24.9.0/" + file:        data,
		"/dist/v24.9.0/SHASUMS256.txt": []byte(strings.Repeat("0", 64) + "  node-v24.9.0-linux-x64.tar.gz\n" + sumOf(data) + "  " + file + "\n"),
	})
	c := choice(t, "node-24.9.0")
	fetched, err := s.Install(t.Context(), io.Discard, c, Extra{})
	if err != nil || !fetched {
		t.Fatalf("Install = %t, %v", fetched, err)
	}
	bin, there := s.Bin(c)
	if !there || read(t, filepath.Join(bin, "npm")) != "npm" {
		t.Errorf("Bin = %s, %t", bin, there)
	}
	if info, _ := os.Stat(filepath.Join(bin, "node")); info.Mode()&0o111 == 0 {
		t.Error("node is not executable")
	}
	alone(t, s, "node-24.9.0")

	asked := len(m.asked)
	if fetched, err = s.Install(t.Context(), io.Discard, c, Extra{}); err != nil || fetched || len(m.asked) != asked {
		t.Errorf("a second Install = %t, %v, and asked for %v", fetched, err, m.asked[asked:])
	}
}

func TestInstall_GoAndBun(t *testing.T) {
	goFile := tarball(t, entry{name: "go/bin/go", body: "go", exec: true}, entry{name: "go/VERSION", body: "go1.27.5"})
	var z bytes.Buffer
	zw := zip.NewWriter(&z)
	h := &zip.FileHeader{Name: "bun-linux-x64/bun"}
	h.SetMode(0o755)
	f, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("bun"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t, "linux", "amd64", map[string][]byte{
		"/go/go1.27.5.linux-amd64.tar.gz":                             goFile,
		"/go/go1.27.5.linux-amd64.tar.gz.sha256":                      []byte(sumOf(goFile)), // Google's is the sum alone
		"/oven-sh/bun/releases/download/bun-v1.4.2/bun-linux-x64.zip": z.Bytes(),
		"/oven-sh/bun/releases/download/bun-v1.4.2/SHASUMS256.txt":    []byte(sumOf(z.Bytes()) + "  bun-linux-x64.zip\n"),
	})
	for _, name := range []string{"go-1.27.5", "bun-1.4.2"} {
		if _, err := s.Install(t.Context(), io.Discard, choice(t, name), Extra{}); err != nil {
			t.Fatal(err)
		}
		if _, there := s.Bin(choice(t, name)); !there {
			t.Errorf("%s is not there", name)
		}
	}
	if got := read(t, filepath.Join(s.Dir, "bun-1.4.2", "bin", "bunx")); got != "bun" {
		t.Errorf("bunx is %q", got)
	}
}

// rustRelease is each component of a release, as its maker lays one out.
func rustRelease(t *testing.T, version, triple string, targets ...string) map[string][]byte {
	files := map[string][]byte{}
	add := func(component, folder, triple string, entries ...entry) {
		top := component + "-" + version + "-" + triple + "/"
		all := []entry{{name: top + "install.sh", body: "exit 1", exec: true}, {name: top + folder + "/manifest.in", body: "x"}}
		for _, e := range entries {
			e.name = top + folder + "/" + e.name
			all = append(all, e)
		}
		files["/dist/"+strings.TrimSuffix(top, "/")+".tar.gz"] = tarball(t, all...)
	}
	add("rustc", "rustc", triple, entry{name: "bin/rustc", body: "rustc", exec: true}, entry{name: "share/doc/README.md", body: "rustc's"})
	add("cargo", "cargo", triple, entry{name: "bin/cargo", body: "cargo", exec: true}, entry{name: "share/doc/README.md", body: "cargo's"})
	add("clippy", "clippy-preview", triple, entry{name: "bin/cargo-clippy", body: "clippy", exec: true})
	add("rustfmt", "rustfmt-preview", triple, entry{name: "bin/rustfmt", body: "rustfmt", exec: true})
	for _, target := range append(targets, triple) {
		add("rust-std", "rust-std-"+target, target, entry{name: "lib/rustlib/" + target + "/lib/libstd.rlib", body: target})
	}
	return files
}

func TestInstall_RustIsItsComponentsAndTargets(t *testing.T) {
	const triple, wasm = "aarch64-apple-darwin", "wasm32-unknown-unknown"
	s, m := newStore(t, "darwin", "arm64", rustRelease(t, "1.100.1", triple, wasm))
	c := choice(t, "rust-1.100.1")
	if _, err := s.Install(t.Context(), io.Discard, c, Extra{}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"bin/rustc", "bin/cargo", "bin/cargo-clippy", "bin/rustfmt", "lib/rustlib/" + triple + "/lib/libstd.rlib"} {
		read(t, filepath.Join(s.Path(c), rel))
	}
	if _, err := os.Stat(filepath.Join(s.Path(c), "install.sh")); err == nil {
		t.Error("the installer script came along")
	}

	// A second project with the same version, and a target of its own.
	asked := len(m.asked)
	if fetched, err := s.Install(t.Context(), io.Discard, c, Extra{Targets: []string{wasm}}); err != nil || !fetched {
		t.Fatalf("adding a target = %t, %v", fetched, err)
	}
	if got := read(t, filepath.Join(s.Path(c), "lib/rustlib", wasm, "lib/libstd.rlib")); got != wasm {
		t.Errorf("the target holds %q", got)
	}
	if more := m.asked[asked:]; len(more) != 2 {
		t.Errorf("adding a target asked for %v", more)
	}
	if _, err := s.Install(t.Context(), io.Discard, c, Extra{Targets: []string{"../../x"}}); err == nil {
		t.Error("a target that is a path is taken")
	}
	alone(t, s, "rust-1.100.1")
}

// Whatever goes wrong, the store holds nothing afterwards that a job could
// take for the tool.
func TestInstall_KeepsNothingThatIsNotWhole(t *testing.T) {
	const path = "/go/go1.27.5.linux-arm64.tar.gz"
	good := entry{name: "go/bin/go", body: "go", exec: true}
	for name, c := range map[string]struct {
		files map[string][]byte
		want  string
	}{
		"no such version":         {map[string][]byte{}, "no such version"},
		"a checksum that differs": {map[string][]byte{path: tarball(t, good), path + ".sha256": []byte(strings.Repeat("0", 64))}, "not what its maker published"},
		"no checksum":             {map[string][]byte{path: tarball(t, good), path + ".sha256": []byte("<html>")}, "names no checksum"},
		"a path outside":          {map[string][]byte{path: tarball(t, good, entry{name: "go/../../evil", body: "x"})}, "outside itself"},
		"an absolute link":        {map[string][]byte{path: tarball(t, good, entry{name: "go/lib", link: "/etc"})}, "leaves it"},
		"a link outside":          {map[string][]byte{path: tarball(t, good, entry{name: "go/lib", link: "../../x"})}, "leaves it"},
		"a hard link":             {map[string][]byte{path: tarball(t, good, entry{name: "go/lib", link: "go/bin/go", typ: tar.TypeLink})}, "not a file"},
		"cut short":               {map[string][]byte{path: tarball(t, good)[:40]}, "unpacking"},
		"no program":              {map[string][]byte{path: tarball(t, entry{name: "go/VERSION", body: "1"})}, "no bin/go"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newStore(t, "linux", "arm64", c.files)
			_, err := s.Install(t.Context(), io.Discard, choice(t, "go-1.27.5"), Extra{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Install = %v, want %q", err, c.want)
			}
			if _, there := s.Bin(choice(t, "go-1.27.5")); there {
				t.Error("it is there all the same")
			}
			alone(t, s)
		})
	}
}

func TestInstall_RefusesWhatIsNotAnExactVersion(t *testing.T) {
	s, m := newStore(t, "darwin", "arm64", nil)
	for _, name := range []string{"go", "jdk-17", "android-sdk-36"} {
		if _, err := s.Install(t.Context(), io.Discard, choice(t, name), Extra{}); err == nil {
			t.Errorf("%s was installed", name)
		}
	}
	if len(m.asked) > 0 {
		t.Errorf("asked for %v", m.asked)
	}
}

// What nobody used for a while goes, but for what a repository was given; and
// what is somebody else's stays (A124).
func TestPrune(t *testing.T) {
	s := Store{Dir: filepath.Join(t.TempDir(), "tools")}
	old := time.Now().Add(-31 * 24 * time.Hour)
	for _, name := range []string{"go-1.26.3", "go-1.27.1", "node-24.9.0", "rust-1.100.1", "mine", "go", ".install-half"} {
		command, _, _ := strings.Cut(name, "-")
		if command == "rust" {
			command = "cargo"
		}
		if err := os.MkdirAll(filepath.Join(s.Dir, name, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.Dir, name, "bin", command), nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(s.Dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	month := time.Now().Add(-30 * 24 * time.Hour)
	release, err := s.Use(choice(t, "go-1.27.1"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	// A job has this one now, however long ago it was started.
	holding, err := s.Use(choice(t, "rust-1.100.1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(mirrorlock.Path(s.Path(choice(t, "rust-1.100.1"))), old, old); err != nil {
		t.Fatal(err)
	}
	if got := s.Prune(month, []string{"node-24.9.0"}); !slices.Equal(got, []string{"go-1.26.3"}) {
		t.Errorf("removed %v", got)
	}
	holding() // which marks it as used
	if got := s.Prune(month, nil); !slices.Equal(got, []string{"node-24.9.0"}) {
		t.Errorf("then removed %v", got)
	}
	for name, want := range map[string]bool{"go-1.26.3": false, "go-1.27.1": true, "node-24.9.0": false, "rust-1.100.1": true, "mine": true, "go": true, ".install-half": true} {
		if _, err := os.Stat(filepath.Join(s.Dir, name)); (err == nil) != want {
			t.Errorf("%s is there: %v", name, err == nil)
		}
	}
}

// An install that is stopped leaves nothing under the version's name, and
// what an agent that died left goes at the next start.
func TestSweepAll(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(s.Dir, workPrefix+"1", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.sweep()
	alone(t, s, workPrefix+"1") // another install may be at it
	s.SweepAll()
	alone(t, s)
}
