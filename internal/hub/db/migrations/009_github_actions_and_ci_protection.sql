-- +goose Up
ALTER TABLE repo_integrations DROP CONSTRAINT IF EXISTS repo_integrations_kind_check;
ALTER TABLE repo_integrations
    ADD CONSTRAINT repo_integrations_kind_check
    CHECK (kind IN ('slack', 'webhook', 'github_actions'));

ALTER TABLE branch_rules
    ADD COLUMN IF NOT EXISTS require_ci BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE branch_rules DROP COLUMN IF EXISTS require_ci;
DELETE FROM repo_integrations WHERE kind = 'github_actions';
ALTER TABLE repo_integrations DROP CONSTRAINT IF EXISTS repo_integrations_kind_check;
ALTER TABLE repo_integrations
    ADD CONSTRAINT repo_integrations_kind_check
    CHECK (kind IN ('slack', 'webhook'));
