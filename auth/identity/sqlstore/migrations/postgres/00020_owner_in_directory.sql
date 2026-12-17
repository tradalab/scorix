-- +goose Up
-- owner_id once took any signed-in principal, also one a proxy or an htpasswd file names, whom the
-- directory never held; the sweep then read the owner as gone and disabled the service account.
-- Directory ids are 22 base64url characters and a deleted user's links leave tombstones, so an
-- owner that is neither was never here. Accounts already disabled stay so until an admin enables them.
UPDATE scorix_user SET owner_id = ''
WHERE owner_id <> '' AND LENGTH(owner_id) <> 22
  AND NOT EXISTS (SELECT 1 FROM scorix_user o WHERE o.id = scorix_user.owner_id)
  AND NOT EXISTS (SELECT 1 FROM scorix_user_tombstone t WHERE t.user_id = scorix_user.owner_id);

-- +goose Down
SELECT 1;
