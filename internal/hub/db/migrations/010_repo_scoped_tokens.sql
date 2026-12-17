-- +goose Up
ALTER TABLE api_tokens
    ADD COLUMN IF NOT EXISTS repo_id TEXT REFERENCES repos(id) ON DELETE CASCADE;

CREATE INDEX IF NOT EXISTS idx_api_tokens_repo_id
    ON api_tokens (repo_id)
    WHERE repo_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_api_tokens_repo_id;
ALTER TABLE api_tokens DROP COLUMN IF EXISTS repo_id;
