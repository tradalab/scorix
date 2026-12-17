-- +goose Up
-- When each background job last started, in unix micros, so that replicas sharing the database
-- run a daily job once a day between them: a replica claims a run with a conditional UPDATE on
-- last_run, and the one whose UPDATE changed the row runs it.
CREATE TABLE scorix_job_run (
  name TEXT PRIMARY KEY,
  last_run INTEGER NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE scorix_job_run;
