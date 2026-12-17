-- +goose Up
-- One WebAuthn credential. public_key is the COSE key; sign_count the last counter the
-- authenticator reported (0 for one that never counts); transports a JSON array; times in unix
-- micros, last_used 0 until the first sign-in.
CREATE TABLE scorix_passkey (
  credential_id BYTEA PRIMARY KEY,
  user_id TEXT NOT NULL,
  public_key BYTEA NOT NULL,
  sign_count BIGINT NOT NULL DEFAULT 0,
  transports TEXT NOT NULL DEFAULT '[]',
  aaguid BYTEA NOT NULL DEFAULT '',
  backup_eligible BOOLEAN NOT NULL DEFAULT FALSE,
  backup_state BOOLEAN NOT NULL DEFAULT FALSE,
  label TEXT NOT NULL DEFAULT '',
  created BIGINT NOT NULL,
  last_used BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX scorix_passkey_user ON scorix_passkey (user_id, created);

-- +goose Down
DROP TABLE scorix_passkey;
