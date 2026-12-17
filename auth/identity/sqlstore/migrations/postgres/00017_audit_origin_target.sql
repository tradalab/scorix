-- +goose Up
-- Where an audited call came from and whom it acted on. client_ip is the address web mode
-- believed (webreq), user_agent is cut to 256 bytes, credential is "session:<handle>" or
-- "token:<id>" and never a secret; target_login is the target's login when the record was written.
ALTER TABLE scorix_audit ADD COLUMN client_ip TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_audit ADD COLUMN user_agent TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_audit ADD COLUMN credential TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_audit ADD COLUMN target_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_audit ADD COLUMN target_id TEXT NOT NULL DEFAULT '';
ALTER TABLE scorix_audit ADD COLUMN target_login TEXT NOT NULL DEFAULT '';
CREATE INDEX scorix_audit_target ON scorix_audit (target_kind, target_id, at);
CREATE INDEX scorix_audit_target_login ON scorix_audit (target_login, at);
CREATE INDEX scorix_audit_client_ip ON scorix_audit (client_ip, at);
CREATE INDEX scorix_audit_credential ON scorix_audit (credential, at);

-- +goose Down
DROP INDEX scorix_audit_credential;
DROP INDEX scorix_audit_client_ip;
DROP INDEX scorix_audit_target_login;
DROP INDEX scorix_audit_target;
ALTER TABLE scorix_audit DROP COLUMN target_login;
ALTER TABLE scorix_audit DROP COLUMN target_id;
ALTER TABLE scorix_audit DROP COLUMN target_kind;
ALTER TABLE scorix_audit DROP COLUMN credential;
ALTER TABLE scorix_audit DROP COLUMN user_agent;
ALTER TABLE scorix_audit DROP COLUMN client_ip;
