// Package cache manages mounted build caches.
//
// This file is owned by WS-00 and frozen. The implementation is WS-08.
//
// The design point, from RUNNER_SPEC §14: hosted CI needs save and restore
// because its machines are ephemeral. Ours are not. Caches are mounted, not
// archived — no tarball, no upload, no size ceiling, and no cache step in the
// job.
package cache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
)

// ErrLockTimeout means a per-cache lock could not be acquired within the
// timeout. It maps to protocol.ErrCache. Failing is deliberate: hanging
// forever on a contended cache is worse than a run that says why it stopped.
var ErrLockTimeout = errors.New("cache: lock acquisition timed out")

// Request names one cache a run needs, and where it mounts.
//
// Target comes from the registry's caches[].path at the resolved commit, which
// the cache manager has no way to read. Draft 02's Acquire took only names and
// therefore returned mounts with an empty Target — silent at every layer
// below, because a mount with no target simply does not mount and the build
// runs cold forever (amendment A11).
type Request struct {
	Name   string
	Target string
	// Lock is how the run holds the cache while it is mounted (A117). The
	// zero value is [LockExclusive], §14.3's behaviour before A117.
	Lock LockMode
}

// LockMode is how a run holds a cache's lock (A117).
type LockMode string

const (
	// LockExclusive is flock(LOCK_EX): one run at a time. It is the default,
	// because a store that rewrites shared index files in place — ~/.gradle,
	// ~/.cargo — is corrupted by two writers, and the failures look like flaky
	// builds rather than a cache problem.
	LockExclusive LockMode = "exclusive"
	// LockShared is flock(LOCK_SH): any number of runs mount the cache at
	// once. It is for content-addressed stores — bun's install cache, npm's
	// _cacache, the pnpm store, Go's module cache, pip's http cache — which
	// write each entry under a temporary name and rename it into place, so
	// concurrent processes never see a partial entry. Eviction still takes
	// LOCK_EX, so it waits for every run using the cache.
	LockShared LockMode = "shared"
)

// ParseLockMode reads a lock mode as jobs.yaml or a workflow's `latem-lock`
// input writes it. Empty is [LockExclusive].
func ParseLockMode(s string) (LockMode, error) {
	switch LockMode(s) {
	case "", LockExclusive:
		return LockExclusive, nil
	case LockShared:
		return LockShared, nil
	}
	return "", fmt.Errorf("lock %q must be %q or %q", s, LockExclusive, LockShared)
}

// Exclusive reports whether m excludes every other holder. Anything but
// [LockShared] does, so a mode nobody set fails safe.
func (m LockMode) Exclusive() bool { return m != LockShared }

// Manager provisions caches for runs and reclaims space between them.
type Manager interface {
	// Acquire prepares the requested caches for a run and returns their mounts.
	//
	// at says on which runner and among which jobs: a pull request's job never
	// mounts what a branch's job does (A130).
	//
	// Caches are scoped per runner, never shared between runners, because two
	// runs writing one ~/.gradle corrupt each other in ways that surface as
	// intermittent build failures nobody attributes to caching. Within a
	// runner at concurrency > 1, this takes a per-cache flock held until
	// [Release] — exclusive or shared, as each Request's Lock says (A117) —
	// and returns [ErrLockTimeout] rather than blocking forever.
	//
	// holder names who holds the locks: the run's id. Since A117 more than
	// one run can hold one cache, so a release has to say whose hold it drops.
	//
	// A Request with an empty Target is an error, not a cache that quietly
	// does nothing.
	Acquire(ctx context.Context, at Place, holder string, reqs []Request) ([]executor.CacheMount, error)

	// Release drops holder's locks taken by [Acquire]. It must be idempotent
	// and safe to call after a failed Acquire, and it never drops another
	// holder's shared hold on the same cache.
	Release(ctx context.Context, at Place, holder string, names []string) error

	// List reports known caches and their sizes.
	List(ctx context.Context) ([]Info, error)

	// Prune reclaims space per RUNNER_SPEC §14.4: build layers, oversized
	// volumes by access time, stale workspaces, mirror gc, and leaked Tart VMs.
	Prune(ctx context.Context, opts PruneOptions) (Report, error)

	// FreeGB reports free space on the filesystem holding the work directory,
	// for the disk gates at RUNNER_SPEC §10 steps 5 and 17.
	FreeGB(ctx context.Context) (float64, error)
}

// Info describes one cache.
type Info struct {
	Name   string
	Runner string
	// Group is whose jobs mount it. The zero value is an earlier latem's
	// cache, which none does (A130).
	Group      sharing.Group
	Source     string // volume name or host directory
	SizeBytes  int64
	LastUsedAt time.Time
	// ToolCache is set for a Docker runner's tool cache (A109), which the
	// Docker executor makes and names. It has no Name, Runner or Group here.
	ToolCache bool
}

// Place is where the cache is.
func (i Info) Place() Place { return Place{Runner: i.Runner, Group: i.Group} }

// PruneOptions bounds a prune pass.
type PruneOptions struct {
	// Aggressive is set when free disk has fallen below a runner's floor. It
	// permits evicting caches that would otherwise be kept.
	Aggressive bool
	// MaxVolumeBytes is the per-volume ceiling; oversized volumes are evicted
	// by access time down to 80% of it.
	MaxVolumeBytes int64
	// WorkspaceMaxAge deletes workspaces older than this with no live run.
	WorkspaceMaxAge time.Duration
}

// Report summarises what a prune reclaimed. Callers should log it: a prune
// that silently drops a warm cache is indistinguishable, from the next build's
// perspective, from a bug.
type Report struct {
	BytesReclaimed   int64
	VolumesEvicted   []string
	WorkspacesGone   []string
	VMsReaped        []string
	MirrorsCollected []string
}

// NotImplemented satisfies [Manager] by refusing every call.
type NotImplemented struct{}

var _ Manager = NotImplemented{}

func (NotImplemented) Acquire(context.Context, Place, string, []Request) ([]executor.CacheMount, error) {
	return nil, fmt.Errorf("cache: Acquire: %w", errors.ErrUnsupported)
}

func (NotImplemented) Release(context.Context, Place, string, []string) error {
	return fmt.Errorf("cache: Release: %w", errors.ErrUnsupported)
}

func (NotImplemented) List(context.Context) ([]Info, error) {
	return nil, fmt.Errorf("cache: List: %w", errors.ErrUnsupported)
}

func (NotImplemented) Prune(context.Context, PruneOptions) (Report, error) {
	return Report{}, fmt.Errorf("cache: Prune: %w", errors.ErrUnsupported)
}

func (NotImplemented) FreeGB(context.Context) (float64, error) {
	return 0, fmt.Errorf("cache: FreeGB: %w", errors.ErrUnsupported)
}
