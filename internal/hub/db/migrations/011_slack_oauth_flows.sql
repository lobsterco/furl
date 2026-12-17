-- +goose Up
CREATE TABLE IF NOT EXISTS slack_oauth_flows (
    id             TEXT PRIMARY KEY,
    repo_id        TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    user_id        TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    mode           TEXT NOT NULL DEFAULT 'web',
    name           TEXT NOT NULL DEFAULT '',
    events         TEXT[] NOT NULL DEFAULT ARRAY['push','pull_request','pull_request_comment','commit_status'],
    branch_filter  TEXT NOT NULL DEFAULT '',
    send_test      BOOLEAN NOT NULL DEFAULT TRUE,
    state_hash     TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'pending',
    integration_id TEXT NOT NULL DEFAULT '',
    channel_name   TEXT NOT NULL DEFAULT '',
    team_name      TEXT NOT NULL DEFAULT '',
    error_text     TEXT NOT NULL DEFAULT '',
    expires_at     TIMESTAMPTZ NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_slack_oauth_flows_expires_at
    ON slack_oauth_flows (expires_at);

-- +goose Down
DROP TABLE IF EXISTS slack_oauth_flows;
