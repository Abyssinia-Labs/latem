package toolstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/Abyssinia-Labs/latem/internal/mirrorlock"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/versions"
)

// A line, node-22, is the newest exact version that begins so (A127). Its copy
// is an exact version like any other, node-22.21.0, and a link beside it named
// after the line says which one that is. The link moves only when somebody
// asks for the line again: a newer release alone moves nothing.

const (
	// listLimit bounds a maker's list of its versions. Go's is the largest,
	// at 2.3 MB.
	listLimit = 16 << 20
	// tries is how many of a line's newest versions an install asks for: a
	// tag can be there an hour before its archives are.
	tries = 3
)

// newest are the versions of line its maker has for this machine, the newest
// first. Every one is a whole version in the line; what else the maker's list
// says is left out.
func (s Store) newest(ctx context.Context, line tools.Choice) ([]tools.Choice, error) {
	goos, goarch, err := s.machine()
	if err != nil {
		return nil, err
	}
	var said []string
	switch line.Tool.Name {
	case tools.Node:
		var list []struct {
			Version string   `json:"version"`
			Files   []string `json:"files"`
		}
		// The archives are .tar.gz on both, and "osx-arm64-tar" says so.
		file := map[string]string{"darwin/arm64": "osx-arm64-tar", "darwin/amd64": "osx-x64-tar",
			"linux/arm64": "linux-arm64", "linux/amd64": "linux-x64"}[goos+"/"+goarch]
		if err := s.list(ctx, "https://nodejs.org/dist/index.json", &list); err != nil {
			return nil, err
		}
		for _, r := range list {
			if slices.Contains(r.Files, file) {
				said = append(said, strings.TrimPrefix(r.Version, "v"))
			}
		}
	case tools.Go:
		var list []struct {
			Version string `json:"version"`
			Stable  bool   `json:"stable"`
			Files   []struct {
				OS   string `json:"os"`
				Arch string `json:"arch"`
				Kind string `json:"kind"`
			} `json:"files"`
		}
		if err := s.list(ctx, "https://go.dev/dl/?mode=json&include=all", &list); err != nil {
			return nil, err
		}
		for _, r := range list {
			for _, f := range r.Files {
				if r.Stable && f.OS == goos && f.Arch == goarch && f.Kind == "archive" {
					said = append(said, strings.TrimPrefix(r.Version, "go"))
					break
				}
			}
		}
	case tools.Bun:
		var list []struct {
			Ref string `json:"ref"`
		}
		if err := s.list(ctx, "https://api.github.com/repos/oven-sh/bun/git/matching-refs/tags/bun-v"+line.Version+".", &list); err != nil {
			return nil, err
		}
		for _, r := range list {
			said = append(said, strings.TrimPrefix(r.Ref, "refs/tags/bun-v"))
		}
	case tools.Rust:
		// Rust has a file for each line, which names its newest.
		var channel struct {
			Pkg struct {
				Rust struct {
					Version string `toml:"version"`
				} `toml:"rust"`
			} `toml:"pkg"`
		}
		if err := s.list(ctx, "https://static.rust-lang.org/dist/channel-rust-"+line.Version+".toml", &channel); err != nil {
			return nil, err
		}
		version, _, _ := strings.Cut(channel.Pkg.Rust.Version, " ") // "1.90.0 (1159e78c4 2025-09-14)"
		said = append(said, version)
	default:
		return nil, fmt.Errorf("latem does not know where %s comes from", line.Tool.Title)
	}
	var out []tools.Choice
	for _, v := range said {
		if c := (tools.Choice{Tool: line.Tool, Version: v}); inLine(c, line) && !slices.ContainsFunc(out,
			func(o tools.Choice) bool { return o.Version == v }) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b tools.Choice) int { return number(b).Compare(number(a)) })
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s lists nothing in %s", ErrNoVersion, line.Tool.Version.From, line.Title())
	}
	return out, nil
}

