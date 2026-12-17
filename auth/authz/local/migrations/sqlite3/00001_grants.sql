-- +goose Up
-- Older identity migrations (00003, 00007) made these tables; IF NOT EXISTS adopts them as they
-- are, and Migrate adds expires_at first when a database stopped between those two migrations.

-- A role held on one resource, or on every resource of resource_type when resource_id is '*'.
-- expires_at is when the grant stops counting, in unix micros; 0 never expires.
CREATE TABLE IF NOT EXISTS scorix_grant (
  subject_kind TEXT NOT NULL,
  subject_id TEXT NOT NULL,
  resource_type TEXT NOT NULL,
  resource_id TEXT NOT NULL,
  role TEXT NOT NULL,
  created_by TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL,
  expires_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (subject_kind, subject_id, resource_type, resource_id, role)
);
CREATE INDEX IF NOT EXISTS scorix_grant_resource ON scorix_grant (resource_type, resource_id);
CREATE INDEX IF NOT EXISTS scorix_grant_expires ON scorix_grant (expires_at) WHERE expires_at <> 0;

-- The resource a resource sits in, such as the group of a connection; the app writes it.
CREATE TABLE IF NOT EXISTS scorix_resource_parent (
  type TEXT NOT NULL,
  id TEXT NOT NULL,
  parent_type TEXT NOT NULL,
  parent_id TEXT NOT NULL,
  PRIMARY KEY (type, id, parent_type, parent_id)
);
CREATE INDEX IF NOT EXISTS scorix_resource_parent_parent ON scorix_resource_parent (parent_type, parent_id);

-- +goose Down
DROP TABLE scorix_resource_parent;
DROP TABLE scorix_grant;
