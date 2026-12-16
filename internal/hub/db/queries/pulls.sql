-- name: LockRepoForPullNumber :one
SELECT id FROM repos WHERE id = $1 FOR UPDATE;

-- name: NextPullRequestNumber :one
SELECT coalesce(max(number), 0) + 1 FROM pull_requests WHERE repo_id = $1;

-- name: InsertPullRequest :one
INSERT INTO pull_requests (
    id, repo_id, number, title, body, author_id,
    head_branch, base_branch, head_snapshot, base_snapshot, state
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'open')
RETURNING created_at, updated_at;

-- name: GetPullRequestByNumber :one
SELECT p.id, p.repo_id, p.number, p.title, p.body, p.author_id,
       coalesce(u.handle, 'deleted') AS author_handle,
       p.head_branch, p.base_branch, p.head_snapshot, p.base_snapshot,
       p.state, p.merged_snapshot, p.merged_by, p.merged_at, p.created_at, p.updated_at
FROM pull_requests p
LEFT JOIN users u ON u.id = p.author_id
WHERE p.repo_id = $1 AND p.number = $2;

-- name: ListPullRequests :many
SELECT p.id, p.repo_id, p.number, p.title, p.body, p.author_id,
       coalesce(u.handle, 'deleted') AS author_handle,
       p.head_branch, p.base_branch, p.head_snapshot, p.base_snapshot,
       p.state, p.merged_snapshot, p.merged_by, p.merged_at, p.created_at, p.updated_at
FROM pull_requests p
LEFT JOIN users u ON u.id = p.author_id
WHERE p.repo_id = $1
ORDER BY p.number DESC
LIMIT 200;

-- name: ListPullRequestsByState :many
SELECT p.id, p.repo_id, p.number, p.title, p.body, p.author_id,
       coalesce(u.handle, 'deleted') AS author_handle,
       p.head_branch, p.base_branch, p.head_snapshot, p.base_snapshot,
       p.state, p.merged_snapshot, p.merged_by, p.merged_at, p.created_at, p.updated_at
FROM pull_requests p
LEFT JOIN users u ON u.id = p.author_id
WHERE p.repo_id = $1 AND p.state = $2
ORDER BY p.number DESC
LIMIT 200;

-- name: SearchPullRequests :many
SELECT p.id, p.repo_id, p.number, p.title, p.body, p.author_id,
       coalesce(u.handle, 'deleted') AS author_handle,
       p.head_branch, p.base_branch, p.head_snapshot, p.base_snapshot,
       p.state, p.merged_snapshot, p.merged_by, p.merged_at, p.created_at, p.updated_at
FROM pull_requests p
LEFT JOIN users u ON u.id = p.author_id
WHERE p.repo_id = sqlc.arg(repo_id)::text
  AND (sqlc.arg(state)::text = 'all' OR p.state = sqlc.arg(state)::text)
  AND (sqlc.arg(author)::text = '' OR lower(coalesce(u.handle, '')) = lower(sqlc.arg(author)::text))
  AND (
    sqlc.arg(q)::text = ''
    OR p.title ILIKE sqlc.arg(q)::text ESCAPE '\'
    OR p.head_branch ILIKE sqlc.arg(q)::text ESCAPE '\'
    OR p.base_branch ILIKE sqlc.arg(q)::text ESCAPE '\'
    OR ('@' || coalesce(u.handle, '')) ILIKE sqlc.arg(q)::text ESCAPE '\'
    OR ('#' || p.number::text) ILIKE sqlc.arg(q)::text ESCAPE '\'
  )
ORDER BY p.number DESC
LIMIT 200;

-- name: ListPullRequestAuthors :many
SELECT DISTINCT u.handle
FROM pull_requests p
JOIN users u ON u.id = p.author_id
WHERE p.repo_id = $1
ORDER BY u.handle ASC
LIMIT 100;

-- name: ListOpenPullRequestsByHeadSnapshot :many
SELECT p.id, p.repo_id, p.number, p.title, p.body, p.author_id,
       coalesce(u.handle, 'deleted') AS author_handle,
       p.head_branch, p.base_branch, p.head_snapshot, p.base_snapshot,
       p.state, p.merged_snapshot, p.merged_by, p.merged_at, p.created_at, p.updated_at
FROM pull_requests p
LEFT JOIN users u ON u.id = p.author_id
WHERE p.repo_id = $1 AND p.state = 'open' AND p.head_snapshot = $2
ORDER BY p.number DESC
LIMIT 50;

-- name: ListOpenPullRequestsForUser :many
SELECT p.id, p.repo_id, p.number, p.title, p.body, p.author_id,
       coalesce(u.handle, 'deleted') AS author_handle,
       p.head_branch, p.base_branch, p.head_snapshot, p.base_snapshot,
       p.state, p.merged_snapshot, p.merged_by, p.merged_at, p.created_at, p.updated_at,
       ro.handle AS repo_owner, r.name AS repo_name
FROM pull_requests p
JOIN repos r ON r.id = p.repo_id
JOIN users ro ON ro.id = r.owner_id
LEFT JOIN users u ON u.id = p.author_id
WHERE p.state = 'open'
  AND (
    r.owner_id = sqlc.arg(user_id)::text
    OR EXISTS (SELECT 1 FROM repo_collaborators c WHERE c.repo_id = r.id AND c.user_id = sqlc.arg(user_id)::text)
    OR (p.author_id = sqlc.arg(user_id)::text AND r.visibility = 'public')
  )
ORDER BY p.updated_at DESC
LIMIT sqlc.arg(lim);

-- name: CountPullRequestsByState :many
SELECT state, count(*) AS count
FROM pull_requests
WHERE repo_id = $1
GROUP BY state;

