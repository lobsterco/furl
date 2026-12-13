package hub

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

func TestTryAutoLinkGitHubByVerifiedEmail(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "gh-link-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("autolink-test-secret-key-32bytes!"),
		InviteOnly:   true,
		AdminEmails:  []string{"fivetentaylor@gmail.com"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	pwHash, _ := HashPassword("strongpass123")

	// 1. Existing verified user auto-links cleanly & gets promoted when ghIsAdmin=true.
	verifiedUser, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "taylor",
		Email:         "fivetentaylor@gmail.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser verified: %v", err)
	}
	linked, err := srv.tryAutoLinkGitHubByVerifiedEmail(ctx, 4242, "taylorsather", "https://avatars.example/t", []string{"fivetentaylor@gmail.com"}, true)
	if err != nil || linked == nil || linked.ID != verifiedUser.ID || !linked.IsAdmin {
		t.Fatalf("auto-link verified = (%+v, %v), want linked admin %s", linked, err, verifiedUser.ID)
	}
	byGH, err := pg.GetUserByGitHubID(ctx, 4242)
	if err != nil || byGH.ID != verifiedUser.ID || !byGH.IsAdmin {
		t.Fatalf("GetUserByGitHubID after link = (%+v, %v)", byGH, err)
	}

	// 2. Different GitHub ID targeting the already-linked email must be rejected.
	if u2, err := srv.tryAutoLinkGitHubByVerifiedEmail(ctx, 9999, "othergh", "", []string{"fivetentaylor@gmail.com"}, false); err == nil || u2 != nil {
		t.Fatalf("expected conflict for different GitHub ID, got (%+v, %v)", u2, err)
	}

	// 3. Existing UNVERIFIED user must NOT be auto-linked (prevents pre-registration hijack).
	if _, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "unverified",
		Email:         "unv@example.com",
		EmailVerified: false,
		PasswordHash:  pwHash,
	}); err != nil {
		t.Fatalf("CreateUser unverified: %v", err)
	}
	if u3, err := srv.tryAutoLinkGitHubByVerifiedEmail(ctx, 7777, "unvgh", "", []string{"unv@example.com"}, false); err == nil || u3 != nil {
		t.Fatalf("expected refusal for unverified Hub account, got (%+v, %v)", u3, err)
	}
}
