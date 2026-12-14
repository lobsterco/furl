package db

import (
	"context"
	"strings"
)

// CreateSharedDiff records metadata for a shared diff. The report payload and
// image assets live in blob storage under BlobKey's prefix; only the short ID,
// blob pointer, optional owner, and expiry live in Postgres.
func (s *Store) CreateSharedDiff(ctx context.Context, sd SharedDiff) (*SharedDiff, error) {
	sd.ShortID = strings.TrimSpace(sd.ShortID)
	sd.BlobKey = strings.TrimSpace(sd.BlobKey)
	if sd.ShortID == "" || sd.BlobKey == "" {
		return nil, ErrInvalidInput
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO shared_diffs (short_id, blob_key, title, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at
	`, sd.ShortID, sd.BlobKey, sd.Title, nullString(sd.CreatedBy), sd.ExpiresAt).Scan(&sd.CreatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &sd, nil
}

// GetSharedDiff fetches shared diff metadata by short ID.
func (s *Store) GetSharedDiff(ctx context.Context, shortID string) (*SharedDiff, error) {
	shortID = strings.TrimSpace(shortID)
	if shortID == "" {
		return nil, ErrNotFound
	}
	var (
		sd        SharedDiff
		createdBy *string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT short_id, blob_key, title, created_by, expires_at, created_at
		FROM shared_diffs
		WHERE short_id = $1
	`, shortID).Scan(&sd.ShortID, &sd.BlobKey, &sd.Title, &createdBy, &sd.ExpiresAt, &sd.CreatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	sd.CreatedBy = derefString(createdBy)
	return &sd, nil
}
