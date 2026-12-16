package db_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
)

func TestPurgeExpiredRecords(t *testing.T) {
	st := db.OpenTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	user, err := st.CreateUser(ctx, db.CreateUserParams{
		Handle:       "purger",
		Email:        "purger@example.com",
		PasswordHash: "argon2id$dummy",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Expired rows across every purgeable table.
	if err := st.CreateSession(ctx, "expired-session", user.ID, "ua", now.Add(-time.Hour)); err != nil {
		t.Fatalf("CreateSession expired: %v", err)
	}
	if err := st.CreateEmailToken(ctx, "expired-email", user.ID, user.Email, "verify_email", now.Add(-time.Hour)); err != nil {
		t.Fatalf("CreateEmailToken expired: %v", err)
	}
	if err := st.CreateDeviceCode(ctx, "expired-device", "EXPD-0001", now.Add(-time.Hour)); err != nil {
		t.Fatalf("CreateDeviceCode expired: %v", err)
	}
	expiredExpiry := now.Add(-time.Hour)
	if _, err := st.CreateSharedDiff(ctx, db.SharedDiff{
		ShortID:   "expired-diff",
		BlobKey:   "diffs/expired",
		CreatedBy: user.ID,
		ExpiresAt: &expiredExpiry,
	}); err != nil {
		t.Fatalf("CreateSharedDiff expired: %v", err)
	}

	// Active rows that must survive the purge.
	if err := st.CreateSession(ctx, "active-session", user.ID, "ua", now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession active: %v", err)
	}
	if err := st.CreateEmailToken(ctx, "active-email", user.ID, user.Email, "reset_password", now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateEmailToken active: %v", err)
	}
	if err := st.CreateDeviceCode(ctx, "active-device", "ACTV-0001", now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateDeviceCode active: %v", err)
	}
	activeExpiry := now.Add(time.Hour)
	if _, err := st.CreateSharedDiff(ctx, db.SharedDiff{
		ShortID:   "active-diff",
		BlobKey:   "diffs/active",
		CreatedBy: user.ID,
		ExpiresAt: &activeExpiry,
	}); err != nil {
		t.Fatalf("CreateSharedDiff active: %v", err)
	}
	if _, err := st.CreateSharedDiff(ctx, db.SharedDiff{
		ShortID: "permanent-diff",
		BlobKey: "diffs/permanent",
	}); err != nil {
		t.Fatalf("CreateSharedDiff permanent: %v", err)
	}

	deleted, err := st.PurgeExpiredRecords(ctx)
	if err != nil {
		t.Fatalf("PurgeExpiredRecords: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("PurgeExpiredRecords deleted = %d, want 4", deleted)
	}

	if _, err := st.GetUserBySessionHash(ctx, "expired-session"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expired session should be purged, got err=%v", err)
	}
	if u, err := st.GetUserBySessionHash(ctx, "active-session"); err != nil || u.ID != user.ID {
		t.Fatalf("active session = (%v, %v), want user %q", u, err, user.ID)
	}

	if _, _, err := st.PeekEmailToken(ctx, "expired-email", "verify_email"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expired email token should be purged, got err=%v", err)
	}
	if uid, email, err := st.PeekEmailToken(ctx, "active-email", "reset_password"); err != nil || uid != user.ID || email != user.Email {
		t.Fatalf("active email token = (%q, %q, %v), want (%q, %q, nil)", uid, email, err, user.ID, user.Email)
	}

	if _, _, err := st.ConsumeApprovedDeviceCode(ctx, "expired-device"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expired device code should be purged, got err=%v", err)
	}
	if _, approved, err := st.ConsumeApprovedDeviceCode(ctx, "active-device"); err != nil || approved {
		t.Fatalf("active device code = (approved=%v, err=%v), want pending code", approved, err)
	}

	if _, err := st.GetSharedDiff(ctx, "expired-diff"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expired shared diff should be purged, got err=%v", err)
	}
	if sd, err := st.GetSharedDiff(ctx, "active-diff"); err != nil || sd.BlobKey != "diffs/active" {
		t.Fatalf("active shared diff = (%+v, %v)", sd, err)
	}
	if sd, err := st.GetSharedDiff(ctx, "permanent-diff"); err != nil || sd.ExpiresAt != nil {
		t.Fatalf("permanent shared diff = (%+v, %v)", sd, err)
	}

	deleted, err = st.PurgeExpiredRecords(ctx)
	if err != nil {
		t.Fatalf("second PurgeExpiredRecords: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("second PurgeExpiredRecords deleted = %d, want 0", deleted)
	}
}
