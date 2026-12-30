package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

var (
	listedAt = time.Date(2026, 12, 30, 9, 0, 0, 120_000_000, time.FixedZone("", 3600))
	prod     = ReleaseEnvironment{GitHub: "acme/app", Environment: "production"}
)

// listed is the sync of a config with acme/app under two keys, and prod in it.
func listed(at time.Time) ReleaseEnvironments {
	return ReleaseEnvironments{
		Wanted: []ReleaseEnvironment{prod},
		GitHub: map[string]string{"app": "acme/app", "app2": "acme/app", "web": "acme/web"},
		Now:    at,
	}
}

func syncList(t *testing.T, d *DB, e ReleaseEnvironments) {
	t.Helper()
	if err := d.SyncReleaseEnvironments(t.Context(), e); err != nil {
		t.Fatal(err)
	}
}

// only is the one environment that the table has.
func only(t *testing.T, d *DB) ReleaseEnvironmentState {
	t.Helper()
	all, err := d.ReleaseEnvironments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("listed: %+v, want one", all)
	}
	return all[0]
}

// goingRunOf is a run of repo that this latem has claimed and let begin.
func goingRunOf(t *testing.T, d *DB, id, repo string) {
	t.Helper()
	preparedRunOf(t, d, id, repo)
	mustMove(t, d, id, protocol.StateRunning)
	if err := d.Begin(t.Context(), id, listed(listedAt).GitHub[repo]); err != nil {
		t.Fatal(err)
	}
}

func preparedRunOf(t *testing.T, d *DB, id, repo string) {
	t.Helper()
	r := testRun(id, protocol.StateQueued)
	r.Repo = repo
	mustCreate(t, d, r)
	if err := d.Claim(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	mustMove(t, d, id, protocol.StatePreparing)
}

func mustMove(t *testing.T, d *DB, id string, states ...protocol.RunState) {
	t.Helper()
	for _, s := range states {
		if err := d.Transition(t.Context(), id, s, protocol.Update{State: s}); err != nil {
			t.Fatal(err)
		}
	}
}

// asOlderLatem is a run that a latem without the column has taken: it writes
// the states and leaves began as it finds it.
func asOlderLatem(t *testing.T, d *DB, id, repo string, state protocol.RunState) {
	t.Helper()
	r := testRun(id, protocol.StateQueued)
	r.Repo = repo
	mustCreate(t, d, r)
	if _, err := d.db.ExecContext(t.Context(), `UPDATE runs SET state = ? WHERE id = ?`, string(state), id); err != nil {
		t.Fatal(err)
	}
}

func TestSync_AnEnvironmentKeepsItsSinceWhileItIsListed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	d := newTestDBAt(t, path)
	syncList(t, d, listed(listedAt))
	const want = "2026-12-30T08:00:00.12Z"
	if got := only(t, d); got.Since != want || !got.Ready || got.ReleaseEnvironment != prod {
		t.Fatalf("as it is listed: %+v", got)
	}
	_ = d.Close()

	d = newTestDBAt(t, path)
	syncList(t, d, listed(listedAt.Add(time.Hour)))
	if got := only(t, d); got.Since != want {
		t.Errorf("after a restart: since %s, want %s", got.Since, want)
	}

	off := listed(listedAt.Add(2 * time.Hour))
	off.Wanted = nil
	syncList(t, d, off)
	if all, err := d.ReleaseEnvironments(t.Context()); err != nil || len(all) != 0 {
		t.Errorf("off the list: %+v, %v", all, err)
	}
	syncList(t, d, listed(listedAt.Add(3*time.Hour)))
	if got := only(t, d); got.Since != "2026-12-30T11:00:00.12Z" {
		t.Errorf("listed again: since %s", got.Since)
	}
}

