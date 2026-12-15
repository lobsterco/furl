-- +goose Up
ALTER TABLE repos ADD COLUMN webhook_secret TEXT NOT NULL DEFAULT '';

CREATE TABLE webhook_deliveries (
    id               TEXT PRIMARY KEY,
    repo_id          TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    event_type       TEXT NOT NULL CHECK (event_type IN ('push', 'pull_request', 'pull_request_comment', 'commit_status')),
    target_url       TEXT NOT NULL,
    payload_json     TEXT NOT NULL,
    status_code      INTEGER NOT NULL DEFAULT 0,
    response_excerpt TEXT NOT NULL DEFAULT '',
    error_text       TEXT NOT NULL DEFAULT '',
    duration_ms      BIGINT NOT NULL DEFAULT 0,
    delivered_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX webhook_deliveries_repo_delivered_idx ON webhook_deliveries (repo_id, delivered_at DESC);

-- +goose Down
DROP TABLE IF EXISTS webhook_deliveries;
ALTER TABLE repos DROP COLUMN IF EXISTS webhook_secret;
