package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// What runs.began holds besides NULL and 1, which 0011's comment explains.
const (
	beganNo      = 0
	beganCounted = -1
)

// claimBegan is the assignment of every claim: from here on NULL can only mean
// that an older latem has the run. It never takes back that a run began.
const claimBegan = "began = CASE WHEN began = 1 THEN 1 ELSE 0 END"

func beganOf(n sql.NullInt64) *bool {
	if !n.Valid || n.Int64 == beganCounted {
		return nil
	}
	return new(n.Int64 != beganNo)
}

// Begin records that a run's first step may start (A132). The row is on disk
// when it returns, so a run whose row says otherwise ran nothing, also after a
// power cut. It is refused for a run that isn't running.
func (d *DB) Begin(ctx context.Context, runID string) error {
	return d.durableTx(ctx, func(t *sql.Tx) error {
		res, err := t.ExecContext(ctx, `UPDATE runs SET began = 1 WHERE id = ? AND state = ?`,
			runID, string(protocol.StateRunning))
		if err != nil {
			return fmt.Errorf("store: Begin %s: %w", runID, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("store: Begin %s: %w", runID, err)
		} else if n != 1 {
			return fmt.Errorf("store: Begin %s: it is not running", runID)
		}
		return nil
	})
}

// RunFacts are the two things a run's last report proves about its release
// (A132). Both are nil for a run that an older latem had.
type RunFacts struct {
	ReleaseUsed *bool
	Began       *bool
}

// Facts reads a run's facts, or returns [ErrNotFound].
func (d *DB) Facts(ctx context.Context, runID string) (RunFacts, error) {
	var (
		began sql.NullInt64
		used  bool
	)
	err := d.db.QueryRowContext(ctx, `
		SELECT began, EXISTS (SELECT 1 FROM releases WHERE run_id = runs.id)
		  FROM runs WHERE id = ?`, runID).Scan(&began, &used)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunFacts{}, fmt.Errorf("%w: run %s", ErrNotFound, runID)
		}
		return RunFacts{}, fmt.Errorf("store: Facts %s: %w", runID, err)
	}
	f := RunFacts{Began: beganOf(began)}
	if f.Began != nil {
		f.ReleaseUsed = &used
	}
	return f, nil
}

// ReleaseEnvironment is one environment of a repository, by its GitHub name in
// lower case and the environment's folded name.
type ReleaseEnvironment struct{ GitHub, Environment string }

// ReleaseEnvironmentState is one that needs a release, as the agent answers
// for it: since when, as the control plane compares it, and whether every run
// from before that is accounted for.
type ReleaseEnvironmentState struct {
	ReleaseEnvironment
	Since string
	Ready bool
}

// ReleaseEnvironments is what [DB.SyncReleaseEnvironments] goes by.
type ReleaseEnvironments struct {
	// Wanted are the ones that the config lists.
	Wanted []ReleaseEnvironment
	// GitHub is each config key's repository, in lower case. A key without a
	// GitHub name is not in it.
	GitHub map[string]string
	// Renamed are the keys whose GitHub name is another than the config before
	// said. A run of one, going since before, was checked for the old name.
	Renamed []string
	Now     time.Time
}

// SyncReleaseEnvironments makes the table say what the config lists, before
// the agent goes by that config. An environment that stays keeps its since. It
// gets a new one when it was off the list, and when a latem that does not know
// the list had one of the repository's runs.
func (d *DB) SyncReleaseEnvironments(ctx context.Context, e ReleaseEnvironments) error {
	since := e.Now.UTC().Format(time.RFC3339Nano)
	return d.durableTx(ctx, func(t *sql.Tx) error {
		fail := func(err error) error { return fmt.Errorf("store: SyncReleaseEnvironments: %w", err) }

		older, err := texts(ctx, t, `SELECT DISTINCT repo FROM runs
			WHERE began IS NULL AND repo != '' AND NOT (`+waitingPredicate+`)`)
		if err != nil {
			return fail(err)
		}
		moved := map[string]bool{}
		for _, repo := range older {
			// "" is every repository: the run's own is not known any more.
			moved[e.GitHub[repo]] = true
		}

		var kept []ReleaseEnvironment
		have, err := releaseEnvironments(ctx, t)
		if err != nil {
			return fail(err)
		}
		for _, h := range have {
			if slices.Contains(e.Wanted, h.ReleaseEnvironment) && !moved[""] && !moved[h.GitHub] {
				kept = append(kept, h.ReleaseEnvironment)
				continue
			}
			for _, q := range []string{
				`DELETE FROM release_environments WHERE github = ? AND environment = ?`,
				`DELETE FROM release_waits WHERE github = ? AND environment = ?`,
			} {
				if _, err := t.ExecContext(ctx, q, h.GitHub, h.Environment); err != nil {
					return fail(err)
				}
			}
		}

		going, err := goingRuns(ctx, t)
		if err != nil {
			return fail(err)
		}
		open, err := openCleanups(ctx, t)
		if err != nil {
			return fail(err)
		}
		for _, w := range e.Wanted {
			isNew := !slices.Contains(kept, w)
			if isNew {
				if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO release_environments
					(github, environment, since) VALUES (?,?,?)`, w.GitHub, w.Environment, since); err != nil {
					return fail(err)
				}
			}
			var waits []string
			for _, r := range going {
				github, known := e.GitHub[r.repo]
				if (isNew && !known) || (github == w.GitHub && (isNew || slices.Contains(e.Renamed, r.repo))) {
					waits = append(waits, r.id)
				}
			}
			for _, c := range open {
				// What it left is its repository's by the name it had then, and
				// by the one its key has now.
				renamed := e.GitHub[c.Repo] == w.GitHub && c.GitHub != w.GitHub
				if renamed || (isNew && (c.GitHub == "" || c.GitHub == w.GitHub)) {
					waits = append(waits, c.RunID)
				}
			}
			for _, id := range waits {
				if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO release_waits
					(github, environment, run_id) VALUES (?,?,?)`, w.GitHub, w.Environment, id); err != nil {
					return fail(err)
				}
			}
		}

		if _, err := t.ExecContext(ctx, `UPDATE runs SET began = ?
			WHERE began IS NULL AND NOT (`+waitingPredicate+`)`, beganCounted); err != nil {
			return fail(err)
		}
		return nil
	})
}

