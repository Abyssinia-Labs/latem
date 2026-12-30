-- 0009_install_failures: tools that a job's own install could not bring here
-- (amendment A128).
--
-- One row for each tool by the name it was asked for, with when it last
-- failed and in which run. A later job that needs the tool goes by it and
-- does not try again for a day. An install of the same name that ends well,
-- whoever asked for it, removes the row.
CREATE TABLE install_failures (
  tool      TEXT PRIMARY KEY,
  run_id    TEXT NOT NULL,
  failed_at INTEGER NOT NULL
);
