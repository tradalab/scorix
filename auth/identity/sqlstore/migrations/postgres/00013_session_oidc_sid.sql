-- +goose Up
-- The OpenID Provider's sid of the session, after its issuer and a space as oidc_sub is, so a
-- back-channel logout token that names only a sid ends the sessions it signed in.
ALTER TABLE scorix_session ADD COLUMN oidc_sid TEXT NOT NULL DEFAULT '';
CREATE INDEX scorix_session_oidc_sid ON scorix_session (oidc_sid);

-- +goose Down
DROP INDEX scorix_session_oidc_sid;
ALTER TABLE scorix_session DROP COLUMN oidc_sid;
