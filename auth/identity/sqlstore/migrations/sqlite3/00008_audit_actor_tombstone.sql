-- +goose Up
-- actor_login and actor_name are the actor's login and name when the record was written, so a
-- record still names its actor after that user is renamed or deleted.
ALTER TABLE scorix_audit ADD COLUMN actor_login TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_audit ADD COLUMN actor_name TEXT NOT NULL DEFAULT '';
CREATE INDEX scorix_audit_actor_login ON scorix_audit (actor_login, at);

-- A deleted user's sign-in source links become tombstones: a sign-in through one of them never
-- makes a new account until an administrator lifts it. deleted is unix micros.
CREATE TABLE scorix_user_tombstone (
  source TEXT NOT NULL,
  subject TEXT NOT NULL,
  user_id TEXT NOT NULL DEFAULT '',
  login TEXT NOT NULL DEFAULT '',
  deleted INTEGER NOT NULL,
  PRIMARY KEY (source, subject)
);

-- +goose Down
DROP TABLE scorix_user_tombstone;
DROP INDEX scorix_audit_actor_login;
ALTER TABLE scorix_audit DROP COLUMN actor_name;
ALTER TABLE scorix_audit DROP COLUMN actor_login;