-- name: MarkPullRequestMerged :execrows
UPDATE pull_requests
SET state = 'merged',
    head_snapshot = $2,
    base_snapshot = $3,
    merged_snapshot = $4,
    merged_by = $5,
    merged_at = now(),
    updated_at = now()
WHERE id = $1 AND state = 'open';

-- name: SetPullRequestState :execrows
UPDATE pull_requests
SET state = $3, updated_at = now()
WHERE id = $1 AND state = $2;

-- name: UpdatePullRequest :execrows
UPDATE pull_requests
SET title = $2, body = $3, updated_at = now()
WHERE id = $1;

-- name: UpdatePullRequestBaseBranch :execrows
UPDATE pull_requests
SET base_branch = $2, base_snapshot = $3, updated_at = now()
WHERE id = $1 AND state = 'open';

-- name: RetargetOpenChildPullRequests :many
UPDATE pull_requests
SET base_branch = $3, base_snapshot = $4, updated_at = now()
WHERE repo_id = $1
  AND state = 'open'
  AND base_branch = $2
  AND head_branch <> $3
RETURNING id, repo_id, number, title, body, author_id,
          head_branch, base_branch, head_snapshot, base_snapshot,
          state, merged_snapshot, merged_by, merged_at, created_at, updated_at;

-- name: InsertPRComment :one
INSERT INTO pr_comments (
    id, pr_id, author_id, body,
    snapshot_hash, file_path, anchor_kind, side, line_start, line_end, quote
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING created_at;

-- name: ListPRComments :many
SELECT c.id, c.pr_id, c.author_id, coalesce(u.handle, 'deleted') AS author_handle, c.body,
       c.snapshot_hash, c.file_path, c.anchor_kind, c.side, c.line_start, c.line_end, c.quote,
       c.created_at
FROM pr_comments c
LEFT JOIN users u ON u.id = c.author_id
WHERE c.pr_id = $1
ORDER BY c.created_at ASC
LIMIT 500;

-- name: GetPRCommentByID :one
SELECT c.id, c.pr_id, c.author_id, coalesce(u.handle, 'deleted') AS author_handle, c.body,
       c.snapshot_hash, c.file_path, c.anchor_kind, c.side, c.line_start, c.line_end, c.quote,
       c.created_at
FROM pr_comments c
LEFT JOIN users u ON u.id = c.author_id
WHERE c.pr_id = $1 AND c.id = $2;

-- name: UpdatePRComment :execrows
UPDATE pr_comments SET body = $3 WHERE pr_id = $1 AND id = $2;

-- name: DeletePRComment :execrows
DELETE FROM pr_comments WHERE pr_id = $1 AND id = $2;

-- name: InsertPRReview :one
INSERT INTO pr_reviews (id, pr_id, reviewer_id, state, body, snapshot_hash)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING created_at;

-- name: ListPRReviews :many
SELECT r.id, r.pr_id, r.reviewer_id, coalesce(u.handle, 'deleted') AS reviewer_handle,
       r.state, r.body, r.snapshot_hash, r.created_at
FROM pr_reviews r
LEFT JOIN users u ON u.id = r.reviewer_id
WHERE r.pr_id = $1
ORDER BY r.created_at ASC, r.id ASC
LIMIT 500;

-- name: ListBindingPRReviews :many
SELECT DISTINCT ON (r.reviewer_id)
       r.id, r.pr_id, r.reviewer_id, coalesce(u.handle, 'deleted') AS reviewer_handle,
       r.state, r.body, r.snapshot_hash, r.created_at
FROM pr_reviews r
JOIN users u ON u.id = r.reviewer_id
JOIN pull_requests p ON p.id = r.pr_id
JOIN repos rp ON rp.id = p.repo_id
WHERE p.repo_id = $1
  AND r.pr_id = $2
  AND r.state IN ('approved', 'changes_requested')
  AND u.suspended_at IS NULL
  AND r.reviewer_id IS NOT NULL
  AND r.reviewer_id <> coalesce(p.author_id, '')
  AND (
    rp.owner_id = u.id
    OR u.is_admin = TRUE
    OR EXISTS (
        SELECT 1 FROM repo_collaborators c
        WHERE c.repo_id = $1
          AND c.user_id = u.id
          AND c.role IN ('write', 'admin')
    )
  )
ORDER BY r.reviewer_id, r.created_at DESC, r.id DESC;

-- name: UpsertWaitlistRequest :one
INSERT INTO waitlist_requests (id, email, note, status)
VALUES ($1, $2, $3, 'pending')
ON CONFLICT (lower(email)) DO UPDATE
SET note = CASE WHEN waitlist_requests.status = 'pending' THEN EXCLUDED.note ELSE waitlist_requests.note END
RETURNING id, email, note, status, created_at, invited_at;

-- name: GetWaitlistRequest :one
SELECT id, email, note, status, created_at, invited_at
FROM waitlist_requests
WHERE id = $1;

-- name: ListWaitlistRequests :many
SELECT id, email, note, status, created_at, invited_at
FROM waitlist_requests
ORDER BY CASE status WHEN 'pending' THEN 0 ELSE 1 END, created_at DESC
LIMIT 500;

-- name: MarkWaitlistStatus :execrows
UPDATE waitlist_requests
SET status = $2,
    invited_at = CASE WHEN $2 = 'invited' THEN now() ELSE invited_at END
WHERE id = $1 AND status = 'pending';

-- name: WaitlistRequestExists :one
SELECT EXISTS(SELECT 1 FROM waitlist_requests WHERE id = $1);

-- name: MarkWaitlistInvited :one
UPDATE waitlist_requests
SET status = 'invited', invited_at = now()
WHERE id = $1 AND status = 'pending'
RETURNING id, email, note, status, created_at, invited_at;
