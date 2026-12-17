-- name: InsertRepo :one
INSERT INTO repos (
    id, owner_id, name, description, visibility, storage_mode,
    storage_prefix, storage_uri, storage_endpoint, storage_path_style,
    default_branch, webhook_url, webhook_secret
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING created_at, updated_at;

-- name: GetRepoByID :one
SELECT r.id, r.owner_id, u.handle AS owner_handle, r.name, r.description, r.visibility,
       r.storage_mode, r.storage_prefix, r.storage_uri, r.storage_endpoint, r.storage_path_style,
       r.default_branch, r.webhook_url, r.webhook_secret, r.star_count, r.logical_bytes, r.physical_bytes,
       r.last_push_at, r.created_at, r.updated_at
FROM repos r
JOIN users u ON u.id = r.owner_id
WHERE r.id = $1;

-- name: GetRepoByOwnerName :one
SELECT r.id, r.owner_id, u.handle AS owner_handle, r.name, r.description, r.visibility,
       r.storage_mode, r.storage_prefix, r.storage_uri, r.storage_endpoint, r.storage_path_style,
       r.default_branch, r.webhook_url, r.webhook_secret, r.star_count, r.logical_bytes, r.physical_bytes,
       r.last_push_at, r.created_at, r.updated_at
FROM repos r
JOIN users u ON u.id = r.owner_id
WHERE lower(u.handle) = lower($1) AND lower(r.name) = lower($2);

-- name: ListReposForUser :many
SELECT r.id, r.owner_id, u.handle AS owner_handle, r.name, r.description, r.visibility,
       r.storage_mode, r.storage_prefix, r.storage_uri, r.storage_endpoint, r.storage_path_style,
       r.default_branch, r.webhook_url, r.webhook_secret, r.star_count, r.logical_bytes, r.physical_bytes,
       r.last_push_at, r.created_at, r.updated_at
FROM repos r
JOIN users u ON u.id = r.owner_id
WHERE r.owner_id = $1
   OR EXISTS (SELECT 1 FROM repo_collaborators c WHERE c.repo_id = r.id AND c.user_id = $1)
ORDER BY coalesce(r.last_push_at, r.updated_at) DESC;

-- name: CountReposByOwner :one
SELECT count(*) FROM repos WHERE owner_id = $1;

-- name: ListPublicRepos :many
SELECT r.id, r.owner_id, u.handle AS owner_handle, r.name, r.description, r.visibility,
       r.storage_mode, r.storage_prefix, r.storage_uri, r.storage_endpoint, r.storage_path_style,
       r.default_branch, r.webhook_url, r.webhook_secret, r.star_count, r.logical_bytes, r.physical_bytes,
       r.last_push_at, r.created_at, r.updated_at
FROM repos r
JOIN users u ON u.id = r.owner_id
WHERE r.visibility = 'public'
ORDER BY r.star_count DESC, coalesce(r.last_push_at, r.updated_at) DESC
LIMIT $1;

-- name: SearchPublicRepos :many
SELECT r.id, r.owner_id, u.handle AS owner_handle, r.name, r.description, r.visibility,
       r.storage_mode, r.storage_prefix, r.storage_uri, r.storage_endpoint, r.storage_path_style,
       r.default_branch, r.webhook_url, r.webhook_secret, r.star_count, r.logical_bytes, r.physical_bytes,
       r.last_push_at, r.created_at, r.updated_at
FROM repos r
JOIN users u ON u.id = r.owner_id
WHERE r.visibility = 'public'
  AND (
    (u.handle || '/' || r.name) ILIKE sqlc.arg(q)::text ESCAPE '\'
    OR r.description ILIKE sqlc.arg(q)::text ESCAPE '\'
  )
  AND (sqlc.arg(sort_by)::text <> 'active' OR r.last_push_at IS NOT NULL)
ORDER BY
  CASE WHEN sqlc.arg(sort_by)::text = 'active' THEN r.last_push_at END DESC NULLS LAST,
  r.star_count DESC,
  CASE WHEN sqlc.arg(sort_by)::text = 'active' THEN r.name END ASC NULLS LAST,
  CASE WHEN sqlc.arg(sort_by)::text <> 'active' THEN r.last_push_at END DESC NULLS LAST,
  CASE WHEN sqlc.arg(sort_by)::text <> 'active' THEN r.updated_at END DESC NULLS LAST
LIMIT sqlc.arg(lim) OFFSET sqlc.arg(off);

-- name: ListStarredRepos :many
SELECT r.id, r.owner_id, u.handle AS owner_handle, r.name, r.description, r.visibility,
       r.storage_mode, r.storage_prefix, r.storage_uri, r.storage_endpoint, r.storage_path_style,
       r.default_branch, r.webhook_url, r.webhook_secret, r.star_count, r.logical_bytes, r.physical_bytes,
       r.last_push_at, r.created_at, r.updated_at
FROM repos r
JOIN users u ON u.id = r.owner_id
JOIN stars st ON st.repo_id = r.id
WHERE st.user_id = $1
  AND (
    r.visibility = 'public'
    OR r.owner_id = $1
    OR EXISTS (SELECT 1 FROM repo_collaborators c WHERE c.repo_id = r.id AND c.user_id = $1)
  )
ORDER BY st.created_at DESC;

-- name: UpdateRepoSettings :exec
UPDATE repos
SET description = $2,
    visibility = $3,
    default_branch = $4,
    webhook_url = $5,
    updated_at = now()
WHERE id = $1;

-- name: UpdateRepoWebhookSecret :exec
UPDATE repos
SET webhook_secret = $2,
    updated_at = now()
WHERE id = $1;

-- name: TouchRepoPush :exec
UPDATE repos SET last_push_at = now(), updated_at = now() WHERE id = $1;

-- name: UpdateRepoStats :exec
UPDATE repos SET logical_bytes = $2, physical_bytes = $3, updated_at = now() WHERE id = $1;

-- name: RenameRepo :execrows
UPDATE repos
SET name = $2,
    updated_at = now()
WHERE id = $1;

-- name: DeleteRepo :exec
DELETE FROM repos WHERE id = $1;

-- name: LockRepoForUpdate :one
SELECT id FROM repos WHERE id = $1 FOR UPDATE;

-- name: GetCollaboratorRole :one
SELECT role FROM repo_collaborators WHERE repo_id = $1 AND user_id = $2;

-- name: UpsertCollaborator :exec
INSERT INTO repo_collaborators (repo_id, user_id, role)
VALUES ($1, $2, $3)
ON CONFLICT (repo_id, user_id) DO UPDATE SET role = EXCLUDED.role;

-- name: RemoveCollaborator :exec
DELETE FROM repo_collaborators WHERE repo_id = $1 AND user_id = $2;

-- name: ListCollaborators :many
SELECT c.repo_id, c.user_id, u.handle AS user_handle, c.role, c.created_at
FROM repo_collaborators c
JOIN users u ON u.id = c.user_id
WHERE c.repo_id = $1
ORDER BY lower(u.handle);

-- name: UpsertBranchRule :one
INSERT INTO branch_rules (id, repo_id, pattern, require_pr, allow_force_push, require_signed, require_ci, required_approvals, required_checks)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (repo_id, pattern) DO UPDATE
SET require_pr = EXCLUDED.require_pr,
    allow_force_push = EXCLUDED.allow_force_push,
    require_signed = EXCLUDED.require_signed,
    require_ci = EXCLUDED.require_ci,
    required_approvals = EXCLUDED.required_approvals,
    required_checks = EXCLUDED.required_checks
RETURNING id, created_at;

-- name: ListBranchRules :many
SELECT id, repo_id, pattern, require_pr, allow_force_push, require_signed, require_ci, required_approvals, required_checks, created_at
FROM branch_rules
WHERE repo_id = $1
ORDER BY pattern ASC;

-- name: DeleteBranchRule :exec
DELETE FROM branch_rules WHERE id = $1 AND repo_id = $2;

-- name: DeleteStar :execrows
DELETE FROM stars WHERE user_id = $1 AND repo_id = $2;

-- name: InsertStar :exec
INSERT INTO stars (user_id, repo_id) VALUES ($1, $2);

-- name: DecrementStarCount :one
UPDATE repos SET star_count = GREATEST(star_count - 1, 0) WHERE id = $1 RETURNING star_count;

-- name: IncrementStarCount :one
UPDATE repos SET star_count = star_count + 1 WHERE id = $1 RETURNING star_count;

-- name: IsStarred :one
SELECT EXISTS(SELECT 1 FROM stars WHERE user_id = $1 AND repo_id = $2);

-- name: UpsertCommitStatus :one
INSERT INTO commit_statuses (id, repo_id, snapshot_hash, context, state, description, target_url, creator_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (repo_id, snapshot_hash, context) DO UPDATE
SET state = EXCLUDED.state,
    description = EXCLUDED.description,
    target_url = EXCLUDED.target_url,
    creator_id = EXCLUDED.creator_id,
    updated_at = now()
RETURNING id, created_at, updated_at;

-- name: ListCommitStatuses :many
SELECT id, repo_id, snapshot_hash, context, state, description, target_url, creator_id, created_at, updated_at
FROM commit_statuses
WHERE repo_id = $1 AND snapshot_hash = $2
ORDER BY context ASC;

-- name: ListCommitStatusesForSnapshots :many
SELECT id, repo_id, snapshot_hash, context, state, description, target_url, creator_id, created_at, updated_at
FROM commit_statuses
WHERE repo_id = $1 AND snapshot_hash = ANY(sqlc.arg(snapshot_hashes)::text[])
ORDER BY snapshot_hash ASC, context ASC;

-- name: ListRepoStatusContexts :many
SELECT DISTINCT context
FROM commit_statuses
WHERE repo_id = $1
ORDER BY context ASC;
