-- +goose Up
-- expires_at is when a role binding stops counting, in unix micros; 0 never expires.
-- Reads skip expired rows; the app deletes them once a day.
ALTER TABLE scorix_role_binding ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX scorix_role_binding_expires ON scorix_role_binding (expires_at) WHERE expires_at <> 0;

-- issuer is the OpenID Provider a claim team's groups come from, so the same group name at two
-- providers is two teams. It is '' for a manual team and for a claim team made before this
-- migration; such a team is tagged at its next sign-in only when the app has one provider.
-- SQLite cannot drop the UNIQUE of name in place, so the table is copied.
CREATE TABLE scorix_team_keyed (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  source TEXT NOT NULL,
  issuer TEXT NOT NULL DEFAULT ''
);
INSERT INTO scorix_team_keyed (id, name, source) SELECT id, name, source FROM scorix_team;
DROP TABLE scorix_team;
ALTER TABLE scorix_team_keyed RENAME TO scorix_team;
CREATE UNIQUE INDEX scorix_team_issuer_name ON scorix_team (issuer, name);

-- +goose Down
CREATE TABLE scorix_team_named (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  source TEXT NOT NULL
);
INSERT INTO scorix_team_named (id, name, source) SELECT id, name, source FROM scorix_team;
DROP TABLE scorix_team;
ALTER TABLE scorix_team_named RENAME TO scorix_team;
DROP INDEX scorix_role_binding_expires;
ALTER TABLE scorix_role_binding DROP COLUMN expires_at;
