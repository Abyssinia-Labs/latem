package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// listDirs reports the caches that are host directories. A Docker runner's are
// volumes, so a directory of one is from when it was another kind of runner. No
// job mounts that, nor one whose runner is not in the config any more. Once such
// a directory is empty, it is not reported.
func (l *Local) listDirs() ([]Info, error) {
	runners, err := subdirs(l.paths.caches())
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, runner := range runners {
		names, err := subdirs(filepath.Join(l.paths.caches(), runner))
		if err != nil {
			return out, err
		}
		group := sharing.ForBranches()
		if _, known := l.opts.Runners[runner]; !known || l.volumeBacked(runner) {
			group = sharing.Group{}
		}
		for _, name := range names {
			dir := l.paths.cacheDir(runner, name)
			if group.Kind == sharing.Unused && emptied(dir) {
				continue
			}
			out = append(out, Info{
				Name: name, Runner: runner, Group: group, Source: dir,
				SizeBytes:  treeSize(dir),
				LastUsedAt: l.lastUsed(l.paths.dirLock(runner, name)),
			})
		}
	}
	return out, nil
}

// emptied reports a cache's directory with nothing in it but its lock file.
func emptied(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() != lockFileName })
}

// subdirs are the directories in dir that a runner or a cache can be named
// for: none that starts with a dot, which are ours.
func subdirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cache: reading %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !isDotName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func (l *Local) listVolumes(ctx context.Context) ([]Info, error) {
	vols, err := l.opts.Docker.VolumeList(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(vols))
	for _, v := range vols {
		info := Info{
			Name:      v.Cache,
			Runner:    v.Runner,
			Group:     v.Group,
			Source:    v.Name,
			SizeBytes: v.SizeBytes,
			ToolCache: strings.HasPrefix(v.Name, sharing.ToolCacheVolume),
		}
		if !info.ToolCache {
			if info.Name == "" {
				continue // a run's own volume (A44), which is no cache
			}
			info.LastUsedAt = l.lastUsed(l.paths.lockOf(info))
		}
		out = append(out, info)
	}
	return out, nil
}

// Unused lists what no job mounts any more (A130): the caches and tool caches
// that an earlier latem shared between every job on a Docker runner, and the
// directories of a runner that is a Docker one now or is gone. A person may still
// use such a directory, through the link a native job left in their home.
func (l *Local) Unused(ctx context.Context) ([]Info, error) {
	all, err := l.List(ctx)
	var out []Info
	for _, in := range all {
		if in.Unused() {
			out = append(out, in)
		}
	}
	return out, err
}

// Unused reports whether it is one of [Local.Unused].
func (in Info) Unused() bool {
	if in.ToolCache {
		return strings.HasPrefix(in.Source, sharing.ToolCacheVolume+"-")
	}
	return in.Name != "" && in.Group.Kind == sharing.Unused
}

// IsVolume reports whether the cache is a Docker volume, and not a directory.
func (in Info) IsVolume() bool { return !filepath.IsAbs(in.Source) }
