package agent

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// lockedConfig has acme/app's production on the list, unless names are given.
func lockedConfig(t *testing.T, names ...string) *config.Config {
	t.Helper()
	cfg := newConfigDir(t, configOptions{repoURL: "https://github.com/acme/app.git"})
	if len(names) == 0 {
		names = []string{"production"}
	}
	cfg.Repos["app"].ReleaseEnvironments = names
	return cfg
}

func listed(t *testing.T, a *Agent) protocol.ReleaseEnvironment {
	t.Helper()
	repos := healthRepos(a)
	if len(repos) == 0 || len(repos[0].ReleaseEnvironments) != 1 {
		t.Fatalf("the heartbeat lists %+v", repos)
	}
	return repos[0].ReleaseEnvironments[0]
}

// besideTheAgent is a connection of the test's own to the agent's database,
// which waits for the agent's writes as the agent's own do.
func besideTheAgent(t *testing.T, cfg *config.Config) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+cfg.Paths.DB+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return raw
}

func quickCleanups(o *Options) {
	o.CleanupsInterval, o.ReleasesInterval = 20*time.Millisecond, 20*time.Millisecond
}

func TestHealth_SaysWhichEnvironmentsNeedAReleaseSinceWhen(t *testing.T) {
	cfg := lockedConfig(t, "Prod EU")
	second := *cfg.Repos["app"]
	second.GitHub, second.ReleaseEnvironments = "ACME/app", nil
	cfg.Repos["app-again"] = &second

	ta := newTestAgent(t, cfg, nil)
	r := ta.run(t)
	first := listed(t, ta.Agent)
	if at, err := time.Parse(time.RFC3339, first.Since); first.Name != "Prod EU" || !first.Ready || err != nil || time.Since(at) > time.Minute {
		t.Errorf("listed %+v (%v)", first, err)
	}
	if repos := healthRepos(ta.Agent); len(repos) != 2 || len(repos[1].ReleaseEnvironments) != 1 || repos[1].ReleaseEnvironments[0] != first {
		t.Errorf("another key of the same repository says %+v", repos)
	}
	r.stop()
	if err := r.wait(t, 30*time.Second); err != nil {
		t.Fatal(err)
	}

	again := newTestAgent(t, cfg, nil)
	again.run(t)
	if got := listed(t, again.Agent); got != first {
		t.Errorf("after a restart it says %+v, and before it said %+v", got, first)
	}
}

func TestReload_PutsAnEnvironmentOnTheListAtOnce(t *testing.T) {
	cfg := newConfigDir(t, configOptions{repoURL: "https://github.com/acme/app.git"})
	ta := newTestAgent(t, cfg, func(o *Options) { o.HeartbeatInterval = time.Hour })
	ta.run(t)
	if repos := healthRepos(ta.Agent); repos[0].ReleaseEnvironments != nil {
		t.Errorf("without a list it says %+v", repos[0])
	}
	appendConfig(t, cfg, "\n[repos.again]\nurl = \"https://github.com/acme/app\"\nallowed_refs = [\"main\"]\nrelease_environments = [\"production\"]\n")
	if deferred, err := ta.Reload(); err != nil || len(deferred) != 0 {
		t.Fatalf("Reload: %v, %v", deferred, err)
	}
	if got := listed(t, ta.Agent); got.Name != "production" || !got.Ready {
		t.Errorf("the key that has no list of its own says %+v", got)
	}
}

