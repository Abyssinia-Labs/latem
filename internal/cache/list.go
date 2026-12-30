package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// listDirs reports the caches that are host directories, an earlier latem's
// among them.
func (l *Local) listDirs() ([]Info, error) {
	var out []Info
	for _, kind := range append([]sharing.Kind{sharing.Unused}, sharing.Kinds...) {
		root := filepath.Join(l.paths.caches(), kind.Dir())
		runners, err := subdirs(root)
		if err != nil {
			return out, err
		}
		for _, runner := range runners {
			if l.volumeBacked(runner) {
				continue // its caches are volumes; this directory holds only locks
			}
			groups := []sharing.Group{{Kind: kind}}
			if kind == sharing.Pulls || kind == sharing.Changes {
				repos, err := subdirs(filepath.Join(root, runner))
				if err != nil {
					return out, err
				}
				groups = groups[:0]
				for _, repo := range repos {
					groups = append(groups, sharing.Group{Kind: kind, Repo: repo})
				}
			}
			for _, group := range groups {
				at := Place{Runner: runner, Group: group}
				names, err := subdirs(filepath.Join(l.paths.caches(), group.Dir(runner)))
				if err != nil {
					return out, err
				}
				for _, name := range names {
					dir := l.paths.cacheDir(at, name)
					out = append(out, Info{
						Name: name, Runner: runner, Group: group, Source: dir,
						SizeBytes:  treeSize(dir),
						LastUsedAt: l.lastUsed(l.paths.lockPath(at, name, false)),
					})
				}
			}
		}
	}
	return out, nil
}

// subdirs are the directories in dir that a runner, a repository or a cache
// can be named for: none that starts with a dot, which are ours.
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
			info.LastUsedAt = l.lastUsed(l.paths.lockPath(info.Place(), v.Cache, true))
		}
		out = append(out, info)
	}
	return out, nil
}

// Unused lists what an earlier latem shared between every job on a runner,
// and no job mounts any more (A130): caches, and Docker runners' tool caches.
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

// RemoveUnused deletes one of [Local.Unused], whatever its runner is now. A
// cache is deleted under its lock, as by [Local.Remove]; a volume that a
// container still has is refused by Docker.
func (l *Local) RemoveUnused(ctx context.Context, in Info) error {
	if in.ToolCache {
		if l.opts.Docker == nil {
			return cacheErr(nil, "no docker client is configured")
		}
		if err := l.opts.Docker.VolumeRemove(ctx, in.Source); err != nil {
			return cacheErr(err, "removing volume %s", in.Source)
		}
		return nil
	}
	if in.Group.Kind != sharing.Unused {
		return cacheErr(nil, "cache %q is in use by %s", in.Name, in.Group)
	}
	// What it is says where it is: its runner may be another kind by now, or
	// no longer in the config.
	directory := filepath.IsAbs(in.Source)
	if err := l.remove(ctx, in.Place(), in.Name, !directory); err != nil {
		return err
	}
	if directory {
		// And the lock file with it, which Remove leaves for the next run.
		// There is none, and an empty cache would be listed for good.
		if err := os.RemoveAll(in.Source); err != nil {
			return cacheErr(err, "removing %s", in.Source)
		}
		_ = os.Remove(filepath.Dir(in.Source)) // the runner's, once it is empty
	}
	return nil
}
