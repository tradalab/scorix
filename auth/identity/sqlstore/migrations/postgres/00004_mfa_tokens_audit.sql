-- +goose Up
-- secret is the TOTP key in base64, sealed with secrets when the store has a key; last_step is
-- the last accepted time step, so a code is never taken twice.
CREATE TABLE scorix_mfa (
  user_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  secret TEXT NOT NULL,
  last_step BIGINT NOT NULL DEFAULT 0,
  label TEXT NOT NULL DEFAULT '',
  created BIGINT NOT NULL,
  PRIMARY KEY (user_id, kind)
);

-- hash is the SHA-256 of one recovery code, used is 0 until it is spent.
CREATE TABLE scorix_recovery (
  user_id TEXT NOT NULL,
  hash BYTEA NOT NULL,
  used BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, hash)
);

-- hash is the SHA-256 of the access token; abilities is a JSON array; expires 0 never expires.
CREATE TABLE scorix_token (
  hash BYTEA PRIMARY KEY,
  user_id TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  abilities TEXT NOT NULL,
  expires BIGINT NOT NULL DEFAULT 0,
  last_used BIGINT NOT NULL DEFAULT 0,
  created BIGINT NOT NULL
);
CREATE INDEX scorix_token_user ON scorix_token (user_id, created);

-- One audited call; at in unix micros, act a JSON array of "kind:id", request JSON after redact.Log.
-- Lists run newest first by (at, id), so every index ends in at; ids compare byte for byte
-- (COLLATE "C") so pages come in the same order as on SQLite.
CREATE TABLE scorix_audit (
  id TEXT COLLATE "C" PRIMARY KEY,
  at BIGINT NOT NULL,
  actor_kind TEXT NOT NULL DEFAULT '',
  actor_id TEXT NOT NULL DEFAULT '',
  act TEXT NOT NULL DEFAULT '[]',
  via TEXT NOT NULL DEFAULT '',
  procedure TEXT NOT NULL DEFAULT '',
  resource_type TEXT NOT NULL DEFAULT '',
  resource_id TEXT NOT NULL DEFAULT '',
  decision TEXT NOT NULL DEFAULT '',
  engine TEXT NOT NULL DEFAULT '',
  mode TEXT NOT NULL DEFAULT '',
  duration_ms BIGINT NOT NULL DEFAULT 0,
  error_code TEXT NOT NULL DEFAULT '',
  request TEXT NOT NULL DEFAULT ''
);
CREATE INDEX scorix_audit_at ON scorix_audit (at, id);
CREATE INDEX scorix_audit_actor ON scorix_audit (actor_kind, actor_id, at);
CREATE INDEX scorix_audit_procedure ON scorix_audit (procedure, at);
CREATE INDEX scorix_audit_resource ON scorix_audit (resource_type, resource_id, at);

-- +goose Down
DROP TABLE scorix_audit;
DROP TABLE scorix_token;
DROP TABLE scorix_recovery;
DROP TABLE scorix_mfa;
