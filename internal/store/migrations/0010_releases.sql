-- 0010_releases: the owner's releases that this machine has used
-- (amendment A129).
--
-- One row for each release, by the id that its owner signed, written before
-- the job it is for reads its first secret. The key is what makes a release
-- good for one run: a second one finds the row and is refused. The rest is for
-- a person asking what was deployed. No row is ever removed, and nothing here
-- does it.
CREATE TABLE releases (
  approval_id TEXT PRIMARY KEY,
  run_id      TEXT NOT NULL,
  repo        TEXT NOT NULL,
  sha         TEXT NOT NULL,
  environment TEXT NOT NULL,
  spent_at    INTEGER NOT NULL
);
