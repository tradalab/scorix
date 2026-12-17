-- +goose Up
-- must_change_since is when must_change turned on, in unix micros: a temporary password set by
-- an administrator stops signing in a set time after it. 0 is a row from before this migration,
-- whose time is read from updated.
ALTER TABLE scorix_user ADD COLUMN must_change_since INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE scorix_user DROP COLUMN must_change_since;
