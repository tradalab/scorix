-- +goose Up
-- An identity event waiting for one durable sink (Hooks.Durable). A row is written in the call
-- path that made the event and deleted once delivered. delivery_id is stable across retries, so a
-- receiver can drop repeats. A replica claims a row by setting lease_until; next_at, lease_until
-- and created are unix micros. dead = 1 is a row given up after its last attempt, kept with
-- last_error for an operator and never claimed again.
CREATE TABLE scorix_outbox (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  delivery_id TEXT NOT NULL,
  sink TEXT NOT NULL,
  event TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  next_at INTEGER NOT NULL,
  lease_until INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  dead SMALLINT NOT NULL DEFAULT 0,
  created INTEGER NOT NULL
);
CREATE INDEX scorix_outbox_due ON scorix_outbox (next_at) WHERE dead = 0;

-- +goose Down
DROP TABLE scorix_outbox;
