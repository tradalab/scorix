-- +goose Up
-- An unfinished sign-in step (OIDC redirect, password or second-factor step, TOTP enrolment,
-- passkey ceremony, magic link) every replica can finish. value is sealed when a key is set.
CREATE TABLE scorix_pending (
  kind TEXT NOT NULL,
  id TEXT NOT NULL,
  ip TEXT NOT NULL DEFAULT '',
  value TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (kind, id)
);
CREATE INDEX scorix_pending_expires ON scorix_pending (kind, expires_at);
CREATE INDEX scorix_pending_ip ON scorix_pending (kind, ip, expires_at);

-- +goose Down
DROP TABLE scorix_pending;
