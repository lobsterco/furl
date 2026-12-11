-- +goose Up
CREATE TABLE plugins (
    slug           TEXT PRIMARY KEY,
    name           TEXT NOT NULL,
    summary        TEXT NOT NULL,
    description    TEXT NOT NULL DEFAULT '',
    author         TEXT NOT NULL,
    repo_url       TEXT NOT NULL DEFAULT '',
    homepage_url   TEXT NOT NULL DEFAULT '',
    install_cmd    TEXT NOT NULL DEFAULT '',
    diff_toml      TEXT NOT NULL DEFAULT '',
    sample_output  TEXT NOT NULL DEFAULT '',
    category       TEXT NOT NULL DEFAULT 'data',
    extensions     TEXT[] NOT NULL DEFAULT '{}',
    tags           TEXT[] NOT NULL DEFAULT '{}',
    version        TEXT NOT NULL DEFAULT '0.1.0',
    builtin        BOOLEAN NOT NULL DEFAULT FALSE,
    verified       BOOLEAN NOT NULL DEFAULT FALSE,
    featured       BOOLEAN NOT NULL DEFAULT FALSE,
    downloads      BIGINT NOT NULL DEFAULT 0,
    stars          INTEGER NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    search_vec     TSVECTOR GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(name, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(slug, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(summary, '')), 'B') ||
        setweight(to_tsvector('english', coalesce(description, '')), 'C') ||
        setweight(to_tsvector('english', coalesce(author, '')), 'C')
    ) STORED
);

CREATE INDEX idx_plugins_search_vec ON plugins USING GIN (search_vec);
CREATE INDEX idx_plugins_extensions ON plugins USING GIN (extensions);
CREATE INDEX idx_plugins_category ON plugins (category);
CREATE INDEX idx_plugins_downloads ON plugins (downloads DESC);

-- +goose Down
DROP TABLE IF EXISTS plugins;
