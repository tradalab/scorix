-- +goose Up
-- source is manual (made by an admin) or claim (made from a sign-in's groups claim).
CREATE TABLE scorix_team (
  id TEXT PRIMARY KEY,
  name TEXT COLLATE "C" NOT NULL UNIQUE,
  source TEXT NOT NULL
);

-- One membership per user and team; source claim is replaced on each sign-in, manual never.
CREATE TABLE scorix_team_member (
  team_id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  source TEXT NOT NULL,
  PRIMARY KEY (team_id, user_id)
);
CREATE INDEX scorix_team_member_user ON scorix_team_member (user_id);

-- A role held everywhere by a user or a team (subject_kind user or team).
CREATE TABLE scorix_role_binding (
  subject_kind TEXT NOT NULL,
  subject_id TEXT NOT NULL,
  role TEXT NOT NULL,
  PRIMARY KEY (subject_kind, subject_id, role)
);

-- scorix_grant and scorix_resource_parent are authz/local's; its own migrations make them.

-- +goose Down
DROP TABLE scorix_role_binding;
DROP TABLE scorix_team_member;
DROP TABLE scorix_team;
