-- +goose Up
-- claim_roles is the JSON array of roles SCORIX_WEB_ROLES mapped the groups of the user's last
-- sign-in to. NULL is never recorded, which the check of who may manage the user reads as every
-- mapped role.
ALTER TABLE scorix_user ADD COLUMN claim_roles TEXT;
-- short_password is whether the password was set under the minimum that holds only with a second
-- factor; losing the last factor then forces a change. A password set before this migration counts
-- as short, since the rule it was set under is unknown.
ALTER TABLE scorix_user ADD COLUMN short_password BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE scorix_user SET short_password = TRUE WHERE id IN (SELECT user_id FROM scorix_password);
-- owner_id is the user who created a service account; '' for a person or an unknown creator.
ALTER TABLE scorix_user ADD COLUMN owner_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE scorix_user DROP COLUMN owner_id;
ALTER TABLE scorix_user DROP COLUMN short_password;
ALTER TABLE scorix_user DROP COLUMN claim_roles;
