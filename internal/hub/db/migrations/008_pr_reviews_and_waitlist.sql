-- +goose Up
ALTER TABLE branch_rules
    ADD COLUMN required_approvals INTEGER NOT NULL DEFAULT 0 CHECK (required_approvals >= 0);

CREATE TABLE pr_reviews (
    id            TEXT PRIMARY KEY,
    pr_id         TEXT NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    reviewer_id   TEXT REFERENCES users(id) ON DELETE SET NULL,
    state         TEXT NOT NULL CHECK (state IN ('approved', 'changes_requested', 'commented')),
    body          TEXT NOT NULL DEFAULT '',
    snapshot_hash TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX pr_reviews_pr_id_idx ON pr_reviews (pr_id, created_at ASC);

CREATE TABLE waitlist_requests (
    id         TEXT PRIMARY KEY,
    email      TEXT NOT NULL,
    note       TEXT NOT NULL DEFAULT '',
    status     TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'invited', 'dismissed')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    invited_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX waitlist_requests_email_lower_idx ON waitlist_requests (lower(email));

-- +goose Down
DROP TABLE IF EXISTS waitlist_requests;
DROP TABLE IF EXISTS pr_reviews;
ALTER TABLE branch_rules DROP COLUMN IF EXISTS required_approvals;
