package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func spentBy(run string) SpentRelease {
	return SpentRelease{ApprovalID: "approval1", RunID: run, Repo: "app", SHA: "abc", Environment: "production", At: time.Unix(1_800_000_000, 0)}
}

func TestSpendRelease_IsGoodForOneRunAndThatRunMayAskAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	d := newTestDBAt(t, path)
	for range 2 {
		if err := d.SpendRelease(t.Context(), spentBy("run1")); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.SpendRelease(t.Context(), spentBy("run2")); !errors.Is(err, ErrReleaseSpent) {
		t.Errorf("a second run: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// The agent restarted.
	d = newTestDBAt(t, path)
	if err := d.SpendRelease(t.Context(), spentBy("run2")); !errors.Is(err, ErrReleaseSpent) {
		t.Errorf("after a restart: %v", err)
	}
	if err := d.SpendRelease(t.Context(), spentBy("run1")); err != nil {
		t.Errorf("the run that used it, after a restart: %v", err)
	}
	other := spentBy("run2")
	other.ApprovalID = "approval2"
	if err := d.SpendRelease(t.Context(), other); err != nil {
		t.Errorf("another release: %v", err)
	}
}

func TestSpendRelease_OfManyRunsAtOnceOneGoesOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	// Two connections of their own, as two processes on one file have.
	dbs := []*DB{newTestDBAt(t, path), newTestDBAt(t, path)}
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		ok int
	)
	for i := range 12 {
		wg.Go(func() {
			err := dbs[i%2].SpendRelease(t.Context(), spentBy("run"+strconv.Itoa(i)))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case !errors.Is(err, ErrReleaseSpent):
				t.Errorf("run%d: %v", i, err)
			}
		})
	}
	wg.Wait()
	if ok != 1 {
		t.Errorf("%d runs went on with one release", ok)
	}
}

func TestSpendRelease_NeedsToKnowWhatAndForWhom(t *testing.T) {
	d := newTestDB(t)
	for _, r := range []SpentRelease{{RunID: "run1"}, {ApprovalID: "approval1"}} {
		if err := d.SpendRelease(t.Context(), r); err == nil {
			t.Errorf("%+v was written", r)
		}
	}
}

// The row is on disk before the first secret is read, whoever has the database
// open meanwhile: a reader keeps a checkpoint from doing anything, and the
// commit doesn't wait for one.
func TestSpendRelease_IsOnDiskWhileSomebodyReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	d, reader := newTestDBAt(t, path), newTestDBAt(t, path)
	rtx, err := reader.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Rollback() }()
	var n int
	if err := rtx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM releases`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	if err := d.SpendRelease(t.Context(), spentBy("run1")); err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil || !bytes.Contains(wal, []byte("approval1")) {
		t.Errorf("the log holds no such release: %v", err)
	}
	// The same run again: written and synced once more, not taken on trust.
	if err := d.SpendRelease(t.Context(), spentBy("run1")); err != nil {
		t.Fatal(err)
	}
	if again, err := os.ReadFile(path + "-wal"); err != nil || len(again) <= len(wal) {
		t.Errorf("the second time wrote nothing, and so synced nothing: %v", err)
	}
	var busy, frames, moved int
	if err := d.db.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &frames, &moved); err != nil {
		t.Fatal(err)
	}
	if frames == 0 || moved == frames {
		t.Errorf("%d of %d frames moved, so the reader was in nobody's way and this shows nothing", moved, frames)
	}
}

// What makes the commit itself reach the disk, and that no other write pays.
func TestDurableTx_SyncsItsOwnCommitAndNoOther(t *testing.T) {
	d := newTestDB(t)
	settings := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	) (synchronous, fullfsync int) {
		t.Helper()
		if err := q.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Fatal(err)
		}
		if err := q.QueryRowContext(t.Context(), "PRAGMA fullfsync").Scan(&fullfsync); err != nil {
			t.Fatal(err)
		}
		return synchronous, fullfsync
	}
	d.db.SetMaxOpenConns(1) // so that the next write has the same connection
	if err := d.durableTx(t.Context(), func(tx *sql.Tx) error {
		if s, f := settings(tx); s != syncFull || f != 1 {
			t.Errorf("in it: synchronous %d, fullfsync %d", s, f)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if s, f := settings(d.db); s != syncNormal || f != 0 {
		t.Errorf("after it: synchronous %d, fullfsync %d", s, f)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ran := false
	if err := d.durableTx(ctx, func(*sql.Tx) error { ran = true; return nil }); err == nil || ran {
		t.Errorf("without its settings it went on: ran %v, %v", ran, err)
	}
}
