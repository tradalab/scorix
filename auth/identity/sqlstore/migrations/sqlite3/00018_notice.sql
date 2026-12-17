-- +goose Up
-- A security notice shown in the app to user_id, for apps that send no mail. created and read_at
-- are unix micros, read_at 0 until read; data is a JSON object of strings. A non-empty dedup
-- keeps one notice per user for one occurrence, such as one expiry warning per token.
CREATE TABLE scorix_notice (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  data TEXT NOT NULL DEFAULT '{}',
  dedup TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL,
  read_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX scorix_notice_user ON scorix_notice (user_id, created, id);
CREATE UNIQUE INDEX scorix_notice_dedup ON scorix_notice (user_id, dedup) WHERE dedup <> '';

-- +goose Down
DROP TABLE scorix_notice;