type goingRun struct{ id, repo string }

// goingRuns are the runs that may have something running and are not over.
func goingRuns(ctx context.Context, t *sql.Tx) ([]goingRun, error) {
	rows, err := t.QueryContext(ctx, `SELECT id, repo FROM runs
		WHERE `+nonTerminalPredicate+` AND NOT (`+waitingPredicate+`) AND repo != '' AND coalesce(began, 1) != 0`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []goingRun
	for rows.Next() {
		var r goingRun
		if err := rows.Scan(&r.id, &r.repo); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func texts(ctx context.Context, t *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := t.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ReleaseEnvironments are the environments that need a release, as the last
// sync left them, and whether each is ready now.
func (d *DB) ReleaseEnvironments(ctx context.Context) ([]ReleaseEnvironmentState, error) {
	out, err := releaseEnvironments(ctx, d.db)
	if err != nil {
		return nil, fmt.Errorf("store: ReleaseEnvironments: %w", err)
	}
	return out, nil
}

func releaseEnvironments(ctx context.Context, q querier) ([]ReleaseEnvironmentState, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT e.github, e.environment, e.since, NOT EXISTS (
		       SELECT 1 FROM release_waits w
		        WHERE w.github = e.github AND w.environment = e.environment
		          AND (EXISTS (SELECT 1 FROM open_cleanups c WHERE c.run_id = w.run_id)
		            OR EXISTS (SELECT 1 FROM runs r WHERE r.id = w.run_id AND r.`+nonTerminalPredicate+`)))
		  FROM release_environments e ORDER BY e.github, e.environment`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ReleaseEnvironmentState
	for rows.Next() {
		var s ReleaseEnvironmentState
		if err := rows.Scan(&s.GitHub, &s.Environment, &s.Since, &s.Ready); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RunnerCleanup is the id under which a runner itself is open: it could not
// say what an earlier agent's runs left, so whose it is isn't known.
func RunnerCleanup(runner string) string { return "runner:" + runner }

// OpenCleanup is a run that may have left something running (A132).
type OpenCleanup struct {
	// RunID is the run's, or [RunnerCleanup].
	RunID string
	// Repo is the config key, and GitHub its repository in lower case; empty
	// is any.
	Repo, GitHub string
	// Runner is where it ran; empty when nothing recorded it.
	Runner string
	// What is what went wrong, for a person.
	What string
	At   time.Time
}

// RecordCleanup writes down that a run's clean-up is open. The first word on a
// run stays.
func (d *DB) RecordCleanup(ctx context.Context, c OpenCleanup) error {
	return d.durableTx(ctx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO open_cleanups
			(run_id, repo, github, runner, what, at) VALUES (?,?,?,?,?,?)`,
			c.RunID, c.Repo, strings.ToLower(c.GitHub), c.Runner, d.red.Redact(c.What), toUnix(c.At)); err != nil {
			return fmt.Errorf("store: RecordCleanup %s: %w", c.RunID, err)
		}
		return nil
	})
}

// OpenCleanups are the clean-ups still open, oldest first.
func (d *DB) OpenCleanups(ctx context.Context) ([]OpenCleanup, error) {
	out, err := openCleanups(ctx, d.db)
	if err != nil {
		return nil, fmt.Errorf("store: OpenCleanups: %w", err)
	}
	return out, nil
}

func openCleanups(ctx context.Context, q querier) ([]OpenCleanup, error) {
	rows, err := q.QueryContext(ctx, `SELECT run_id, repo, github, runner, what, at
		FROM open_cleanups ORDER BY at, run_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OpenCleanup
	for rows.Next() {
		var (
			c  OpenCleanup
			at int64
		)
		if err := rows.Scan(&c.RunID, &c.Repo, &c.GitHub, &c.Runner, &c.What, &at); err != nil {
			return nil, err
		}
		c.At = fromUnix(at)
		out = append(out, c)
	}
	return out, rows.Err()
}

// CloseCleanups closes the named ones, and reports how many were open. One
// whose run is still going is left: it may yet leave more.
func (d *DB) CloseCleanups(ctx context.Context, runIDs []string) (int, error) {
	closed := 0
	err := d.tx(ctx, func(t *sql.Tx) error {
		closed = 0
		for _, id := range runIDs {
			res, err := t.ExecContext(ctx, `DELETE FROM open_cleanups WHERE run_id = ?
				AND NOT EXISTS (SELECT 1 FROM runs WHERE id = open_cleanups.run_id AND `+nonTerminalPredicate+`)`, id)
			if err != nil {
				return fmt.Errorf("store: CloseCleanups %s: %w", id, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("store: CloseCleanups %s: %w", id, err)
			}
			closed += int(n)
		}
		return nil
	})
	return closed, err
}

// querier is a transaction or the pool, for a read that both need.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}
