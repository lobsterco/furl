package db

import (
	"context"
	"strings"

	"github.com/lobsterco/furl/internal/hub/db/sqlcdb"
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
	createdAt, err := s.q().InsertSharedDiff(ctx, sqlcdb.InsertSharedDiffParams{
		ShortID:   sd.ShortID,
		BlobKey:   sd.BlobKey,
		Title:     sd.Title,
		CreatedBy: nullString(sd.CreatedBy),
		ExpiresAt: pgTime(sd.ExpiresAt),
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	sd.CreatedAt = createdAt
	return &sd, nil
}

// GetSharedDiff fetches shared diff metadata by short ID.
func (s *Store) GetSharedDiff(ctx context.Context, shortID string) (*SharedDiff, error) {
	shortID = strings.TrimSpace(shortID)
	if shortID == "" {
		return nil, ErrNotFound
	}
	row, err := s.q().GetSharedDiff(ctx, shortID)
	if err != nil {
		return nil, mapPGError(err)
	}
	sd := SharedDiff{
		ShortID:   row.ShortID,
		BlobKey:   row.BlobKey,
		Title:     row.Title,
		CreatedBy: derefString(row.CreatedBy),
		ExpiresAt: timePtr(row.ExpiresAt),
		CreatedAt: row.CreatedAt,
	}
	return &sd, nil
}
