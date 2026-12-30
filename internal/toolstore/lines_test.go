package toolstore

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/mirrorlock"
	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// nodes serves these versions of Node for an arm64 Mac, and an index that
// lists them and what else is given.
func nodes(t *testing.T, m *maker, index string, versions ...string) {
	t.Helper()
	if m.files == nil {
		m.files = map[string][]byte{}
	}
	for _, v := range versions {
		dir := "node-v" + v + "-darwin-arm64"
		data := tarball(t, entry{name: dir + "/bin/node", body: v, exec: true})
		m.files["/dist/v"+v+"/"+dir+".tar.gz"] = data
		m.files["/dist/v"+v+"/SHASUMS256.txt"] = []byte(sumOf(data) + "  " + dir + ".tar.gz\n")
	}
	m.files["/dist/index.json"] = []byte(index)
}

func nodeIndex(versions ...string) string {
	var rows []string
	for _, v := range versions {
		rows = append(rows, `{"version":"v`+v+`","files":["linux-arm64","osx-arm64-tar"]}`)
	}
	return "[" + strings.Join(rows, ",") + "]"
}

func TestInstall_ALineIsItsNewestExactVersion(t *testing.T) {
	s, m := newStore(t, "darwin", "arm64", nil)
	// Out of order, with another line, a pre-release, one with no archive for
	// this Mac, and text that is no version.
	index := `[{"version":"v24.1.0","files":["osx-arm64-tar"]},{"version":"v22.3.0","files":["osx-arm64-tar"]},
		{"version":"v22.21.0","files":["osx-arm64-tar"]},{"version":"v22.30.0-rc.1","files":["osx-arm64-tar"]},
		{"version":"v22.29.0","files":["win-x64-zip"]},{"version":"v22.99.0/../../x","files":["osx-arm64-tar"]}]`
	nodes(t, m, index, "22.21.0")
	var log bytes.Buffer
	line := choice(t, "node-22")
	fetched, err := s.Install(t.Context(), &log, line, Extra{})
	if err != nil || !fetched {
		t.Fatalf("%v, %v\n%s", fetched, err, log.String())
	}
	if !strings.Contains(log.String(), "node-22 is 22.21.0 today, says nodejs.org") {
		t.Errorf("the log does not name it:\n%s", log.String())
	}
	alone(t, s, "node-22", "node-22.21.0")
	if got, ok := s.Copy(line); !ok || got.Name() != "node-22.21.0" {
		t.Errorf("Copy = %v, %v", got.Name(), ok)
	}
	if _, ok := s.Copy(choice(t, "node-22.21")); ok {
		t.Error("a line nobody asked for has a copy")
	}
	for _, path := range m.asked {
		if strings.Contains(path, "x") && strings.Contains(path, "..") {
			t.Errorf("asked for %s", path)
		}
	}
}

func TestInstall_ALineMovesOnlyWhenItIsAskedAgain(t *testing.T) {
	s, m := newStore(t, "darwin", "arm64", nil)
	line := choice(t, "node-22")
	nodes(t, m, nodeIndex("22.21.0"), "22.21.0", "22.22.0")
	install := func(want string) string {
		t.Helper()
		var log bytes.Buffer
		if _, err := s.Install(t.Context(), &log, line, Extra{}); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Copy(line); got.Version != want {
			t.Errorf("node-22 is %s, want %s", got.Version, want)
		}
		return log.String()
	}
	install("22.21.0")
	// Listed, and its archive not there yet: the one before it.
	m.files["/dist/index.json"] = []byte(nodeIndex("22.23.0", "22.22.0", "22.21.0"))
	if got, _ := s.Copy(line); got.Version != "22.21.0" {
		t.Error("a newer release alone moved the line")
	}
	if log := install("22.22.0"); !strings.Contains(log, "node-22.23.0 is listed and not there yet") || !strings.Contains(log, "node-22 moved from 22.21.0 to 22.22.0") {
		t.Errorf("log:\n%s", log)
	}
	// A list that has gone back in time moves nothing back.
	m.files["/dist/index.json"] = []byte(nodeIndex("22.21.0"))
	if log := install("22.22.0"); !strings.Contains(log, "node-22 stays at 22.22.0") {
		t.Errorf("log:\n%s", log)
	}
	alone(t, s, "node-22", "node-22.21.0", "node-22.22.0")

	// An answer that is no list, or has nothing in the line, changes nothing.
	for _, index := range []string{"<html>", "[]", nodeIndex("24.1.0"), strings.Repeat(" ", listLimit+1)} {
		m.files["/dist/index.json"] = []byte(index)
		if _, err := s.Install(t.Context(), io.Discard, line, Extra{}); err == nil {
			t.Errorf("%.20q was taken", index)
		}
	}
	if got, _ := s.Copy(line); got.Version != "22.22.0" {
		t.Errorf("node-22 is %s after answers that are no list", got.Version)
	}
}

