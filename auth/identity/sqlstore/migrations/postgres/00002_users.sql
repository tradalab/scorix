-- +goose Up
-- Logins compare byte for byte (COLLATE "C"), so List pages in the same order as on SQLite.
CREATE TABLE scorix_user (
  id TEXT PRIMARY KEY,
  login TEXT COLLATE "C" NOT NULL UNIQUE,
  name TEXT NOT NULL DEFAULT '',
  email TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  disabled BOOLEAN NOT NULL DEFAULT FALSE,
  must_change BOOLEAN NOT NULL DEFAULT FALSE,
  source TEXT NOT NULL DEFAULT '',
  stamp TEXT NOT NULL,
  attributes TEXT NOT NULL DEFAULT '{}',
  created BIGINT NOT NULL,
  updated BIGINT NOT NULL
);

-- One user signs in from many sources, and one (source, subject) names one user.
CREATE TABLE scorix_user_source (
  user_id TEXT NOT NULL,
  source TEXT NOT NULL,
  subject TEXT NOT NULL,
  PRIMARY KEY (source, subject)
);
CREATE INDEX scorix_user_source_user ON scorix_user_source (user_id);

-- phc is an argon2id PHC string, or bcrypt for users imported from htpasswd.
CREATE TABLE scorix_password (
  user_id TEXT PRIMARY KEY,
  phc TEXT NOT NULL,
  updated BIGINT NOT NULL
);

-- Sign-in failures per key ("account:<login>" or "ip:<address>"), first_at and last_at in unix micros.
CREATE TABLE scorix_throttle (
  key TEXT PRIMARY KEY,
  fails INTEGER NOT NULL,
  first_at BIGINT NOT NULL,
  last_at BIGINT NOT NULL
);

-- token_hash is the SHA-256 of the invite token, used is 0 until consumed.
CREATE TABLE scorix_invite (
  token_hash BYTEA PRIMARY KEY,
  login TEXT NOT NULL,
  roles TEXT NOT NULL,
  expires BIGINT NOT NULL,
  used BIGINT NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE scorix_invite;
DROP TABLE scorix_throttle;
DROP TABLE scorix_password;
DROP TABLE scorix_user_source;
DROP TABLE scorix_user;
