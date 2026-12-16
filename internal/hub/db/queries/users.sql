-- name: LockBootstrap :exec
SELECT pg_advisory_xact_lock(73829104);

-- name: CountUsers :one
SELECT count(*) FROM users;

-- name: ConsumeInvite :one
UPDATE invites
SET uses = uses + 1
WHERE code = $1
  AND revoked_at IS NULL
  AND (expires_at IS NULL OR expires_at > now())
  AND uses < max_uses
RETURNING created_by;

-- name: InsertUser :one
INSERT INTO users (
    id, handle, email, email_verified_at, display_name, avatar_url,
    password_hash, github_id, github_login, is_admin, invited_by
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING created_at, updated_at;

-- name: GetUserByID :one
SELECT id, handle, email, display_name, avatar_url,
       password_hash, github_id, github_login, is_admin, invited_by,
       created_at, updated_at, email_verified_at, suspended_at
FROM users
WHERE id = $1;

-- name: GetUserByHandle :one
SELECT id, handle, email, display_name, avatar_url,
       password_hash, github_id, github_login, is_admin, invited_by,
       created_at, updated_at, email_verified_at, suspended_at
FROM users
WHERE lower(handle) = lower($1);

-- name: GetUserByEmail :one
SELECT id, handle, email, display_name, avatar_url,
       password_hash, github_id, github_login, is_admin, invited_by,
       created_at, updated_at, email_verified_at, suspended_at
FROM users
WHERE lower(email) = lower($1)
LIMIT 1;

-- name: GetUserByLogin :one
SELECT id, handle, email, display_name, avatar_url,
       password_hash, github_id, github_login, is_admin, invited_by,
       created_at, updated_at, email_verified_at, suspended_at
FROM users
WHERE lower(handle) = lower($1) OR lower(email) = lower($1)
LIMIT 1;

-- name: GetUserByGitHubID :one
SELECT id, handle, email, display_name, avatar_url,
       password_hash, github_id, github_login, is_admin, invited_by,
       created_at, updated_at, email_verified_at, suspended_at
FROM users
WHERE github_id = $1;

-- name: ListUsers :many
SELECT id, handle, email, display_name, avatar_url,
       password_hash, github_id, github_login, is_admin, invited_by,
       created_at, updated_at, email_verified_at, suspended_at
FROM users
ORDER BY created_at ASC
LIMIT 500;

-- name: SetUserAdmin :execrows
UPDATE users SET is_admin = $2, updated_at = now() WHERE id = $1;

-- name: SetUserSuspended :execrows
UPDATE users
SET suspended_at = CASE WHEN sqlc.arg(suspended)::boolean THEN now() ELSE NULL END,
    updated_at = now()
WHERE id = $1;

-- name: DeleteUser :execrows
DELETE FROM users WHERE id = $1;

-- name: MarkEmailVerified :one
UPDATE users
SET email_verified_at = coalesce(email_verified_at, now()),
    is_admin = CASE WHEN $3::boolean THEN TRUE ELSE is_admin END,
    updated_at = now()
WHERE id = $1 AND lower(email) = lower($2)
RETURNING id, handle, email, display_name, avatar_url,
          password_hash, github_id, github_login, is_admin, invited_by,
          created_at, updated_at, email_verified_at, suspended_at;

-- name: UpdateUserPassword :execrows
UPDATE users
SET password_hash = $2,
    email_verified_at = coalesce(email_verified_at, now()),
    is_admin = CASE WHEN $4::boolean THEN TRUE ELSE is_admin END,
    updated_at = now()
WHERE id = $1 AND lower(email) = lower($3);

-- name: LinkGitHubAccount :execrows
UPDATE users
SET github_id = $2,
    github_login = $3,
    avatar_url = CASE WHEN avatar_url = '' THEN $4 ELSE avatar_url END,
    updated_at = now()
WHERE id = $1 AND (github_id IS NULL OR github_id = $2);

-- name: InsertInvite :one
INSERT INTO invites (code, created_by, note, target_hint, max_uses, expires_at)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING uses, created_at;

-- name: GetInvite :one
SELECT code, created_by, note, target_hint, max_uses, uses, expires_at, revoked_at, created_at
FROM invites
WHERE code = $1;

-- name: ListInvites :many
SELECT code, created_by, note, target_hint, max_uses, uses, expires_at, revoked_at, created_at
FROM invites
ORDER BY created_at DESC
LIMIT 200;

-- name: FindActiveInviteByEmail :one
SELECT code, created_by, note, target_hint, max_uses, uses, expires_at, revoked_at, created_at
FROM invites
WHERE lower(target_hint) = lower($1)
  AND revoked_at IS NULL
  AND uses < max_uses
  AND (expires_at IS NULL OR expires_at > now())
ORDER BY created_at DESC
LIMIT 1;

-- name: RevokeInvite :exec
UPDATE invites SET revoked_at = now() WHERE code = $1 AND revoked_at IS NULL;
