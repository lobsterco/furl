-- +goose Up
ALTER TABLE branch_rules
    ADD COLUMN IF NOT EXISTS required_checks TEXT[] NOT NULL DEFAULT '{}';

CREATE INDEX IF NOT EXISTS commit_statuses_repo_context_idx
    ON commit_statuses (repo_id, context);

-- +goose Down
DROP INDEX IF EXISTS commit_statuses_repo_context_idx;
ALTER TABLE branch_rules DROP COLUMN IF EXISTS required_checks;
