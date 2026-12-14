-- +goose Up
ALTER TABLE pr_comments
    ADD COLUMN snapshot_hash TEXT    NOT NULL DEFAULT '',
    ADD COLUMN file_path     TEXT    NOT NULL DEFAULT '',
    ADD COLUMN anchor_kind   TEXT    NOT NULL DEFAULT '',
    ADD COLUMN side          TEXT    NOT NULL DEFAULT '',
    ADD COLUMN line_start    INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN line_end      INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN quote         TEXT    NOT NULL DEFAULT '';

CREATE INDEX pr_comments_file_anchor_idx ON pr_comments (pr_id, file_path) WHERE file_path <> '';

-- +goose Down
DROP INDEX IF EXISTS pr_comments_file_anchor_idx;
ALTER TABLE pr_comments
    DROP COLUMN IF EXISTS quote,
    DROP COLUMN IF EXISTS line_end,
    DROP COLUMN IF EXISTS line_start,
    DROP COLUMN IF EXISTS side,
    DROP COLUMN IF EXISTS anchor_kind,
    DROP COLUMN IF EXISTS file_path,
    DROP COLUMN IF EXISTS snapshot_hash;