func TestSync_IsReadyOnceEveryRunFromBeforeIsOver(t *testing.T) {
	d := newTestDB(t)
	goingRunOf(t, d, "one", "app")
	goingRunOf(t, d, "two", "app2")    // the same repository, under another key
	goingRunOf(t, d, "gone", "gone")   // a key that the config no longer has
	goingRunOf(t, d, "web1", "web")    // another repository
	preparedRunOf(t, d, "late", "app") // the list stops this one
	syncList(t, d, listed(listedAt))
	for _, id := range []string{"one", "two", "gone"} {
		if only(t, d).Ready {
			t.Fatalf("ready before %s is over", id)
		}
		mustMove(t, d, id, protocol.StateCollecting, protocol.StateSucceeded)
	}
	if !only(t, d).Ready {
		t.Error("not ready with every run from before over")
	}
	// One that began under the list has its release.
	mustMove(t, d, "late", protocol.StateRunning)
	if err := d.Begin(t.Context(), "late", "acme/app"); err != nil {
		t.Fatal(err)
	}
	syncList(t, d, listed(listedAt.Add(time.Hour)))
	if got := only(t, d); !got.Ready || got.Since != "2026-12-30T08:00:00.12Z" {
		t.Errorf("a released run going, after a reload: %+v", got)
	}
}

