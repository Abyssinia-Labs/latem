-- 0011_release_environments: which environments need a release on this
-- machine, and what a run of one can prove (amendment A132).
--
-- began is whether a run's first step was let through: 0 is proof that nothing
-- of it ran, 1 that something may have. It is on disk before that step. NULL is
-- a run that waits, or that a latem from before this file ran; -1 is one of
-- those once it has been counted, so that it counts once.
ALTER TABLE runs ADD COLUMN began INTEGER;

-- github is the repository that a run was started for, by its GitHub name in
-- lower case, written with began = 1: the config may give the run's key to
-- another repository while it goes. Empty is not known, which is any: a run
-- that a latem from before this file ran, or one whose key had no such name.
ALTER TABLE runs ADD COLUMN github TEXT NOT NULL DEFAULT '';

CREATE INDEX runs_began_unknown_idx ON runs(repo) WHERE began IS NULL;
CREATE INDEX releases_run_idx ON releases(run_id);

-- One row for each environment that needs a release, by its repository's
-- GitHub name in lower case and its own folded name. since is the text that
-- goes to the control plane, which compares it as text.
CREATE TABLE release_environments (
  github      TEXT NOT NULL,
  environment TEXT NOT NULL,
  since       TEXT NOT NULL,
  PRIMARY KEY (github, environment)
);

-- The runs from before an environment was listed, which the listing itself did
-- not stop. The environment is ready once each is over and leaves nothing.
CREATE TABLE release_waits (
  github      TEXT NOT NULL,
  environment TEXT NOT NULL,
  run_id      TEXT NOT NULL,
  PRIMARY KEY (github, environment, run_id)
);

-- What a run may have left running, until its runner says that nothing is
-- left or a person does. An empty github is any repository's, an empty runner
-- one that nothing recorded.
CREATE TABLE open_cleanups (
  run_id TEXT PRIMARY KEY,
  repo   TEXT NOT NULL,
  github TEXT NOT NULL,
  runner TEXT NOT NULL,
  what   TEXT NOT NULL,
  at     INTEGER NOT NULL
);
