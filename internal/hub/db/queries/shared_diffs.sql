-- name: InsertSharedDiff :one
INSERT INTO shared_diffs (short_id, blob_key, title, created_by, expires_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING created_at;

-- name: GetSharedDiff :one
SELECT short_id, blob_key, title, created_by, expires_at, created_at
FROM shared_diffs
WHERE short_id = $1;
