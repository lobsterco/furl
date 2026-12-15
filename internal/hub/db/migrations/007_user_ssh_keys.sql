-- +goose Up
CREATE TABLE user_ssh_keys (
    id          TEXT PRIMARY KEY,
    user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title       TEXT NOT NULL,
    public_key  TEXT NOT NULL,
    fingerprint TEXT NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX user_ssh_keys_user_id_idx ON user_ssh_keys (user_id, created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS user_ssh_keys;
