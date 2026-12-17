-- +goose Up
CREATE TABLE scorix_session (
  id BLOB PRIMARY KEY,
  principal_kind TEXT NOT NULL,
  principal_id TEXT NOT NULL,
  info TEXT NOT NULL,
  groups TEXT NOT NULL,
  stamp TEXT NOT NULL,
  oidc_sub TEXT NOT NULL DEFAULT '',
  id_token TEXT NOT NULL DEFAULT '',
  ip TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL,
  seen INTEGER NOT NULL,
  expires INTEGER NOT NULL
);
CREATE INDEX scorix_session_principal ON scorix_session (principal_kind, principal_id);
CREATE INDEX scorix_session_oidc_sub ON scorix_session (oidc_sub);
CREATE INDEX scorix_session_expires ON scorix_session (expires);

-- +goose Down
DROP TABLE scorix_session;