// inLine reports whether c is an exact version that begins with line.
func inLine(c, line tools.Choice) bool {
	return c.Tool.Name == line.Tool.Name && c.ForProject() && line.Line() && strings.HasPrefix(c.Version, line.Version+".")
}

func number(c tools.Choice) versions.Version {
	v, _, _ := versions.Parse(c.Version)
	return v
}

// list reads a maker's list of versions into v.
func (s Store) list(ctx context.Context, url string, v any) error {
	resp, err := s.do(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	switch status := resp.StatusCode; status {
	case http.StatusOK:
	case http.StatusNotFound:
		return fmt.Errorf("%w (%s)", ErrNoVersion, url)
	case http.StatusForbidden, http.StatusTooManyRequests:
		return fmt.Errorf("%s answers nobody from this address for now (%d): try again in an hour", url, status)
	default:
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, listLimit+1))
	if err != nil {
		return err
	}
	if len(data) > listLimit {
		return fmt.Errorf("%s is larger than any of these are", url)
	}
	if strings.HasSuffix(url, ".toml") {
		err = toml.Unmarshal(data, v)
	} else {
		err = json.Unmarshal(data, v)
	}
	if err != nil {
		return fmt.Errorf("%s is no list of versions: %w", url, err)
	}
	return nil
}

// Due is the exact version that installing line now would give it, and whether
// the line has that one already.
func (s Store) Due(ctx context.Context, line tools.Choice) (c tools.Choice, has bool, err error) {
	list, err := s.newest(ctx, line)
	if err != nil {
		return tools.Choice{}, false, err
	}
	if had, here := s.LineCopy(line); here && number(list[0]).Compare(number(had)) <= 0 {
		return had, true, nil
	}
	return list[0], false, nil
}

// installLine puts the newest version of line in the store, and points the
// line at it once it is whole. A list that has nothing newer than what the
// line has leaves it.
func (s Store) installLine(ctx context.Context, w io.Writer, line tools.Choice, extra Extra) (bool, error) {
	list, err := s.newest(ctx, line)
	if err != nil {
		return false, err
	}
	had, has := s.LineCopy(line)
	if len(list) > tries {
		list = list[:tries]
	}
	for i, c := range list {
		if has && number(c).Compare(number(had)) <= 0 {
			_, _ = fmt.Fprintf(w, "%s stays at %s: %s has nothing newer\n", line.Name(), had.Version, line.Tool.Version.From)
			return s.Install(ctx, w, had, extra) // its extras may still be missing
		}
		_, _ = fmt.Fprintf(w, "%s is %s today, says %s\n", line.Name(), c.Version, line.Tool.Version.From)
		fetched, err := s.Install(ctx, w, c, extra)
		if errors.Is(err, ErrNoVersion) && i+1 < len(list) {
			_, _ = fmt.Fprintf(w, "%s is listed and not there yet\n", c.Name())
			continue
		}
		if err != nil {
			return fetched, err
		}
		if err := s.point(line, c); err != nil {
			return fetched, err
		}
		if has {
			_, _ = fmt.Fprintf(w, "%s moved from %s to %s\n", line.Name(), had.Version, c.Version)
		}
		return true, nil
	}
	return false, ErrNoVersion // not reached: the last one returned
}

