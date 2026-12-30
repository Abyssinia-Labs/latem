package cache

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// Executor kinds, as they appear in the agent's config. A runner's kind decides
// what backs its caches: Docker named volumes, or host directories shared into
// a VM with `tart run --dir` (RUNNER_SPEC §14.1, §14.2).
const (
	ExecutorDocker = "docker"
	ExecutorTart   = "tart"
	ExecutorNative = "native"
)

// Label keys stamped on every managed volume.
//
// The name alone cannot be parsed back into its parts: "latem-cache-mac-mini-
// pnpm-store" splits as (mac, mini-pnpm-store) or (mac-mini, pnpm-store) with
// equal justification, because both a runner name and a cache name may contain
// a hyphen. RUNNER_SPEC §14.1 specifies the name and does not say how to read
// it back, so the labels carry the truth and the name stays human-legible.
const (
	LabelManaged = "latem.managed"
	LabelRunner  = "latem.runner"
	LabelCache   = "latem.cache"
	// LabelFor and LabelRepo are the [sharing.Group] whose jobs mount it
	// (A130). A volume without LabelFor is an earlier latem's.
	LabelFor  = "latem.cache.for"
	LabelRepo = "latem.cache.repo"
)

// Defaults from RUNNER_SPEC §14.3, §14.4 and §13.
const (
	// DefaultLockTimeout is §14.3's ten minutes. After it, the run fails
	// E_CACHE rather than hanging forever on a contended cache.
	DefaultLockTimeout = 10 * time.Minute
	// DefaultMaxVolumeBytes is the per-cache ceiling, 25 GB.
	DefaultMaxVolumeBytes int64 = 25 << 30
	// DefaultWorkspaceMaxAge deletes workspaces with no live run after a day.
	DefaultWorkspaceMaxAge = 24 * time.Hour
	// StaleMirrorAge is the age at which a mirror is *reported* by
	// `latem doctor`. It is never auto-deleted: a mirror may be the only local
	// copy of a repository whose origin has since gone away.
	StaleMirrorAge = 90 * 24 * time.Hour
	// buildCacheKeep is §14.4's `buildx prune --filter until=168h`.
	buildCacheKeep = 168 * time.Hour
	// mirrorGCPrune is §14.4's `git gc --prune=30.days.ago`.
	mirrorGCPrune = "--prune=30.days.ago"
	// evictTarget is the fraction of the cap an eviction aims for. Evicting to
	// exactly the cap means the next build immediately trips it again.
	evictTarget = 0.8
	// lockFileName is §14.3's `<cache-root>/.latem-lock`.
	lockFileName = ".latem-lock"
)

// Per-runner disk floors from RUNNER_SPEC §13 and finding F12. Draft 01's
// single global 20 GB was sized for containers and would admit an iOS build
// onto a machine that cannot hold one — a Tart image carrying Xcode is 140 GB
// before the build writes a byte.
const (
	DockerMinFreeGB float64 = 40
	NativeMinFreeGB float64 = 60
	TartMinFreeGB   float64 = 150
)

// DefaultMinFreeGB is the floor for a runner whose config does not set one.
// An unknown executor gets the strictest floor, because guessing low is the
// error that fails a build at 80%.
func DefaultMinFreeGB(executor string) float64 {
	switch executor {
	case ExecutorDocker:
		return DockerMinFreeGB
	case ExecutorNative:
		return NativeMinFreeGB
	case ExecutorTart:
		return TartMinFreeGB
	default:
		return TartMinFreeGB
	}
}

// namePattern shapes runner and cache names. It is the pattern the registry
// already enforces on caches[].name, repeated here because these names become
// Docker volume names and filesystem paths, and a package that builds a path
// from a string should be the one that checks it (see protocol.ValidateID).
//
// The leading class excludes "." and "-", so no name can be ".", "..", or a
// leading-dash string a command-line tool would read as a flag.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func validateName(kind, name string) error {
	if name == "" {
		return fmt.Errorf("cache: %s name is empty", kind)
	}
	if !namePattern.MatchString(name) {
		return fmt.Errorf("cache: %s name %q must match %s — it becomes a volume name and a path",
			kind, name, namePattern)
	}
	return nil
}

