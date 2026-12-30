-- 0008_setup: tools a control plane asked for by name (amendment A124).
--
-- setup_json holds what a setup run carries instead of a repository and a
-- job: the names asked for, the repository they were said to be for, and, once
-- the run has ended, what came of each. It is NULL on every other run. One
-- column of JSON, like workflow_json, because it is only read back whole.
--
-- installs has one row for each install started that nobody at the machine
-- asked for, so that the limit on them counts across a restart. A name that
-- was here already starts none.
ALTER TABLE runs ADD COLUMN setup_json TEXT;

CREATE TABLE installs (
  run_id     TEXT NOT NULL,
  tool       TEXT NOT NULL,
  started_at INTEGER NOT NULL
);
CREATE INDEX installs_started_idx ON installs(started_at);
