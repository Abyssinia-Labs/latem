package artifact

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// ErrNotReported is what [Source.Open] answers for a path its run did not
// report, and for one whose file is gone: retention removed it, or the budget
// evicted it before its date. A control plane is told the same thing for
// both, E_ARTIFACT, because both mean there is no such file to send.
var ErrNotReported = errors.New("no such artifact")

// Lister is the store's half of [Source]: what a run reported collecting.
type Lister interface {
	Artifacts(ctx context.Context, runID string) ([]protocol.ArtifactRef, error)
}

// Source opens one artifact a run reported, for a fetch (A120).
//
// What it may open is decided by the store, not by the request: the path must
// be one the run reported, matched exactly, and the file must be a regular
// file under Root/<run-id>/. A path from outside is compared with the
// recorded ones and is never joined to anything until it has matched one.
type Source struct {
	DB Lister
	// Root is the artifact directory, config.Paths.Artifacts.
	Root string
}

// Open finds the artifact runID reported at path and opens it. The caller
// closes the file. The reference returned is the recorded one: its SHA256 is
// what the bytes must hash to.
func (s Source) Open(ctx context.Context, runID, path string) (*os.File, protocol.ArtifactRef, error) {
	if err := protocol.ValidateID(runID); err != nil {
		return nil, protocol.ArtifactRef{}, err
	}
	refs, err := s.DB.Artifacts(ctx, runID)
	if err != nil {
		return nil, protocol.ArtifactRef{}, fmt.Errorf("reading %s's artifacts: %w", runID, err)
	}
	for _, ref := range refs {
		if ref.Path != path {
			continue
		}
		f, err := openUnder(s.Root, runID, ref.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, ref, fmt.Errorf("%w: %s's %s is no longer on this machine", ErrNotReported, runID, path)
		case err != nil:
			return nil, ref, err
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != ref.SizeBytes {
			_ = f.Close()
			return nil, ref, fmt.Errorf(
				"%w: %s's %s has changed since it was recorded", ErrNotReported, runID, path)
		}
		return f, ref, nil
	}
	return nil, protocol.ArtifactRef{}, fmt.Errorf("%w: %s reported no artifact at %q", ErrNotReported, runID, path)
}

// openUnder opens a recorded artifact through an [os.Root] at the artifact
// directory, so nothing it opens can be outside it: not by a "..", not by an
// absolute path, and not by a symlink placed in the run's directory after the
// collector wrote it. The run's directory and the recorded path are checked
// local first, as [Locate] does, so a row nothing should have written is
// refused rather than resolved.
func openUnder(root, runID, rel string) (*os.File, error) {
	name := filepath.Join(runID, filepath.FromSlash(rel))
	if !filepath.IsLocal(name) || filepath.Dir(filepath.Clean(name)) == "." {
		return nil, fmt.Errorf("%s records an artifact at %q, outside its own directory — refusing to open it", runID, rel)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	fi, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		// The store holds copies, never links or directories, so whatever is
		// at this path now is not the file that was recorded.
		return nil, fs.ErrNotExist
	}
	return r.Open(name)
}

// Locate is where a recorded artifact is on this machine, or "" when that
// file is no longer there. It stats and opens nothing.
//
// A recorded path that is not local is refused rather than resolved. The
// collector never records one that escapes the workspace, so this is a row
// nothing should have written — and what this returns is a path somebody
// copies off the machine, or that a fetch sends. Outside the run's directory,
// it could be any file on it.
func Locate(root, runID, rel string) (string, error) {
	name := filepath.Join(runID, filepath.FromSlash(rel))
	if !filepath.IsLocal(name) || filepath.Dir(filepath.Clean(name)) == "." {
		return "", fmt.Errorf("%s records an artifact at %q, outside its own directory — refusing to resolve it", runID, rel)
	}
	r, err := os.OpenRoot(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	}
	defer func() { _ = r.Close() }()
	fi, err := r.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	case !fi.Mode().IsRegular():
		// The store holds copies, never links or directories, so whatever is
		// at this path now is not the file that was recorded.
		return "", nil
	}
	return filepath.Join(root, name), nil
}