// point makes line's link name c, in one rename.
func (s Store) point(line, c tools.Choice) error {
	work, err := os.MkdirTemp(s.Dir, workPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	link := filepath.Join(work, "link")
	if err := os.Symlink(c.Name(), link); err != nil {
		return err
	}
	return os.Rename(link, s.Path(line))
}

// LineCopy is the exact version line's link names, if it is one in that line
// and is here. A link that says anything else is no link of latem's.
func (s Store) LineCopy(line tools.Choice) (tools.Choice, bool) {
	name, err := os.Readlink(s.Path(line))
	if err != nil {
		return tools.Choice{}, false
	}
	c, err := tools.Parse(name)
	if err != nil || !inLine(c, line) {
		return tools.Choice{}, false
	}
	_, here := s.Bin(c)
	return c, here
}

// Copy is the exact version that c, one itself or a line, is here as.
func (s Store) Copy(c tools.Choice) (tools.Choice, bool) {
	if c.Line() {
		return s.LineCopy(c)
	}
	_, here := s.Bin(c)
	return c, here && c.ForProject()
}

// HasTargets reports whether c, an exact version that is here, compiles for
// each of targets. Only Rust's are parts of their own.
func (s Store) HasTargets(c tools.Choice, targets []string) bool {
	for _, target := range targets {
		if c.Tool.Name != tools.Rust {
			break
		}
		if !targetPattern.MatchString(target) {
			return false
		}
		if _, err := os.Stat(filepath.Join(s.Path(c), "lib", "rustlib", target)); err != nil {
			return false
		}
	}
	return true
}

// Versions are the exact versions of tool that are here, the newest first. A
// line's copy is one of them.
func (s Store) Versions(tool tools.Tool) []tools.Choice {
	entries, _ := os.ReadDir(s.Dir)
	var out []tools.Choice
	for _, e := range entries {
		c, err := tools.Parse(e.Name())
		if err != nil || c.Tool.Name != tool.Name || !c.ForProject() || !e.IsDir() {
			continue
		}
		if _, here := s.Bin(c); here {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b tools.Choice) int { return number(b).Compare(number(a)) })
	return out
}

// ErrInUse is a version that a job has on its PATH, or that is being removed.
var ErrInUse = errors.New("it is in use")

// Use holds c, an exact version that is here, for a job, until release: it is
// not removed meanwhile, whatever becomes of its line. Any number of jobs hold
// one at once. The hold is the kernel's, so an agent that dies holds nothing.
func (s Store) Use(c tools.Choice) (release func(), err error) {
	free, ok, err := mirrorlock.TryLock(s.Path(c), false)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: %w", c.Name(), ErrInUse)
	}
	if _, here := s.Bin(c); !here {
		free()
		return nil, fmt.Errorf("%s: %w", c.Name(), os.ErrNotExist)
	}
	stamp := func() { now := time.Now(); _ = os.Chtimes(mirrorlock.Path(s.Path(c)), now, now) }
	stamp()
	return func() { stamp(); free() }, nil
}

// LastUsed is when a job last had c, or when it was put here if none has
// since.
func (s Store) LastUsed(c tools.Choice) time.Time {
	var last time.Time
	for _, path := range []string{s.Path(c), mirrorlock.Path(s.Path(c))} {
		if info, err := os.Stat(path); err == nil && info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return last
}

// Prune removes the versions no job has had since before, but for those keep
// names and those a job has now, and returns the names of what it removed.
func (s Store) Prune(before time.Time, keep []string) []string {
	var out []string
	for _, t := range tools.List() {
		for _, c := range s.Versions(t) {
			if s.LastUsed(c).Before(before) && !slices.Contains(keep, c.Name()) && s.Remove(c) == nil {
				out = append(out, c.Name())
			}
		}
	}
	return out
}

// Remove takes c, an exact version, away, with every line's link that names
// it. It is ErrInUse while a job has it.
func (s Store) Remove(c tools.Choice) error {
	if !c.ForProject() {
		return fmt.Errorf("%s is not an exact version", c.Name())
	}
	free, ok, err := mirrorlock.TryLock(s.Path(c), true)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s: %w", c.Name(), ErrInUse)
	}
	defer free()
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		link := filepath.Join(s.Dir, e.Name())
		if name, err := os.Readlink(link); err == nil && name == c.Name() {
			if err := os.Remove(link); err != nil {
				return err
			}
		}
	}
	// Out of its name first, so that it is never there in part.
	work, err := os.MkdirTemp(s.Dir, workPrefix)
	if err != nil {
		return err
	}
	if err := os.Rename(s.Path(c), filepath.Join(work, "gone")); err != nil {
		_ = os.RemoveAll(work)
		return err
	}
	return os.RemoveAll(work)
}
