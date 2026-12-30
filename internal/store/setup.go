package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// SetupJob is the job name of a setup's row, which has no job of its own.
const SetupJob = "setup"

// SetupRun is what a run made by a `setup` command carries (A124). Such a run
// has no repository, no ref and no commit.
type SetupRun struct {
	// Tools are the names asked for, as they were asked.
	Tools []string `json:"tools"`
	// Repo is the repository the control plane says they are for. Display
	// only: nothing looks it up.
	Repo string `json:"repo,omitempty"`
	// Results are what came of each, once the run has ended.
	Results []protocol.ToolResult `json:"results,omitempty"`
}

// redactJSON encodes v for a JSON column through the redactor (INV-4), and
// refuses an encoding the scrub broke rather than store it undecodable.
func (d *DB) redactJSON(what string, v any) (sql.NullString, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("encoding %s: %w", what, err)
	}
	out := d.red.Redact(string(b))
	if !json.Valid([]byte(out)) {
		return sql.NullString{}, errors.New("a secret this machine holds is in the run's data, " +
			"and scrubbing it left the data unreadable")
	}
	return sql.NullString{String: out, Valid: true}, nil
}

// RecordInstall writes down that an install nobody at the machine asked for
// is starting, for the limit on them (A124). Rows older than a week are
// dropped: nothing counts back that far.
func (d *DB) RecordInstall(ctx context.Context, runID, tool string, at time.Time) error {
	return d.tx(ctx, func(t *sql.Tx) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM installs WHERE started_at < ?`,
			toUnix(at.Add(-7*24*time.Hour))); err != nil {
			return fmt.Errorf("store: RecordInstall: %w", err)
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO installs (run_id, tool, started_at) VALUES (?,?,?)`,
			runID, tool, toUnix(at)); err != nil {
			return fmt.Errorf("store: RecordInstall %s: %w", tool, err)
		}
		return nil
	})
}

// InstallsSince are when the installs started after since did, oldest first.
func (d *DB) InstallsSince(ctx context.Context, since time.Time) ([]time.Time, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT started_at FROM installs WHERE started_at > ? ORDER BY started_at`, toUnix(since))
	if err != nil {
		return nil, fmt.Errorf("store: InstallsSince: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []time.Time
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return nil, fmt.Errorf("store: InstallsSince: %w", err)
		}
		out = append(out, fromUnix(at))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: InstallsSince: %w", err)
	}
	return out, nil
}

// InstallFailure is when a tool could last not be installed, and in which run.
type InstallFailure struct {
	RunID string
	At    time.Time
}

// RecordInstallFailure writes down that tool, a name of internal/tools' list,
// could not be installed, for the jobs that need it next (A128).
func (d *DB) RecordInstallFailure(ctx context.Context, runID, tool string, at time.Time) error {
	if _, err := d.db.ExecContext(ctx, `INSERT INTO install_failures (tool, run_id, failed_at) VALUES (?,?,?)
		ON CONFLICT(tool) DO UPDATE SET run_id = excluded.run_id, failed_at = excluded.failed_at`,
		tool, runID, toUnix(at)); err != nil {
		return fmt.Errorf("store: RecordInstallFailure %s: %w", tool, err)
	}
	return nil
}

// ClearInstallFailure forgets that tool failed: it is here now.
func (d *DB) ClearInstallFailure(ctx context.Context, tool string) error {
	if _, err := d.db.ExecContext(ctx, `DELETE FROM install_failures WHERE tool = ?`, tool); err != nil {
		return fmt.Errorf("store: ClearInstallFailure %s: %w", tool, err)
	}
	return nil
}

// InstallFailed is tool's last failure, and false when it has none.
func (d *DB) InstallFailed(ctx context.Context, tool string) (InstallFailure, bool, error) {
	var (
		f  InstallFailure
		at int64
	)
	err := d.db.QueryRowContext(ctx, `SELECT run_id, failed_at FROM install_failures WHERE tool = ?`, tool).Scan(&f.RunID, &at)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return InstallFailure{}, false, nil
	case err != nil:
		return InstallFailure{}, false, fmt.Errorf("store: InstallFailed %s: %w", tool, err)
	}
	f.At = fromUnix(at)
	return f, true, nil
}