func TestSync_WaitsForWhatAnEarlierRunMayHaveLeft(t *testing.T) {
	d := newTestDB(t)
	goingRunOf(t, d, "one", "app")
	goingRunOf(t, d, "web1", "web")
	syncList(t, d, listed(listedAt))
	for _, c := range []OpenCleanup{
		{RunID: "one", Repo: "app", GitHub: "Acme/App", Runner: "mac", What: "a step did not end", At: listedAt},
		{RunID: "web1", Repo: "web", GitHub: "acme/web", Runner: "mac", At: listedAt},
	} {
		if err := d.RecordCleanup(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := d.CloseCleanups(t.Context(), []string{"one"}); err != nil || n != 0 {
		t.Errorf("closed the clean-up of a run still going: %d, %v", n, err)
	}
	mustMove(t, d, "one", protocol.StateCollecting, protocol.StateFailed)
	if only(t, d).Ready {
		t.Error("ready with the run over and its clean-up open")
	}
	if n, err := d.CloseCleanups(t.Context(), []string{"one", "none"}); err != nil || n != 1 {
		t.Errorf("closed %d, %v; want one", n, err)
	}
	if !only(t, d).Ready {
		t.Error("not ready with the clean-up closed")
	}
	open, err := d.OpenCleanups(t.Context())
	if err != nil || len(open) != 1 || open[0].RunID != "web1" || open[0].Runner != "mac" || !open[0].At.Equal(listedAt) {
		t.Errorf("still open: %+v, %v", open, err)
	}
}

// What a runner could not say about an earlier agent's runs may be anyone's.
func TestSync_ARunnerThatIsOpenHoldsEveryRepository(t *testing.T) {
	d := newTestDB(t)
	if err := d.RecordCleanup(t.Context(), OpenCleanup{RunID: RunnerCleanup("mac"), Runner: "mac", At: listedAt}); err != nil {
		t.Fatal(err)
	}
	syncList(t, d, listed(listedAt))
	if only(t, d).Ready {
		t.Error("ready with a runner open")
	}
	if n, err := d.CloseCleanups(t.Context(), []string{RunnerCleanup("mac")}); err != nil || n != 1 {
		t.Fatalf("closed %d, %v", n, err)
	}
	if !only(t, d).Ready {
		t.Error("not ready with the runner closed")
	}
}

// The key was given its name while the agent was off, so nobody could say that
// it changed: the clean-up still says which name its run went by.
func TestSync_WaitsForWhatAKeyLeftUnderItsOldName(t *testing.T) {
	d := newTestDB(t)
	syncList(t, d, listed(listedAt))
	if err := d.RecordCleanup(t.Context(), OpenCleanup{RunID: "one", Repo: "app", GitHub: "acme/old-name", At: listedAt}); err != nil {
		t.Fatal(err)
	}
	syncList(t, d, listed(listedAt.Add(time.Hour)))
	if got := only(t, d); got.Ready || got.Since != "2026-12-30T08:00:00.12Z" {
		t.Errorf("%+v, want it listed since before and not ready", got)
	}
}

func TestSync_AKeyThatGetsTheNameHoldsItToo(t *testing.T) {
	d := newTestDB(t)
	goingRunOf(t, d, "one", "web")
	syncList(t, d, listed(listedAt))
	if !only(t, d).Ready {
		t.Fatal("held by another repository's run")
	}
	e := listed(listedAt.Add(time.Hour))
	e.GitHub["web"] = "acme/app"
	syncList(t, d, e)
	if got := only(t, d); got.Ready || got.Since != "2026-12-30T08:00:00.12Z" {
		t.Errorf("a run going under a key that is now this repository: %+v", got)
	}
}

func TestSync_StartsAgainAfterAnOlderLatem(t *testing.T) {
	d := newTestDB(t)
	syncList(t, d, listed(listedAt))
	goingRunOf(t, d, "web1", "web")
	syncList(t, d, listed(listedAt.Add(time.Hour)))
	if got := only(t, d); got.Since != "2026-12-30T08:00:00.12Z" || !got.Ready {
		t.Errorf("after another repository's run by this latem: %+v", got)
	}

	asOlderLatem(t, d, "one", "app2", protocol.StateRunning)
	syncList(t, d, listed(listedAt.Add(2*time.Hour)))
	got := only(t, d)
	if got.Since != "2026-12-30T10:00:00.12Z" || got.Ready {
		t.Errorf("after the repository's run: %+v", got)
	}
	// Counted once.
	syncList(t, d, listed(listedAt.Add(3*time.Hour)))
	if again := only(t, d); again.Since != got.Since || again.Ready {
		t.Errorf("at the next reload: %+v", again)
	}

	asOlderLatem(t, d, "two", "gone", protocol.StateFailed)
	syncList(t, d, listed(listedAt.Add(4*time.Hour)))
	if got := only(t, d); got.Since != "2026-12-30T12:00:00.12Z" {
		t.Errorf("after a run of nobody knows which repository: %+v", got)
	}

	// The key may have been another repository's then.
	asOlderLatem(t, d, "three", "web", protocol.StateRunning)
	syncList(t, d, listed(listedAt.Add(5*time.Hour)))
	if got := only(t, d); got.Since != "2026-12-30T13:00:00.12Z" || got.Ready {
		t.Errorf("after a run under a key that is another repository's now: %+v", got)
	}
}

// A run is the repository's that it was started for, whatever the config says
// of its key now.
func TestSync_WaitsForARunWhoseKeyIsAnotherRepositorysNow(t *testing.T) {
	d := newTestDB(t)
	goingRunOf(t, d, "one", "app")
	if r, err := d.Get(t.Context(), "one"); err != nil || r.GitHub != "acme/app" {
		t.Fatalf("it was started for %q (%v)", r.GitHub, err)
	}
	e := listed(listedAt)
	e.GitHub["app"] = "acme/web"
	syncList(t, d, e)
	if only(t, d).Ready {
		t.Error("ready while a run of the repository goes on")
	}
	mustMove(t, d, "one", protocol.StateCollecting, protocol.StateSucceeded)
	if !only(t, d).Ready {
		t.Error("not ready with that run over")
	}
}

func TestWaitingReleases_AreAllOfThem(t *testing.T) {
	d := newTestDB(t)
	old := testRun("released", protocol.StateQueued)
	old.CreatedAt = listedAt
	old.Workflow = &WorkflowRun{Workflow: ".github/workflows/deploy.yml", Release: &protocol.Release{Intent: "signed"}}
	mustCreate(t, d, old)
	for i := range DefaultListLimit + 1 {
		r := testRun(fmt.Sprintf("newer-%d", i), protocol.StateQueued)
		r.CreatedAt = listedAt.Add(time.Minute)
		mustCreate(t, d, r)
	}
	if got, err := d.WaitingReleases(t.Context()); err != nil || len(got) != 1 || got[0].ID != "released" {
		t.Errorf("%d runs, %v; want the one with a release", len(got), err)
	}
	mustMove(t, d, "released", protocol.StateCancelled)
	if got, err := d.WaitingReleases(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("once it is over: %d runs, %v", len(got), err)
	}
}

func TestFacts_FalseIsProofAndUnknownIsNeither(t *testing.T) {
	d := newTestDB(t)
	facts := func(id string) string {
		t.Helper()
		f, err := d.Facts(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		say := func(b *bool) string {
			switch {
			case b == nil:
				return "unknown"
			case *b:
				return "yes"
			}
			return "no"
		}
		return "used " + say(f.ReleaseUsed) + ", began " + say(f.Began)
	}
	want := func(id, want string) {
		t.Helper()
		if got := facts(id); got != want {
			t.Errorf("%s: %s; want %s", id, got, want)
		}
	}

	mustCreate(t, d, testRun("refused", protocol.StateRejected))
	want("refused", "used no, began no")

	mustCreate(t, d, testRun("waited", protocol.StateQueued))
	want("waited", "used unknown, began unknown")
	mustMove(t, d, "waited", protocol.StateCancelled)
	want("waited", "used no, began no")

	stale := testRun("swept", protocol.StateQueued)
	stale.ExpiresAt = &listedAt
	mustCreate(t, d, stale)
	if _, err := d.SweepExpired(t.Context(), listedAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	want("swept", "used no, began no")

	preparedRunOf(t, d, "one", "app")
	if err := d.Begin(t.Context(), "one", "acme/app"); err == nil {
		t.Error("a run began before it was running")
	}
	mustMove(t, d, "one", protocol.StateQueued)
	want("one", "used unknown, began unknown") // whichever latem claims it next
	if _, err := d.db.ExecContext(t.Context(), `INSERT INTO queue VALUES ('one', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ClaimNext(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	mustMove(t, d, "one", protocol.StatePreparing)
	if err := d.SpendRelease(t.Context(), spentBy("one")); err != nil {
		t.Fatal(err)
	}
	want("one", "used yes, began no")
	mustMove(t, d, "one", protocol.StateRunning)
	want("one", "used yes, began no")
	if err := d.Begin(t.Context(), "one", "acme/app"); err != nil {
		t.Fatal(err)
	}
	mustMove(t, d, "one", protocol.StateInterrupted)
	want("one", "used yes, began yes")

	asOlderLatem(t, d, "old", "app", protocol.StateSucceeded)
	want("old", "used unknown, began unknown")
	syncList(t, d, listed(listedAt))
	want("old", "used unknown, began unknown")
}

func TestTransitionFrom_OnlyWhileTheRunIsThere(t *testing.T) {
	d := newTestDB(t)
	mustCreate(t, d, testRun("one", protocol.StateQueued))
	refuse := protocol.Update{State: protocol.StateRejected, ErrorCode: protocol.ErrRelease}
	if ok, err := d.TransitionFrom(t.Context(), "one", protocol.StateAwaitingApproval, protocol.StateRejected, refuse); ok || err != nil {
		t.Errorf("from a state it is not in: %v, %v", ok, err)
	}
	if ok, err := d.TransitionFrom(t.Context(), "one", protocol.StateQueued, protocol.StateRejected, refuse); !ok || err != nil {
		t.Errorf("from the state it is in: %v, %v", ok, err)
	}
	if r, err := d.Get(t.Context(), "one"); err != nil || r.State != protocol.StateRejected || r.ErrorCode != protocol.ErrRelease || r.Began == nil || *r.Began {
		t.Errorf("%+v, %v", r, err)
	}
}

func TestSync_FindsUncountedRunsByTheirIndex(t *testing.T) {
	d := newTestDB(t)
	rows, err := d.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+uncountedSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var a, b, c int
		var s string
		if err := rows.Scan(&a, &b, &c, &s); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, s)
	}
	if !slices.ContainsFunc(plan, func(s string) bool { return strings.Contains(s, "runs_began_unknown_idx") }) {
		t.Errorf("a reload walks every run there ever was: %q", plan)
	}
}
