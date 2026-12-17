-- name: InsertWebhookDelivery :one
INSERT INTO webhook_deliveries (
    id, repo_id, integration_id, kind, event_type, target_url, payload_json,
    status_code, response_excerpt, error_text, duration_ms
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING delivered_at;

-- name: ListWebhookDeliveries :many
SELECT id, repo_id, coalesce(integration_id, '') AS integration_id, kind, event_type, target_url,
       payload_json, status_code, response_excerpt, error_text, duration_ms, delivered_at
FROM webhook_deliveries
WHERE repo_id = $1
ORDER BY delivered_at DESC, id DESC
LIMIT $2;

-- name: GetWebhookDelivery :one
SELECT id, repo_id, coalesce(integration_id, '') AS integration_id, kind, event_type, target_url,
       payload_json, status_code, response_excerpt, error_text, duration_ms, delivered_at
FROM webhook_deliveries
WHERE repo_id = $1 AND id = $2;

-- name: ListRepoIntegrations :many
SELECT id, repo_id, kind, name, target_url, secret_enc, events, branch_filter, enabled, created_at, updated_at
FROM repo_integrations
WHERE repo_id = $1
ORDER BY created_at ASC, id ASC;

-- name: GetRepoIntegration :one
SELECT id, repo_id, kind, name, target_url, secret_enc, events, branch_filter, enabled, created_at, updated_at
FROM repo_integrations
WHERE repo_id = $1 AND id = $2;

-- name: InsertRepoIntegration :one
INSERT INTO repo_integrations (id, repo_id, kind, name, target_url, secret_enc, events, branch_filter, enabled)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING created_at, updated_at;

-- name: DeleteRepoIntegration :execrows
DELETE FROM repo_integrations WHERE repo_id = $1 AND id = $2;

-- name: ToggleRepoIntegration :execrows
UPDATE repo_integrations SET enabled = $3, updated_at = now()
WHERE repo_id = $1 AND id = $2;

-- name: InsertSlackOAuthFlow :one
INSERT INTO slack_oauth_flows (
    id, repo_id, user_id, mode, name, events, branch_filter, send_test, state_hash, expires_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING created_at;

-- name: GetSlackOAuthFlow :one
SELECT id, repo_id, user_id, mode, name, events, branch_filter, send_test, state_hash,
       status, integration_id, channel_name, team_name, error_text, expires_at, created_at
FROM slack_oauth_flows
WHERE id = $1;

-- name: SetSlackOAuthFlowState :execrows
UPDATE slack_oauth_flows
SET state_hash = $2
WHERE id = $1 AND status = 'pending' AND expires_at > now();

-- name: ClaimSlackOAuthFlow :execrows
UPDATE slack_oauth_flows
SET status = 'completing', state_hash = ''
WHERE id = $1 AND status = 'pending' AND state_hash = $2 AND expires_at > now();

-- name: CompleteSlackOAuthFlow :execrows
UPDATE slack_oauth_flows
SET status = 'completed', integration_id = $2, channel_name = $3, team_name = $4, error_text = ''
WHERE id = $1 AND status = 'completing';

-- name: FailSlackOAuthFlow :execrows
UPDATE slack_oauth_flows
SET status = 'failed', error_text = $2, state_hash = ''
WHERE id = $1 AND status IN ('pending', 'completing');

-- name: GetRepoLinearIntegration :one
SELECT repo_id, workspace_slug, team_keys, api_key_enc,
       auto_attach_pr, transition_on_open, transition_on_merge, only_closing_words,
       last_sync_status, last_sync_at, created_at, updated_at
FROM repo_linear_integrations
WHERE repo_id = $1;

-- name: UpsertRepoLinearIntegration :one
INSERT INTO repo_linear_integrations (
    repo_id, workspace_slug, team_keys, api_key_enc,
    auto_attach_pr, transition_on_open, transition_on_merge, only_closing_words
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (repo_id) DO UPDATE SET
    workspace_slug = EXCLUDED.workspace_slug,
    team_keys = EXCLUDED.team_keys,
    api_key_enc = EXCLUDED.api_key_enc,
    auto_attach_pr = EXCLUDED.auto_attach_pr,
    transition_on_open = EXCLUDED.transition_on_open,
    transition_on_merge = EXCLUDED.transition_on_merge,
    only_closing_words = EXCLUDED.only_closing_words,
    updated_at = now()
RETURNING repo_id, workspace_slug, team_keys, api_key_enc,
          auto_attach_pr, transition_on_open, transition_on_merge, only_closing_words,
          last_sync_status, last_sync_at, created_at, updated_at;

-- name: UpdateLinearSyncStatus :exec
UPDATE repo_linear_integrations
SET last_sync_status = $2, last_sync_at = now(), updated_at = now()
WHERE repo_id = $1;

-- name: DeleteRepoLinearIntegration :exec
DELETE FROM repo_linear_integrations WHERE repo_id = $1;