// Place is where a job's caches are: on which runner, and among which jobs
// (A130). Only a Docker runner has more than one group of them.
//
// The runner is in it because two runners' runs would corrupt each other's
// stores (§14.3). The repository is in it only for pull requests and changes
// runs: a branch's jobs share across repositories, because package stores are
// content-addressed and benefit from it.
type Place struct {
	Runner string
	Group  sharing.Group
}

func (p Place) validate() error {
	if err := validateName("runner", p.Runner); err != nil {
		return err
	}
	return p.Group.Validate()
}

// VolumeName is RUNNER_SPEC §14.1's name for a cache's volume, such as
// `latem-cache.branches-<runner>-<cache>-<digest>`.
func VolumeName(p Place, name string) string {
	return p.Group.Volume(sharing.CacheVolume, p.Runner, name)
}

// paths derives every path the cache subsystem uses from the agent root
// (~/.latem). Keeping them in one place means a layout change is one edit
// rather than a grep.
// paths locates the trees this package sweeps.
//
// work and mirrors are overridable because config.Paths makes them so:
// `agent.work_dir` relocates the work tree, and a relocated tree can sit on a
// different filesystem. Deriving them from root regardless meant FreeGB
// measured the wrong disk — silently, on exactly the gate (§10 steps 5 and 17)
// that exists to stop a build dying at 80% with a full disk (amendment A24).
type paths struct {
	root      string
	workDir   string
	mirrorDir string
}

func (p paths) caches() string { return filepath.Join(p.root, "caches") }

func (p paths) work() string {
	if p.workDir != "" {
		return p.workDir
	}
	return filepath.Join(p.root, "work")
}

func (p paths) mirrors() string {
	if p.mirrorDir != "" {
		return p.mirrorDir
	}
	return filepath.Join(p.root, "mirrors")
}

// cacheDir is §14.2's `~/.latem/caches/<runner>/<cache-name>/`.
func (p paths) cacheDir(runner, name string) string {
	return filepath.Join(p.caches(), runner, name)
}

// dirLock is the flock file of a cache that is a directory: §14.3 literally,
// `.latem-lock` inside the cache root.
func (p paths) dirLock(runner, name string) string {
	return filepath.Join(p.cacheDir(runner, name), lockFileName)
}

// volumeLock is the flock file of a cache that is a Docker volume.
//
// There is no host-visible cache root to put it in: on Docker Desktop for macOS
// the volume lives inside the daemon's VM and /var/lib/docker is not a path this
// process can open. So the lock lives beside the cache tree instead, and is
// named for the volume, so that two locks can never be for one volume.
func (p paths) volumeLock(volume string) string {
	return filepath.Join(p.caches(), ".locks", ".volumes", volume+lockFileName)
}

// oldVolumeLock is the one an earlier latem took for a volume of its own.
func (p paths) oldVolumeLock(runner, name string) string {
	return filepath.Join(p.caches(), ".locks", runner, name+lockFileName)
}

// lockOf is the flock file of a listed cache, by what it was found to be: its
// runner may be of another kind by now, or gone from the config.
func (p paths) lockOf(in Info) string {
	switch {
	case !in.isVolume():
		return p.dirLock(in.Runner, in.Name)
	case in.Group.Kind == sharing.Unused:
		return p.oldVolumeLock(in.Runner, in.Name)
	}
	return p.volumeLock(in.Source)
}

// isDotName reports whether a directory entry is one of ours rather than a
// runner or cache. Names are validated against namePattern, which forbids a
// leading dot, so anything dotted is administrative.
func isDotName(name string) bool { return strings.HasPrefix(name, ".") }
