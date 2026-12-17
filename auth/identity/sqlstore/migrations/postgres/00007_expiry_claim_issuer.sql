-- +goose Up
-- expires_at is when a role binding stops counting, in unix micros; 0 never expires.
-- Reads skip expired rows; the app deletes them once a day.
ALTER TABLE scorix_role_binding ADD COLUMN expires_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX scorix_role_binding_expires ON scorix_role_binding (expires_at) WHERE expires_at <> 0;

-- issuer is the OpenID Provider a claim team's groups come from, so the same group name at two
-- providers is two teams. It is '' for a manual team and for a claim team made before this
-- migration; such a team is tagged at its next sign-in only when the app has one provider.
ALTER TABLE scorix_team ADD COLUMN issuer TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE scorix_team DROP CONSTRAINT IF EXISTS scorix_team_name_key;
CREATE UNIQUE INDEX scorix_team_issuer_name ON scorix_team (issuer, name);

-- +goose Down
DROP INDEX scorix_team_issuer_name;
ALTER TABLE scorix_team ADD CONSTRAINT scorix_team_name_key UNIQUE (name);
ALTER TABLE scorix_team DROP COLUMN issuer;
DROP INDEX scorix_role_binding_expires;
ALTER TABLE scorix_role_binding DROP COLUMN expires_at;
