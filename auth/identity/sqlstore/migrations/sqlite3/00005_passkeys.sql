-- +goose Up
-- One WebAuthn credential. public_key is the COSE key; sign_count the last counter the
-- authenticator reported (0 for one that never counts); transports a JSON array; times in unix
-- micros, last_used 0 until the first sign-in.
CREATE TABLE scorix_passkey (
  credential_id BLOB PRIMARY KEY,
  user_id TEXT NOT NULL,
  public_key BLOB NOT NULL,
  sign_count INTEGER NOT NULL DEFAULT 0,
  transports TEXT NOT NULL DEFAULT '[]',
  aaguid BLOB NOT NULL DEFAULT x'',
  backup_eligible INTEGER NOT NULL DEFAULT 0,
  backup_state INTEGER NOT NULL DEFAULT 0,
  label TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL,
  last_used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX scorix_passkey_user ON scorix_passkey (user_id, created);

-- +goose Down
DROP TABLE scorix_passkey;
