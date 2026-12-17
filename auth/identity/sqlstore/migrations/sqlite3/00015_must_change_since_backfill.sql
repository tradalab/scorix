-- +goose Up
-- A must_change row from before 00014 had its temporary password time read from updated. It is
-- copied into must_change_since, since 0 now means the user's own password, which never expires.
UPDATE scorix_user SET must_change_since = updated WHERE must_change <> 0 AND must_change_since = 0;

-- +goose Down
SELECT 1;
