-- name: InsertEmailToken :exec
INSERT INTO email_tokens (token_hash, user_id, email, purpose, expires_at)
VALUES ($1, $2, $3, $4, $5);

-- name: ConsumeEmailToken :one
UPDATE email_tokens
SET used_at = now()
WHERE token_hash = $1
  AND purpose = $2
  AND used_at IS NULL
  AND expires_at > now()
RETURNING user_id, email;

-- name: PeekEmailToken :one
SELECT user_id, email
FROM email_tokens
WHERE token_hash = $1
  AND purpose = $2
  AND used_at IS NULL
  AND expires_at > now();

-- name: CountRecentEmailTokens :one
SELECT count(*) FROM email_tokens
WHERE user_id = $1 AND purpose = $2 AND created_at >= $3;

-- name: InsertSession :exec
INSERT INTO sessions (token_hash, user_id, user_agent, expires_at)
VALUES ($1, $2, $3, $4);

-- name: GetUserBySessionHash :one
SELECT u.id, u.handle, u.email, u.display_name, u.avatar_url,
       u.password_hash, u.github_id, u.github_login, u.is_admin, u.invited_by,
       u.created_at, u.updated_at, u.email_verified_at, u.suspended_at
FROM sessions s
JOIN users u ON u.id = s.user_id
WHERE s.token_hash = $1 AND s.expires_at > now();

-- name: DeleteSession :exec
DELETE FROM sessions WHERE token_hash = $1;

-- name: DeleteSessionsByUser :exec
DELETE FROM sessions WHERE user_id = $1;

-- name: InsertAPIToken :one
INSERT INTO api_tokens (id, user_id, name, token_prefix, token_hash, scopes, repo_id, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING created_at;

-- name: AuthenticateAPIToken :one
SELECT u.id AS user_id, u.handle AS user_handle, u.email, u.email_verified_at,
       u.display_name, u.avatar_url, u.password_hash, u.github_id, u.github_login,
       u.is_admin, u.invited_by, u.suspended_at,
       u.created_at AS user_created_at, u.updated_at AS user_updated_at,
       t.id AS token_id, t.user_id AS token_user_id, t.name AS token_name,
       t.token_prefix, t.token_hash, t.scopes, t.repo_id,
       coalesce(ru.handle || '/' || r.name, '')::text AS repo_slug,
       t.last_used_at, t.expires_at,
       t.revoked_at, t.created_at AS token_created_at
FROM api_tokens t
JOIN users u ON u.id = t.user_id
LEFT JOIN repos r ON r.id = t.repo_id
LEFT JOIN users ru ON ru.id = r.owner_id
WHERE t.token_hash = $1
  AND t.revoked_at IS NULL
  AND (t.expires_at IS NULL OR t.expires_at > now());

-- name: UpdateAPITokenLastUsed :exec
UPDATE api_tokens SET last_used_at = now()
WHERE id = $1
  AND (last_used_at IS NULL OR last_used_at < now() - interval '5 minutes');

-- name: ListAPITokens :many
SELECT t.id, t.user_id, t.name, t.token_prefix, t.token_hash, t.scopes, t.repo_id,
       coalesce(ru.handle || '/' || r.name, '')::text AS repo_slug,
       t.last_used_at, t.expires_at, t.revoked_at, t.created_at
FROM api_tokens t
LEFT JOIN repos r ON r.id = t.repo_id
LEFT JOIN users ru ON ru.id = r.owner_id
WHERE t.user_id = $1 AND t.revoked_at IS NULL
ORDER BY t.created_at DESC;

-- name: RevokeAPIToken :exec
UPDATE api_tokens SET revoked_at = now()
WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL;

-- name: RevokeAPITokensByUser :exec
UPDATE api_tokens SET revoked_at = now()
WHERE user_id = $1 AND revoked_at IS NULL;

-- name: InsertUserSSHKey :one
INSERT INTO user_ssh_keys (id, user_id, title, public_key, fingerprint)
VALUES ($1, $2, $3, $4, $5)
RETURNING created_at;

-- name: ListUserSSHKeys :many
SELECT id, user_id, title, public_key, fingerprint, created_at
FROM user_ssh_keys
WHERE user_id = $1
ORDER BY created_at DESC, id DESC;

-- name: DeleteUserSSHKey :execrows
DELETE FROM user_ssh_keys
WHERE id = $1 AND user_id = $2;

-- name: ListAllowedSigningKeysForRepo :many
SELECT k.public_key, COALESCE(u.email, '') AS user_email, u.handle AS user_handle
FROM user_ssh_keys k
JOIN users u ON u.id = k.user_id
JOIN repos r ON r.id = $1
WHERE u.suspended_at IS NULL
  AND (
    r.owner_id = u.id
    OR EXISTS (
        SELECT 1 FROM repo_collaborators c
        WHERE c.repo_id = r.id
          AND c.user_id = u.id
          AND c.role IN ('write', 'admin')
    )
  )
ORDER BY k.created_at ASC, k.id ASC;

-- name: InsertDeviceCode :exec
INSERT INTO device_codes (device_code_hash, user_code, expires_at)
VALUES ($1, $2, $3);

-- name: ApproveDeviceCode :execrows
UPDATE device_codes
SET user_id = $2, approved_at = now()
WHERE user_code = $1
  AND approved_at IS NULL
  AND consumed_at IS NULL
  AND expires_at > now();

-- name: ConsumeApprovedDeviceCode :one
UPDATE device_codes
SET consumed_at = now()
WHERE device_code_hash = $1
  AND approved_at IS NOT NULL
  AND consumed_at IS NULL
  AND expires_at > now()
RETURNING user_id;

-- name: DeviceCodeActiveExists :one
SELECT EXISTS(
    SELECT 1 FROM device_codes
    WHERE device_code_hash = $1 AND consumed_at IS NULL AND expires_at > now()
);
