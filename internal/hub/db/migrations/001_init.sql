-- +goose Up
-- Lean relational control-plane schema for hub.furl.sh.
-- All repository contents (packs, indexes, Prolly manifests, snapshots, refs,
-- push events, cached DiffReports, and OG cards) live directly in blob storage
-- (Cloudflare R2 / S3 / GCS) and are NEVER mirrored into Postgres.

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    handle        TEXT NOT NULL,
    email         TEXT,
    display_name  TEXT NOT NULL DEFAULT '',
    avatar_url    TEXT NOT NULL DEFAULT '',
    password_hash TEXT,
    github_id     BIGINT UNIQUE,
    github_login  TEXT,
    is_admin      BOOLEAN NOT NULL DEFAULT FALSE,
    invited_by    TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX users_handle_lower_uidx ON users (lower(handle));
CREATE UNIQUE INDEX users_email_lower_uidx  ON users (lower(email)) WHERE email IS NOT NULL AND email <> '';

CREATE TABLE invites (
    code        TEXT PRIMARY KEY,
    created_by  TEXT REFERENCES users(id) ON DELETE SET NULL,
    note        TEXT NOT NULL DEFAULT '',
    target_hint TEXT NOT NULL DEFAULT '',
    max_uses    INTEGER NOT NULL DEFAULT 1 CHECK (max_uses > 0),
    uses        INTEGER NOT NULL DEFAULT 0 CHECK (uses >= 0),
    expires_at  TIMESTAMPTZ,
    revoked_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE sessions (
    token_hash   TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    user_agent   TEXT NOT NULL DEFAULT '',
    expires_at   TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX sessions_user_id_idx    ON sessions (user_id);
CREATE INDEX sessions_expires_at_idx ON sessions (expires_at);

CREATE TABLE api_tokens (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name         TEXT NOT NULL,
    token_prefix TEXT NOT NULL,
    token_hash   TEXT NOT NULL UNIQUE,
    scopes       TEXT NOT NULL DEFAULT 'repo:write',
    last_used_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX api_tokens_user_id_idx ON api_tokens (user_id);

CREATE TABLE device_codes (
    device_code_hash TEXT PRIMARY KEY,
    user_code        TEXT NOT NULL UNIQUE,
    user_id          TEXT REFERENCES users(id) ON DELETE CASCADE,
    approved_at      TIMESTAMPTZ,
    consumed_at      TIMESTAMPTZ,
    expires_at       TIMESTAMPTZ NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX device_codes_expires_at_idx ON device_codes (expires_at);

CREATE TABLE repos (
    id                 TEXT PRIMARY KEY,
    owner_id           TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name               TEXT NOT NULL,
    description        TEXT NOT NULL DEFAULT '',
    visibility         TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('public', 'private')),
    storage_mode       TEXT NOT NULL DEFAULT 'managed' CHECK (storage_mode IN ('managed', 'byobs')),
    storage_prefix     TEXT NOT NULL DEFAULT '',
    storage_uri        TEXT NOT NULL DEFAULT '',
    storage_endpoint   TEXT NOT NULL DEFAULT '',
    storage_path_style BOOLEAN NOT NULL DEFAULT FALSE,
    default_branch     TEXT NOT NULL DEFAULT 'main',
    webhook_url        TEXT NOT NULL DEFAULT '',
    star_count         INTEGER NOT NULL DEFAULT 0 CHECK (star_count >= 0),
    logical_bytes      BIGINT NOT NULL DEFAULT 0 CHECK (logical_bytes >= 0),
    physical_bytes     BIGINT NOT NULL DEFAULT 0 CHECK (physical_bytes >= 0),
    last_push_at       TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX repos_owner_name_lower_uidx ON repos (owner_id, lower(name));
CREATE INDEX repos_visibility_stars_idx         ON repos (visibility, star_count DESC, updated_at DESC);

CREATE TABLE repo_collaborators (
    repo_id    TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role       TEXT NOT NULL CHECK (role IN ('read', 'write', 'admin')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, user_id)
);

CREATE INDEX repo_collaborators_user_id_idx ON repo_collaborators (user_id);

CREATE TABLE branch_rules (
    id               TEXT PRIMARY KEY,
    repo_id          TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    pattern          TEXT NOT NULL,
    require_pr       BOOLEAN NOT NULL DEFAULT TRUE,
    allow_force_push BOOLEAN NOT NULL DEFAULT FALSE,
    require_signed   BOOLEAN NOT NULL DEFAULT FALSE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (repo_id, pattern)
);

CREATE TABLE pull_requests (
    id              TEXT PRIMARY KEY,
    repo_id         TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    number          INTEGER NOT NULL,
    title           TEXT NOT NULL,
    body            TEXT NOT NULL DEFAULT '',
    author_id       TEXT REFERENCES users(id) ON DELETE SET NULL,
    head_branch     TEXT NOT NULL,
    base_branch     TEXT NOT NULL,
    head_snapshot   TEXT NOT NULL DEFAULT '',
    base_snapshot   TEXT NOT NULL DEFAULT '',
    state           TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'merged', 'closed')),
    merged_snapshot TEXT NOT NULL DEFAULT '',
    merged_by       TEXT REFERENCES users(id) ON DELETE SET NULL,
    merged_at       TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (repo_id, number)
);

CREATE INDEX pull_requests_repo_state_idx ON pull_requests (repo_id, state, number DESC);

CREATE TABLE pr_comments (
    id         TEXT PRIMARY KEY,
    pr_id      TEXT NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    author_id  TEXT REFERENCES users(id) ON DELETE SET NULL,
    body       TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX pr_comments_pr_id_idx ON pr_comments (pr_id, created_at ASC);

CREATE TABLE commit_statuses (
    id            TEXT PRIMARY KEY,
    repo_id       TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    snapshot_hash TEXT NOT NULL,
    context       TEXT NOT NULL,
    state         TEXT NOT NULL CHECK (state IN ('pending', 'success', 'failure', 'error')),
    description   TEXT NOT NULL DEFAULT '',
    target_url    TEXT NOT NULL DEFAULT '',
    creator_id    TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (repo_id, snapshot_hash, context)
);

CREATE INDEX commit_statuses_lookup_idx ON commit_statuses (repo_id, snapshot_hash);

CREATE TABLE stars (
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    repo_id    TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, repo_id)
);

CREATE INDEX stars_repo_id_idx ON stars (repo_id);

CREATE TABLE shared_diffs (
    short_id   TEXT PRIMARY KEY,
    blob_key   TEXT NOT NULL,
    title      TEXT NOT NULL DEFAULT '',
    created_by TEXT REFERENCES users(id) ON DELETE SET NULL,
    expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE IF EXISTS shared_diffs;
DROP TABLE IF EXISTS stars;
DROP TABLE IF EXISTS commit_statuses;
DROP TABLE IF EXISTS pr_comments;
DROP TABLE IF EXISTS pull_requests;
DROP TABLE IF EXISTS branch_rules;
DROP TABLE IF EXISTS repo_collaborators;
DROP TABLE IF EXISTS repos;
DROP TABLE IF EXISTS device_codes;
DROP TABLE IF EXISTS api_tokens;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS invites;
DROP TABLE IF EXISTS users;
