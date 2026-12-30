package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrReleaseSpent is a release that another run has used already (A129).
var ErrReleaseSpent = errors.New("store: the release is spent")

// SpentRelease is one release as the run that used it leaves it.
type SpentRelease struct {
	// ApprovalID is the owner's, from what they signed.
	ApprovalID  string
	RunID       string
	Repo        string
	SHA         string
	Environment string
	At          time.Time
}

// SpendRelease uses up a release for one run. It is one transaction, and the
// row is on disk when it returns, so of two runs with one release exactly one
// goes on, also when the agent or the machine dies in between.
//
// The same run may ask again: it went back to the queue for its concurrency
// group, and runs once all the same. No run id is ever used twice, since no
// row of runs is removed.
func (d *DB) SpendRelease(ctx context.Context, r SpentRelease) error {
	if r.ApprovalID == "" || r.RunID == "" {
		return errors.New("store: SpendRelease: a release needs its id and its run's")
	}
	return d.durableTx(ctx, func(t *sql.Tx) error {
		var by string
		err := t.QueryRowContext(ctx, `SELECT run_id FROM releases WHERE approval_id = ?`, r.ApprovalID).Scan(&by)
		switch {
		case err == nil && by == r.RunID:
			// Written again below, so that this commit syncs it too: the
			// process may have died between the first one's write and its sync.
		case err == nil:
			return fmt.Errorf("%w: run %s used it", ErrReleaseSpent, by)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("store: SpendRelease: %w", err)
		}
		if _, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO releases
			(approval_id, run_id, repo, sha, environment, spent_at) VALUES (?,?,?,?,?,?)`,
			r.ApprovalID, r.RunID, r.Repo, r.SHA, r.Environment, toUnix(r.At)); err != nil {
			return fmt.Errorf("store: SpendRelease: %w", err)
		}
		return nil
	})
}
