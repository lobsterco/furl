-- name: ListPlugins :many
SELECT
    slug, name, summary, description, author, repo_url, homepage_url,
    install_cmd, diff_toml, sample_output, category, extensions, tags,
    version, builtin, verified, featured, downloads, stars, created_at, updated_at
FROM plugins
WHERE
    (sqlc.arg(category)::text = '' OR category = sqlc.arg(category)::text)
    AND (
        sqlc.arg(origin)::text = ''
        OR (sqlc.arg(origin)::text = 'builtin' AND builtin = TRUE)
        OR (sqlc.arg(origin)::text = 'community' AND builtin = FALSE)
    )
    AND (sqlc.arg(extension)::text = '' OR sqlc.arg(extension)::text = ANY(extensions))
    AND (
        sqlc.arg(query)::text = ''
        OR search_vec @@ websearch_to_tsquery('english', sqlc.arg(query)::text)
        OR strpos(lower(slug), lower(sqlc.arg(query)::text)) > 0
        OR strpos(lower(name), lower(sqlc.arg(query)::text)) > 0
        OR strpos(lower(summary), lower(sqlc.arg(query)::text)) > 0
        OR EXISTS (SELECT 1 FROM unnest(extensions) e WHERE strpos(lower(e), lower(sqlc.arg(query)::text)) > 0)
        OR EXISTS (SELECT 1 FROM unnest(tags) t WHERE strpos(lower(t), lower(sqlc.arg(query)::text)) > 0)
    )
ORDER BY
    CASE WHEN sqlc.arg(sort_by)::text = 'downloads' THEN downloads END DESC NULLS LAST,
    CASE WHEN sqlc.arg(sort_by)::text = 'newest' THEN created_at END DESC NULLS LAST,
    featured DESC,
    builtin DESC,
    downloads DESC,
    slug ASC;

-- name: GetPlugin :one
SELECT
    slug, name, summary, description, author, repo_url, homepage_url,
    install_cmd, diff_toml, sample_output, category, extensions, tags,
    version, builtin, verified, featured, downloads, stars, created_at, updated_at
FROM plugins
WHERE slug = $1;

-- name: InsertPlugin :exec
INSERT INTO plugins (
    slug, name, summary, description, author, repo_url, homepage_url,
    install_cmd, diff_toml, sample_output, category, extensions, tags,
    version, builtin, verified, featured, downloads, stars, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7,
    $8, $9, $10, $11, $12, $13,
    $14, $15, $16, $17, $18, $19, $20, $21
);

-- name: SeedPlugin :exec
INSERT INTO plugins (
    slug, name, summary, description, author, repo_url, homepage_url,
    install_cmd, diff_toml, sample_output, category, extensions, tags,
    version, builtin, verified, featured, downloads, stars, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7,
    $8, $9, $10, $11, $12, $13,
    $14, $15, $16, $17, $18, $19, $20, $21
)
ON CONFLICT (slug) DO NOTHING;

-- name: DeletePlugin :exec
DELETE FROM plugins WHERE slug = $1;
