-- +goose Up
-- Profile per OIDC Core 5.1: locale is a BCP 47 tag, zoneinfo an IANA zone.
-- last_signin and expires_at are unix micros, 0 for never and for no expiry.
ALTER TABLE scorix_user ADD COLUMN email_verified BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE scorix_user ADD COLUMN locale TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_user ADD COLUMN zoneinfo TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_user ADD COLUMN last_signin BIGINT NOT NULL DEFAULT 0;
ALTER TABLE scorix_user ADD COLUMN expires_at BIGINT NOT NULL DEFAULT 0;

-- token_hash is the SHA-256 of a forgot-password token, used is 0 until consumed.
CREATE TABLE scorix_password_reset (
  token_hash BYTEA PRIMARY KEY,
  user_id TEXT NOT NULL,
  expires BIGINT NOT NULL,
  used BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX scorix_password_reset_user ON scorix_password_reset (user_id);

-- +goose Down
DROP TABLE scorix_password_reset;
ALTER TABLE scorix_user DROP COLUMN expires_at;
ALTER TABLE scorix_user DROP COLUMN last_signin;
ALTER TABLE scorix_user DROP COLUMN zoneinfo;
ALTER TABLE scorix_user DROP COLUMN locale;
ALTER TABLE scorix_user DROP COLUMN email_verified;
