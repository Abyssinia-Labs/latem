package run

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/store"
)

// A125: only the repository that pins a version gets it, only on a runner
// whose steps run on the host, and one that is not there fails nothing.
func TestProjectToolsAreTheRepositorys(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "rust-1.100.1", "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "cargo"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Paths: config.Paths{Tools: dir}, Repos: map[string]*config.Repo{
		"kist": {Tools: []string{"rust-1.100.1", "node-24.9.0"}}, "other": {},
	}}
	for _, c := range []struct {
		repo, executor string
		want           []string
	}{{"kist", "native", []string{bin}}, {"kist", "docker", nil}, {"other", "native", nil}, {"gone", "native", nil}} {
		x := &execution{o: &Orchestrator{cfg: cfg}, run: store.Run{Repo: c.repo},
			runner: &Runner{Executor: &fakeExecutor{name: c.executor}}}
		if got := x.projectTools(); !slices.Equal(got, c.want) {
			t.Errorf("%s on %s: %v, want %v", c.repo, c.executor, got, c.want)
		}
	}
}