// Each maker says its versions its own way.
func TestNewest(t *testing.T) {
	s, m := newStore(t, "darwin", "arm64", map[string][]byte{
		"/dl/": []byte(`[{"version":"go1.27.5","stable":true,"files":[{"os":"darwin","arch":"arm64","kind":"archive"}]},
			{"version":"go1.27.6","stable":true,"files":[{"os":"darwin","arch":"arm64","kind":"installer"}]},
			{"version":"go1.27rc1","stable":false,"files":[{"os":"darwin","arch":"arm64","kind":"archive"}]},
			{"version":"go1.27.10","stable":true,"files":[{"os":"darwin","arch":"arm64","kind":"archive"}]}]`),
		"/repos/oven-sh/bun/git/matching-refs/tags/bun-v1.3.": []byte(`[{"ref":"refs/tags/bun-v1.3.3"},{"ref":"refs/tags/bun-v1.3.14"},{"ref":"refs/tags/bun-v1.3.20-canary"}]`),
		"/dist/channel-rust-1.100.toml":                       []byte("[pkg.rust]\nversion = \"1.100.1 (1159e78c4 2026-09-14)\"\n"),
	})
	for name, want := range map[string]string{"go-1.27": "1.27.10", "bun-1.3": "1.3.14", "rust-1.100": "1.100.1"} {
		list, err := s.newest(t.Context(), choice(t, name))
		if err != nil || list[0].Version != want {
			t.Errorf("%s: %v, %v; want %s", name, list, err, want)
		}
	}
	if _, err := s.newest(t.Context(), choice(t, "rust-1.999")); !errors.Is(err, ErrNoVersion) {
		t.Errorf("a line its maker does not have: %v", err)
	}
	if len(m.asked) != 4 {
		t.Errorf("asked for %v", m.asked)
	}
}

// here puts an exact version in the store without a maker.
func here(t *testing.T, s Store, name string) tools.Choice {
	t.Helper()
	c := choice(t, name)
	bin := filepath.Join(s.Path(c), "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, c.Tool.Command), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

// A link that latem would not have made serves nothing.
func TestLineCopy_OnlyLatemsOwnLinks(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	here(t, s, "node-22.21.0")
	here(t, s, "node-24.1.0")
	here(t, s, "bun-1.3.3")
	link := s.Path(choice(t, "node-22"))
	for to, want := range map[string]bool{"node-22.21.0": true, "node-24.1.0": false, "bun-1.3.3": false, "node-22.99.0": false,
		"../" + filepath.Base(s.Dir) + "/node-22.21.0": false, s.Dir + "/node-22.21.0": false, "node-22": false} {
		_ = os.Remove(link)
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.LineCopy(choice(t, "node-22")); ok != want {
			t.Errorf("a link to %s: %v, want %v", to, ok, want)
		}
	}
}

// Nothing takes a version away from a job that has it, and any number of
// jobs have one at once.
func TestUse_HoldsAVersion(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	c := here(t, s, "node-22.21.0")
	here(t, s, "node-20.1.0")
	if err := s.point(choice(t, "node-22"), c); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(s.Path(c), old, old); err != nil {
		t.Fatal(err)
	}
	if got := s.LastUsed(c); time.Since(got) < 39*24*time.Hour {
		t.Errorf("a version no job has had was used at %s", got)
	}
	one, err := s.Use(c)
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.Use(c)
	if err != nil {
		t.Fatal(err)
	}
	one()
	if err := s.Remove(c); !errors.Is(err, ErrInUse) {
		t.Errorf("removed from under a job: %v", err)
	}
	if _, ok := s.Copy(choice(t, "node-22")); !ok {
		t.Error("a refused removal took the line's link")
	}
	two()
	if got := s.LastUsed(c); time.Since(got) > time.Minute {
		t.Errorf("last used at %s", got)
	}
	names := func() []string {
		var out []string
		for _, v := range s.Versions(c.Tool) {
			out = append(out, v.Name())
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"node-22.21.0", "node-20.1.0"}) {
		t.Errorf("Versions = %v", got)
	}
	if err := s.Remove(c); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Equal(got, []string{"node-20.1.0"}) {
		t.Errorf("Versions = %v", got)
	}
	if _, err := os.Lstat(s.Path(choice(t, "node-22"))); !os.IsNotExist(err) {
		t.Errorf("the line's link is still there: %v", err)
	}
	if _, err := s.Use(c); err == nil {
		t.Error("a version that is gone was taken")
	}
	// While it is being removed, nobody gets it.
	other := choice(t, "node-20.1.0")
	free, ok, err := mirrorlock.TryLock(s.Path(other), true)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := s.Use(other); !errors.Is(err, ErrInUse) {
		t.Errorf("taken while it is removed: %v", err)
	}
	free()
}
