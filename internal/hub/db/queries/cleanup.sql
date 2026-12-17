-- name: PurgeExpiredRecords :one
WITH deleted_sessions AS (
    DELETE FROM sessions WHERE expires_at < now() RETURNING 1
),
deleted_email_tokens AS (
    DELETE FROM email_tokens WHERE expires_at < now() RETURNING 1
),
deleted_device_codes AS (
    DELETE FROM device_codes WHERE expires_at < now() RETURNING 1
),
deleted_shared_diffs AS (
    DELETE FROM shared_diffs WHERE expires_at IS NOT NULL AND expires_at < now() RETURNING 1
),
deleted_slack_oauth_flows AS (
    DELETE FROM slack_oauth_flows WHERE expires_at < now() RETURNING 1
)
SELECT (
    (SELECT count(*) FROM deleted_sessions)
    + (SELECT count(*) FROM deleted_email_tokens)
    + (SELECT count(*) FROM deleted_device_codes)
    + (SELECT count(*) FROM deleted_shared_diffs)
    + (SELECT count(*) FROM deleted_slack_oauth_flows)
)::bigint AS deleted;