// A list that isn't on disk is a promise this machine couldn't keep.
func TestReload_IsRefusedWhenTheListCannotBeWrittenDown(t *testing.T) {
	cfg := newConfigDir(t, configOptions{repoURL: "https://github.com/acme/app.git"})
	ta := newTestAgent(t, cfg, nil)
	ta.run(t)
	raw := besideTheAgent(t, cfg)
	exec := func(q string) {
		t.Helper()
		if _, err := raw.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER broken BEFORE INSERT ON release_environments BEGIN SELECT RAISE(ABORT, 'the disk is full'); END")
	appendConfig(t, cfg, "\n[repos.again]\nurl = \"https://github.com/acme/app\"\nallowed_refs = [\"main\"]\nrelease_environments = [\"production\"]\n")
	if _, err := ta.Reload(); err == nil || !strings.Contains(err.Error(), "is not applied") {
		t.Fatalf("Reload: %v", err)
	}
	if repos := healthRepos(ta.Agent); len(repos) != 1 {
		t.Errorf("the config that was refused is the one it goes by: %+v", repos)
	}
	if st, err := ReadReloadStatus(cfg.Paths.ReloadStatus); err != nil || !strings.Contains(st.Error, "the disk is full") {
		t.Errorf("the status says %+v, %v", st, err)
	}
	exec("DROP TRIGGER broken")
	if _, err := ta.Reload(); err != nil {
		t.Fatalf("Reload with the disk mended: %v", err)
	}
	if got := listed(t, ta.Agent); got.Name != "production" {
		t.Errorf("listed %+v", got)
	}
}

// A command that wrote the settings goes by this, and by nothing it only
// assumes: a refused reload says what the agent has, and one whose answer could
// not be written is told apart by asking again (A137).
func TestReloadStatus_SaysWhichReleaseSettingsTheAgentGoesBy(t *testing.T) {
	cfg := newConfigDir(t, configOptions{repoURL: "https://github.com/acme/app.git"})
	ta := newTestAgent(t, cfg, nil)
	ta.run(t)
	says := func() ReloadStatus {
		t.Helper()
		st, err := ReadReloadStatus(cfg.Paths.ReloadStatus)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	inFile := func() string {
		t.Helper()
		next, err := config.Load(config.Options{Dir: cfg.Paths.Dir})
		if err != nil {
			t.Fatal(err)
		}
		return next.ReleaseSettings()
	}
	before := inFile()
	if got := says().Release; got != before {
		t.Errorf("as it starts it says %q, want %q", got, before)
	}

	appendConfig(t, cfg, "\n[repos.again]\nurl = \"https://github.com/acme/app\"\nallowed_refs = [\"main\"]\nrelease_environments = [\"production\"]\n")
	after := inFile()
	// The answer can't be written where a folder is, and the reload applies.
	if err := os.Remove(cfg.Paths.ReloadStatus); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg.Paths.ReloadStatus, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ta.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg.Paths.ReloadStatus); err != nil {
		t.Fatal(err)
	}

	// Refused, it says that it has the new ones all the same.
	appendConfig(t, cfg, "\n[repos.broken]\nurl = 7\n")
	if _, err := ta.Reload(); err == nil {
		t.Fatal("a config that does not load was reloaded")
	}
	if st := says(); st.Error == "" || st.Release != after || after == before {
		t.Errorf("after a refused reload it says %+v, want %q", st, after)
	}
}

// begunRun is a run that this latem let begin, and that a crash left.
func begunRun(t *testing.T, db *store.DB, id string) {
	t.Helper()
	seedRun(t, db, id, protocol.StateQueued)
	if err := db.Claim(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for _, s := range []protocol.RunState{protocol.StatePreparing, protocol.StateRunning} {
		if err := db.Transition(t.Context(), id, s, protocol.Update{State: s, Runner: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Begin(t.Context(), id, "acme/app"); err != nil {
		t.Fatal(err)
	}
}

func openRuns(t *testing.T, db *store.DB) string {
	t.Helper()
	open, err := db.OpenCleanups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range open {
		ids = append(ids, c.RunID+" on "+c.Runner)
	}
	return strings.Join(ids, ", ")
}

// Its runner says nothing is left, so nothing is open.
func TestReconcile_ACrashedRunIsClearedUpAndClosed(t *testing.T) {
	cfg := lockedConfig(t)
	db := openStore(t, cfg)
	begunRun(t, db, "r_dead")
	ta := newTestAgent(t, cfg, nil)
	ta.exec.leak(t, "r_dead")
	ta.run(t)
	if got := openRuns(t, db); got != "" || !listed(t, ta.Agent).Ready {
		t.Errorf("open: %q, listed %+v", got, listed(t, ta.Agent))
	}
}

// The runner can't be asked at the start. The environment is not ready until
// it can, and becomes so by itself.
func TestReconcile_StaysOpenUntilTheRunnerAnswers(t *testing.T) {
	cfg := lockedConfig(t)
	db := openStore(t, cfg)
	begunRun(t, db, "r_dead")
	ta := newTestAgent(t, cfg, quickCleanups)
	ta.exec.leak(t, "r_dead")
	ta.exec.setReap(errBoom)
	ta.run(t)
	if got := listed(t, ta.Agent); got.Ready {
		t.Errorf("listed %+v while the runner can't say what is left", got)
	}
	if got := openRuns(t, db); !strings.Contains(got, "r_dead on test") || !strings.Contains(got, "runner:test on test") {
		t.Errorf("open: %q", got)
	}
	if r, err := db.Get(t.Context(), "r_dead"); err != nil || r.State != protocol.StateInterrupted {
		t.Errorf("the run is %s, %v", r.State, err)
	}
	ta.exec.setReap(nil)
	waitFor(t, "the runner's answer to close it", 10*time.Second, func() bool { return openRuns(t, db) == "" })
	if got := listed(t, ta.Agent); !got.Ready || len(ta.exec.resources(t)) != 0 {
		t.Errorf("listed %+v, with %v left", got, ta.exec.resources(t))
	}
}

// It never began, so it can have left nothing.
func TestReconcile_ARunThatNeverBeganOpensNothing(t *testing.T) {
	cfg := lockedConfig(t)
	db := openStore(t, cfg)
	seedRun(t, db, "r_early", protocol.StateQueued)
	if err := db.Claim(t.Context(), "r_early"); err != nil {
		t.Fatal(err)
	}
	ta := newTestAgent(t, cfg, nil)
	if err := ta.recordCrashedWith(db, "r_early"); err != nil {
		t.Fatal(err)
	}
	if got := openRuns(t, db); got != "" {
		t.Errorf("open: %q", got)
	}
}

// What it left is the repository's that it was started for, though its key is
// another's in the config that the agent starts with.
func TestReconcile_ACrashedRunIsItsOwnRepositorys(t *testing.T) {
	cfg := lockedConfig(t)
	db := openStore(t, cfg)
	begunRun(t, db, "r_dead")
	ta := newTestAgent(t, cfg, nil)
	ta.cfg.Repos["app"].URL = "https://github.com/acme/web.git"
	if err := ta.recordCrashedWith(db, "r_dead"); err != nil {
		t.Fatal(err)
	}
	if open, err := db.OpenCleanups(t.Context()); err != nil || len(open) != 1 || open[0].GitHub != "acme/app" {
		t.Errorf("open: %+v, %v", open, err)
	}
}

// recordCrashedWith is recordCrashed for one run of a database that no agent
// has opened.
func (ta *testAgent) recordCrashedWith(db *store.DB, id string) error {
	ta.db = db
	defer func() { ta.db = nil }()
	r, err := db.Get(ta.t.Context(), id)
	if err != nil {
		return err
	}
	return ta.recordCrashed(ta.t.Context(), r)
}

// A runner that is gone from the config answers for nothing. And a run that
// is live is not asked about, whatever its runner says.
func TestCloseAnswered_OnlyWhatAnAnswerCovers(t *testing.T) {
	cfg := lockedConfig(t)
	ta := newTestAgent(t, cfg, nil)
	ta.run(t)
	open := []store.OpenCleanup{
		{RunID: "r_here", Runner: "test"}, {RunID: "r_gone", Runner: "old-mac"},
		{RunID: "r_somewhere"}, {RunID: "r_live", Runner: "test"},
	}
	for _, c := range open {
		if err := ta.db.RecordCleanup(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	open = over(open, func(id string) bool { return id == "r_live" })
	if err := ta.closeAnswered(t.Context(), open, map[string]error{"test": errBoom}); err != nil {
		t.Fatal(err)
	}
	if got := openRuns(t, ta.db); strings.Count(got, " on ") != 4 {
		t.Errorf("without an answer, open: %q", got)
	}
	if err := ta.closeAnswered(t.Context(), open, nil); err != nil {
		t.Fatal(err)
	}
	if got := openRuns(t, ta.db); got != "r_gone on old-mac, r_live on test" {
		t.Errorf("open: %q", got)
	}
}

func TestAgent_DoesNotStartWithoutItsListOnDisk(t *testing.T) {
	cfg := lockedConfig(t)
	db := openStore(t, cfg)
	raw := besideTheAgent(t, cfg)
	_ = db
	if _, err := raw.ExecContext(t.Context(), "CREATE TRIGGER broken BEFORE INSERT ON release_environments BEGIN SELECT RAISE(ABORT, 'the disk is full'); END"); err != nil {
		t.Fatal(err)
	}
	ta := newTestAgent(t, cfg, nil)
	if err := ta.Run(t.Context()); err == nil || !strings.Contains(fmt.Sprint(err), "the environments that need a release") {
		t.Errorf("Run: %v", err)
	}
}
