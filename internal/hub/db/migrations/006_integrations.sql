-- +goose Up
CREATE TABLE repo_integrations (
    id            TEXT PRIMARY KEY,
    repo_id       TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL CHECK (kind IN ('slack', 'webhook')),
    name          TEXT NOT NULL DEFAULT '',
    target_url    TEXT NOT NULL,
    secret_enc    TEXT NOT NULL DEFAULT '',
    events        TEXT[] NOT NULL DEFAULT ARRAY['push','pull_request','pull_request_comment','commit_status'],
    branch_filter TEXT NOT NULL DEFAULT '',
    enabled       BOOLEAN NOT NULL DEFAULT true,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX repo_integrations_repo_created_idx ON repo_integrations (repo_id, created_at ASC);

CREATE TABLE repo_linear_integrations (
    repo_id             TEXT PRIMARY KEY REFERENCES repos(id) ON DELETE CASCADE,
    workspace_slug      TEXT NOT NULL DEFAULT '',
    team_keys           TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[],
    api_key_enc         TEXT NOT NULL DEFAULT '',
    auto_attach_pr      BOOLEAN NOT NULL DEFAULT true,
    transition_on_open  BOOLEAN NOT NULL DEFAULT true,
    transition_on_merge BOOLEAN NOT NULL DEFAULT true,
    only_closing_words  BOOLEAN NOT NULL DEFAULT false,
    last_sync_status    TEXT NOT NULL DEFAULT '',
    last_sync_at        TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE webhook_deliveries
    ADD COLUMN IF NOT EXISTS integration_id TEXT REFERENCES repo_integrations(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'webhook';

ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS webhook_deliveries_event_type_check;
ALTER TABLE webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_event_type_check
    CHECK (event_type IN ('push', 'pull_request', 'pull_request_comment', 'commit_status', 'test'));

-- +goose Down
DELETE FROM webhook_deliveries WHERE event_type = 'test';
ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS webhook_deliveries_event_type_check;
ALTER TABLE webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_event_type_check
    CHECK (event_type IN ('push', 'pull_request', 'pull_request_comment', 'commit_status'));
ALTER TABLE webhook_deliveries DROP COLUMN IF EXISTS kind;
ALTER TABLE webhook_deliveries DROP COLUMN IF EXISTS integration_id;
DROP TABLE IF EXISTS repo_linear_integrations;
DROP TABLE IF EXISTS repo_integrations;
