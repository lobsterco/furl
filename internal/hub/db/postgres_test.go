package db_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
)

func TestPostgresControlPlane(t *testing.T) {
	st := db.OpenTestDB(t)
	ctx := context.Background()

	// 1. Bootstrap admin user.
	admin, err := st.CreateUser(ctx, db.CreateUserParams{
		Handle:       "taylor",
		Email:        "taylor@example.com",
		DisplayName:  "Taylor",
		PasswordHash: "argon2id$dummy",
		IsAdmin:      true,
	})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}

	// 2. Invite-gated registration (single use).
	inv, err := st.CreateInvite(ctx, db.Invite{
		CreatedBy: admin.ID,
		Note:      "reef teammate",
		MaxUses:   1,
	})
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}

	alice, err := st.CreateUser(ctx, db.CreateUserParams{
		Handle:       "alice",
		Email:        "alice@example.com",
		PasswordHash: "argon2id$alice",
		InviteCode:   inv.Code,
	})
	if err != nil {
		t.Fatalf("CreateUser with invite: %v", err)
	}
	if alice.InvitedBy != admin.ID {
		t.Fatalf("InvitedBy = %q, want %q", alice.InvitedBy, admin.ID)
	}

	// Second use of single-use invite must fail.
	_, err = st.CreateUser(ctx, db.CreateUserParams{
		Handle:     "bob",
		InviteCode: inv.Code,
	})
	if !errors.Is(err, db.ErrInvalidInvite) {
		t.Fatalf("expected ErrInvalidInvite on exhausted invite, got %v", err)
	}

	// 3. Device code flow: pending -> approve -> consume once -> not found.
	if err := st.CreateDeviceCode(ctx, "devhash1", "ABCD-1234", time.Now().Add(5*time.Minute)); err != nil {
		t.Fatalf("CreateDeviceCode: %v", err)
	}
	if _, approved, err := st.ConsumeApprovedDeviceCode(ctx, "devhash1"); err != nil || approved {
		t.Fatalf("expected pending device code, got approved=%v err=%v", approved, err)
	}
	if err := st.ApproveDeviceCode(ctx, "abcd-1234", alice.ID); err != nil {
		t.Fatalf("ApproveDeviceCode: %v", err)
	}
	uid, approved, err := st.ConsumeApprovedDeviceCode(ctx, "devhash1")
	if err != nil || !approved || uid != alice.ID {
		t.Fatalf("ConsumeApprovedDeviceCode = (%q, %v, %v), want (%q, true, nil)", uid, approved, err, alice.ID)
	}
	if _, _, err := st.ConsumeApprovedDeviceCode(ctx, "devhash1"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("re-consuming device code should return ErrNotFound, got %v", err)
	}

	// 4. Repos, collaborators, branch rules, stars, and commit statuses.
	repo, err := st.CreateRepo(ctx, db.Repo{
		OwnerID:     admin.ID,
		Name:        "reef",
		Description: "Reef MVP",
		Visibility:  "private",
		StorageMode: "managed",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if role, err := st.EffectiveRole(ctx, repo, alice); err != nil || role != "" {
		t.Fatalf("private repo role before collaborator = (%q, %v)", role, err)
	}
	if err := st.UpsertCollaborator(ctx, repo.ID, alice.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator: %v", err)
	}
	if role, err := st.EffectiveRole(ctx, repo, alice); err != nil || role != "write" {
		t.Fatalf("private repo role after collaborator = (%q, %v)", role, err)
	}

	rule, err := st.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:         repo.ID,
		Pattern:        "main",
		RequirePR:      true,
		AllowForcePush: false,
	})
	if err != nil || !rule.RequirePR {
		t.Fatalf("UpsertBranchRule: %+v, err=%v", rule, err)
	}

	starred, cnt, err := st.ToggleStar(ctx, alice.ID, repo.ID)
	if err != nil || !starred || cnt != 1 {
		t.Fatalf("ToggleStar(1) = (%v, %d, %v)", starred, cnt, err)
	}
	starred, cnt, err = st.ToggleStar(ctx, alice.ID, repo.ID)
	if err != nil || starred || cnt != 0 {
		t.Fatalf("ToggleStar(2) = (%v, %d, %v)", starred, cnt, err)
	}

	if _, err := st.UpsertCommitStatus(ctx, db.CommitStatus{
		RepoID:       repo.ID,
		SnapshotHash: "abcdef123456",
		Context:      "ci/go-test",
		State:        "success",
		Description:  "all 42 tests passed",
	}); err != nil {
		t.Fatalf("UpsertCommitStatus: %v", err)
	}
	statuses, err := st.ListCommitStatuses(ctx, repo.ID, "abcdef123456")
	if err != nil || len(statuses) != 1 || statuses[0].State != "success" {
		t.Fatalf("ListCommitStatuses = (%+v, %v)", statuses, err)
	}
}
