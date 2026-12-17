-- +goose Up
-- How the authenticator was attached when the passkey was registered: 'platform',
-- 'cross-platform', or '' when the client did not say (and for every passkey registered before
-- this column existed). The CAEP credential-change event reads it as fido2-platform or
-- fido2-roaming.
ALTER TABLE scorix_passkey ADD COLUMN attachment TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE scorix_passkey DROP COLUMN attachment;
