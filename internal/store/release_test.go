package store

import (
	"errors"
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
