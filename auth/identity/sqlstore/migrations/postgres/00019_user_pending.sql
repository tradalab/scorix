-- +goose Up
-- pending is an account an identity provider made in approval mode, disabled until an administrator
-- enables it. Before this column the module read it from a disabled OIDC account that never signed
-- in, so those accounts start pending.
ALTER TABLE scorix_user ADD COLUMN pending BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE scorix_user SET pending = TRUE WHERE disabled AND last_signin = 0 AND kind = 'person' AND source LIKE 'oidc:%';

-- +goose Down
ALTER TABLE scorix_user DROP COLUMN pending;
