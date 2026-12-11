package artifact

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

type refs []protocol.ArtifactRef

func (r refs) Artifacts(context.Context, string) ([]protocol.ArtifactRef, error) { return r, nil }

// A120: a fetch opens only what the run recorded, under its own directory,
// and never by a link that points out of it.
func TestSource_OpensOnlyWhatWasRecorded(t *testing.T) {
	root := t.TempDir()
	run := filepath.Join(root, "r_open")
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "app.ipa"), []byte("ipa"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(run, "link.ipa")); err != nil {
		t.Fatal(err)
	}
	src := Source{Root: root, DB: refs{
		{Path: "app.ipa", SizeBytes: 3},
		{Path: "link.ipa", SizeBytes: 6},
		{Path: "../../etc/passwd", SizeBytes: 1},
		{Path: "gone.ipa", SizeBytes: 1},
	}}

	f, _, err := src.Open(t.Context(), "r_open", "app.ipa")
	if err != nil {
		t.Fatalf("a recorded file was refused: %v", err)
	}
	_ = f.Close()

	for path, want := range map[string]error{
		"link.ipa":         ErrNotReported, // a link out of the run's directory
		"gone.ipa":         ErrNotReported, // removed since
		"never.ipa":        ErrNotReported, // not recorded
		"../../etc/passwd": nil,            // recorded by nothing that should have: refused, not resolved
	} {
		f, _, err := src.Open(t.Context(), "r_open", path)
		if err == nil {
			_ = f.Close()
			t.Errorf("opened %q", path)
			continue
		}
		if want != nil && !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", path, err, want)
		}
	}
}
