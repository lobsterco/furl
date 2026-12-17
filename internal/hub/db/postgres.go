package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/lobsterco/furl/internal/hub/db/sqlcdb"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store wraps a pgx connection pool for the furl Hub control plane.
type Store struct {
	pool    *pgxpool.Pool
	queries *sqlcdb.Queries
}

// Connect connects to Postgres and verifies connectivity WITHOUT running schema
// migrations or executing any DDL. Production server instances use Connect +
// CheckSchema so cold starts and horizontal scaling never race on DDL locks;
// schema updates are applied ahead of rollout via `furl-hub migrate`.
func Connect(ctx context.Context, databaseURL string) (*Store, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, fmt.Errorf("hub db: DATABASE_URL is required")
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("hub db: parse database url: %w", err)
	}
	maxConns := 5
	if raw := strings.TrimSpace(os.Getenv("HUB_DB_MAX_CONNS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			maxConns = n
		}
	}
	cfg.MaxConns = int32(maxConns)
	cfg.MinConns = 1
	cfg.MaxConnLifetime = 30 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("hub db: connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("hub db: ping: %w", err)
	}
	return &Store{pool: pool, queries: sqlcdb.New(pool)}, nil
}

// Open connects to Postgres and applies embedded Goose migrations. Used by
// `furl-hub migrate`, `furl-hub seed`, `HUB_AUTO_MIGRATE=true`, and tests.
func Open(ctx context.Context, databaseURL string) (*Store, error) {
	st, err := Connect(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	if err := Migrate(ctx, st.pool); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// Migrate applies embedded Goose migrations up to the latest version using an
// isolated provider instance (safe for concurrent tests).
func (s *Store) Migrate(ctx context.Context) error {
	return Migrate(ctx, s.pool)
}

// Migrate runs embedded Goose migrations up to the latest version using an
// isolated provider instance (safe for concurrent tests).
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()

	subFS, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("hub db: migrations fs: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, subFS)
	if err != nil {
		return fmt.Errorf("hub db: goose provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("hub db: migrate: %w", err)
	}
	return nil
}

// embeddedMigrationVersions returns sorted Goose version IDs embedded in
// migrations/*.sql without touching any database.
func embeddedMigrationVersions() ([]int64, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("hub db: list embedded migrations: %w", err)
	}
	versions := make([]int64, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(e.Name(), "_")
		if !ok {
			return nil, fmt.Errorf("hub db: invalid migration filename %q", e.Name())
		}
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("hub db: invalid migration version in %q", e.Name())
		}
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	return versions, nil
}

// CheckSchema performs a strictly read-only verification that every migration
// embedded in this binary has been applied to Postgres. It executes zero DDL
// and tolerates newer applied versions so rolling deployments and rollbacks
// continue serving cleanly.
func (s *Store) CheckSchema(ctx context.Context) error {
	expected, err := embeddedMigrationVersions()
	if err != nil {
		return err
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('goose_db_version') IS NOT NULL`).Scan(&exists); err != nil {
		return fmt.Errorf("hub db: check schema table: %w", err)
	}
	if !exists {
		return fmt.Errorf("hub db: database schema is not initialized; run `furl-hub migrate` before starting the server (or set HUB_AUTO_MIGRATE=true for local dev)")
	}
	rows, err := s.pool.Query(ctx, `SELECT version_id, is_applied FROM goose_db_version ORDER BY id ASC`)
	if err != nil {
		return fmt.Errorf("hub db: read applied schema versions: %w", err)
	}
	defer rows.Close()
	applied := make(map[int64]bool, len(expected))
	for rows.Next() {
		var v int64
		var isApplied bool
		if err := rows.Scan(&v, &isApplied); err != nil {
			return fmt.Errorf("hub db: scan applied schema version: %w", err)
		}
		if isApplied {
			applied[v] = true
		} else {
			delete(applied, v)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("hub db: iterate applied schema versions: %w", err)
	}
	var missing []string
	for _, v := range expected {
		if !applied[v] {
			missing = append(missing, strconv.FormatInt(v, 10))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("hub db: database has %d pending schema migration(s) (versions: %s); run `furl-hub migrate` before starting the server (or set HUB_AUTO_MIGRATE=true for local dev)", len(missing), strings.Join(missing, ", "))
	}
	return nil
}

// Close closes the underlying pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// PurgeExpiredRecords deletes expired sessions, email tokens, device codes,
// and shared diffs, returning the total number of deleted rows.
func (s *Store) PurgeExpiredRecords(ctx context.Context) (int64, error) {
	n, err := s.q().PurgeExpiredRecords(ctx)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) q() *sqlcdb.Queries {
	if s.queries != nil {
		return s.queries
	}
	return sqlcdb.New(s.pool)
}

func mapPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	return err
}

func nullString(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := strings.TrimSpace(s)
	return &v
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func pgTime(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

func userFromModel(u sqlcdb.User) User {
	return User{
		ID:              u.ID,
		Handle:          u.Handle,
		Email:           derefString(u.Email),
		EmailVerifiedAt: timePtr(u.EmailVerifiedAt),
		DisplayName:     u.DisplayName,
		AvatarURL:       u.AvatarUrl,
		PasswordHash:    derefString(u.PasswordHash),
		GitHubID:        u.GithubID,
		GitHubLogin:     derefString(u.GithubLogin),
		IsAdmin:         u.IsAdmin,
		InvitedBy:       derefString(u.InvitedBy),
		SuspendedAt:     timePtr(u.SuspendedAt),
		CreatedAt:       u.CreatedAt,
		UpdatedAt:       u.UpdatedAt,
	}
}

func inviteFromModel(i sqlcdb.Invite) Invite {
	return Invite{
		Code:       i.Code,
		CreatedBy:  derefString(i.CreatedBy),
		Note:       i.Note,
		TargetHint: i.TargetHint,
		MaxUses:    int(i.MaxUses),
		Uses:       int(i.Uses),
		ExpiresAt:  timePtr(i.ExpiresAt),
		RevokedAt:  timePtr(i.RevokedAt),
		CreatedAt:  i.CreatedAt,
	}
}

func repoFromFields(
	id, ownerID, ownerHandle, name, description, visibility,
	storageMode, storagePrefix, storageURI, storageEndpoint string,
	storagePathStyle bool,
	defaultBranch, webhookURL, webhookSecret string,
	starCount int32, logicalBytes, physicalBytes int64,
	lastPushAt pgtype.Timestamptz, createdAt, updatedAt time.Time,
) Repo {
	return Repo{
		ID:               id,
		OwnerID:          ownerID,
		OwnerHandle:      ownerHandle,
		Name:             name,
		Description:      description,
		Visibility:       visibility,
		StorageMode:      storageMode,
		StoragePrefix:    storagePrefix,
		StorageURI:       storageURI,
		StorageEndpoint:  storageEndpoint,
		StoragePathStyle: storagePathStyle,
		DefaultBranch:    defaultBranch,
		WebhookURL:       webhookURL,
		WebhookSecret:    webhookSecret,
		StarCount:        int(starCount),
		LogicalBytes:     logicalBytes,
		PhysicalBytes:    physicalBytes,
		LastPushAt:       timePtr(lastPushAt),
		CreatedAt:        createdAt,
		UpdatedAt:        updatedAt,
	}
}

func prFromFields(
	id, repoID string, number int32, title, body string,
	authorID *string, authorHandle, headBranch, baseBranch, headSnapshot, baseSnapshot string,
	state, mergedSnapshot string, mergedBy *string, mergedAt pgtype.Timestamptz,
	createdAt, updatedAt time.Time,
) PullRequest {
	return PullRequest{
		ID:             id,
		RepoID:         repoID,
		Number:         int(number),
		Title:          title,
		Body:           body,
		AuthorID:       derefString(authorID),
		AuthorHandle:   authorHandle,
		HeadBranch:     headBranch,
		BaseBranch:     baseBranch,
		HeadSnapshot:   headSnapshot,
		BaseSnapshot:   baseSnapshot,
		State:          state,
		MergedSnapshot: mergedSnapshot,
		MergedBy:       derefString(mergedBy),
		MergedAt:       timePtr(mergedAt),
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}
}

func repoIntegrationFromModel(in sqlcdb.RepoIntegration) RepoIntegration {
	return RepoIntegration{
		ID:           in.ID,
		RepoID:       in.RepoID,
		Kind:         in.Kind,
		Name:         in.Name,
		TargetURL:    in.TargetUrl,
		SecretEnc:    in.SecretEnc,
		Events:       in.Events,
		BranchFilter: in.BranchFilter,
		Enabled:      in.Enabled,
		CreatedAt:    in.CreatedAt,
		UpdatedAt:    in.UpdatedAt,
	}
}

func linearIntegrationFromModel(c sqlcdb.RepoLinearIntegration) RepoLinearIntegration {
	return RepoLinearIntegration{
		RepoID:            c.RepoID,
		WorkspaceSlug:     c.WorkspaceSlug,
		TeamKeys:          c.TeamKeys,
		APIKeyEnc:         c.ApiKeyEnc,
		AutoAttachPR:      c.AutoAttachPr,
		TransitionOnOpen:  c.TransitionOnOpen,
		TransitionOnMerge: c.TransitionOnMerge,
		OnlyClosingWords:  c.OnlyClosingWords,
		LastSyncStatus:    c.LastSyncStatus,
		LastSyncAt:        timePtr(c.LastSyncAt),
		CreatedAt:         c.CreatedAt,
		UpdatedAt:         c.UpdatedAt,
	}
}

func commitStatusFromModel(cs sqlcdb.CommitStatus) CommitStatus {
	return CommitStatus{
		ID:           cs.ID,
		RepoID:       cs.RepoID,
		SnapshotHash: cs.SnapshotHash,
		Context:      cs.Context,
		State:        cs.State,
		Description:  cs.Description,
		TargetURL:    cs.TargetUrl,
		CreatorID:    derefString(cs.CreatorID),
		CreatedAt:    cs.CreatedAt,
		UpdatedAt:    cs.UpdatedAt,
	}
}

func waitlistFromModel(req sqlcdb.WaitlistRequest) WaitlistRequest {
	return WaitlistRequest{
		ID:        req.ID,
		Email:     req.Email,
		Note:      req.Note,
		Status:    req.Status,
		CreatedAt: req.CreatedAt,
		InvitedAt: timePtr(req.InvitedAt),
	}
}

// --- Users & Invites ---

type CreateUserParams struct {
	Handle              string
	Email               string
	EmailVerified       bool
	DisplayName         string
	AvatarURL           string
	PasswordHash        string
	GitHubID            *int64
	GitHubLogin         string
	IsAdmin             bool
	BootstrapFirstAdmin bool   // when true, atomically verifies users table is empty (and grants is_admin unless DeferAdminUntilVerified)
	DeferAdmin          bool   // when true with BootstrapFirstAdmin, keep is_admin=false until email verification completes
	InviteCode          string // optional; atomically consumed inside the same tx when non-empty
}

// CreateUser registers a user and (if InviteCode != "") atomically consumes
// the invite code inside a single transaction.
func (s *Store) CreateUser(ctx context.Context, p CreateUserParams) (*User, error) {
	handle := strings.TrimSpace(p.Handle)
	if err := ValidateHandle(handle); err != nil {
		return nil, fmt.Errorf("%w: invalid handle %q", err, p.Handle)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q().WithTx(tx)

	if p.BootstrapFirstAdmin {
		if err := q.LockBootstrap(ctx); err != nil {
			return nil, err
		}
		n, err := q.CountUsers(ctx)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, ErrInvalidInvite
		}
		if !p.DeferAdmin {
			p.IsAdmin = true
		}
	}

	var invitedBy *string
	if code := strings.TrimSpace(p.InviteCode); code != "" {
		creator, err := q.ConsumeInvite(ctx, code)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrInvalidInvite
			}
			return nil, err
		}
		invitedBy = creator
	}

	var verifiedAt *time.Time
	if p.EmailVerified {
		now := time.Now().UTC()
		verifiedAt = &now
	}
	u := User{
		ID:              NewID("usr"),
		Handle:          handle,
		Email:           strings.TrimSpace(p.Email),
		EmailVerifiedAt: verifiedAt,
		DisplayName:     strings.TrimSpace(p.DisplayName),
		AvatarURL:       strings.TrimSpace(p.AvatarURL),
		PasswordHash:    p.PasswordHash,
		GitHubID:        p.GitHubID,
		GitHubLogin:     strings.TrimSpace(p.GitHubLogin),
		IsAdmin:         p.IsAdmin,
		InvitedBy:       derefString(invitedBy),
	}
	row, err := q.InsertUser(ctx, sqlcdb.InsertUserParams{
		ID:              u.ID,
		Handle:          u.Handle,
		Email:           nullString(u.Email),
		EmailVerifiedAt: pgTime(verifiedAt),
		DisplayName:     u.DisplayName,
		AvatarUrl:       u.AvatarURL,
		PasswordHash:    nullString(u.PasswordHash),
		GithubID:        u.GitHubID,
		GithubLogin:     nullString(u.GitHubLogin),
		IsAdmin:         u.IsAdmin,
		InvitedBy:       invitedBy,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	u.CreatedAt = row.CreatedAt
	u.UpdatedAt = row.UpdatedAt
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) GetUserByID(ctx context.Context, id string) (*User, error) {
	row, err := s.q().GetUserByID(ctx, id)
	if err != nil {
		return nil, mapPGError(err)
	}
	u := userFromModel(row)
	return &u, nil
}

func (s *Store) GetUserByHandle(ctx context.Context, handle string) (*User, error) {
	row, err := s.q().GetUserByHandle(ctx, strings.TrimSpace(handle))
	if err != nil {
		return nil, mapPGError(err)
	}
	u := userFromModel(row)
	return &u, nil
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, ErrNotFound
	}
	row, err := s.q().GetUserByEmail(ctx, email)
	if err != nil {
		return nil, mapPGError(err)
	}
	u := userFromModel(row)
	return &u, nil
}

func (s *Store) GetUserByLogin(ctx context.Context, login string) (*User, error) {
	row, err := s.q().GetUserByLogin(ctx, strings.TrimSpace(login))
	if err != nil {
		return nil, mapPGError(err)
	}
	u := userFromModel(row)
	return &u, nil
}

func (s *Store) GetUserByGitHubID(ctx context.Context, ghID int64) (*User, error) {
	row, err := s.q().GetUserByGitHubID(ctx, &ghID)
	if err != nil {
		return nil, mapPGError(err)
	}
	u := userFromModel(row)
	return &u, nil
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	n, err := s.q().CountUsers(ctx)
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.q().ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]User, 0, len(rows))
	for _, row := range rows {
		out = append(out, userFromModel(row))
	}
	return out, nil
}

func (s *Store) SetUserAdmin(ctx context.Context, userID string, isAdmin bool) error {
	n, err := s.q().SetUserAdmin(ctx, sqlcdb.SetUserAdminParams{ID: userID, IsAdmin: isAdmin})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetUserSuspended freezes or unfreezes an account. Freezing also revokes all
// active browser sessions so the user is logged out immediately.
func (s *Store) SetUserSuspended(ctx context.Context, userID string, suspended bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q().WithTx(tx)

	n, err := q.SetUserSuspended(ctx, sqlcdb.SetUserSuspendedParams{ID: userID, Suspended: suspended})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if suspended {
		if err := q.DeleteSessionsByUser(ctx, userID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// DeleteUser removes a user row; foreign keys cascade or null out dependent
// records according to the schema.
func (s *Store) DeleteUser(ctx context.Context, userID string) error {
	n, err := s.q().DeleteUser(ctx, userID)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkEmailVerified marks a user's email verified when it still matches the
// token's bound email, optionally granting is_admin=true when the verified
// address matches HUB_ADMIN_EMAILS.
func (s *Store) MarkEmailVerified(ctx context.Context, userID, email string, grantAdmin bool) (*User, error) {
	row, err := s.q().MarkEmailVerified(ctx, sqlcdb.MarkEmailVerifiedParams{
		ID:      userID,
		Lower:   strings.TrimSpace(email),
		Column3: grantAdmin,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	u := userFromModel(row)
	return &u, nil
}

// UpdateUserPasswordAndInvalidateSessions updates a user's password hash,
// marks their email verified (proven via reset token), and revokes all active
// browser sessions atomically inside one transaction.
func (s *Store) UpdateUserPasswordAndInvalidateSessions(ctx context.Context, userID, email, passwordHash string, grantAdmin bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q().WithTx(tx)

	n, err := q.UpdateUserPassword(ctx, sqlcdb.UpdateUserPasswordParams{
		ID:           userID,
		PasswordHash: &passwordHash,
		Lower:        strings.TrimSpace(email),
		Column4:      grantAdmin,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if err := q.DeleteSessionsByUser(ctx, userID); err != nil {
		return err
	}
	if err := q.RevokeAPITokensByUser(ctx, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CreateEmailToken(ctx context.Context, tokenHash, userID, email, purpose string, expiresAt time.Time) error {
	err := s.q().InsertEmailToken(ctx, sqlcdb.InsertEmailTokenParams{
		TokenHash: tokenHash,
		UserID:    userID,
		Email:     strings.TrimSpace(email),
		Purpose:   purpose,
		ExpiresAt: expiresAt,
	})
	return mapPGError(err)
}

// ConsumeEmailToken atomically marks a matching unused, unexpired token as
// used and returns its (userID, email).
func (s *Store) ConsumeEmailToken(ctx context.Context, tokenHash, purpose string) (userID, email string, err error) {
	row, err := s.q().ConsumeEmailToken(ctx, sqlcdb.ConsumeEmailTokenParams{TokenHash: tokenHash, Purpose: purpose})
	if err != nil {
		return "", "", mapPGError(err)
	}
	return row.UserID, row.Email, nil
}

// PeekEmailToken checks whether an email token is currently valid without
// consuming it (used by GET confirmation pages so email link-scanners cannot
// burn single-use tokens).
func (s *Store) PeekEmailToken(ctx context.Context, tokenHash, purpose string) (userID, email string, err error) {
	row, err := s.q().PeekEmailToken(ctx, sqlcdb.PeekEmailTokenParams{TokenHash: tokenHash, Purpose: purpose})
	if err != nil {
		return "", "", mapPGError(err)
	}
	return row.UserID, row.Email, nil
}

// RecentEmailTokenCount counts tokens issued for (userID, purpose) since cutoff
// to bound outgoing email sends per account.
func (s *Store) RecentEmailTokenCount(ctx context.Context, userID, purpose string, since time.Time) (int, error) {
	n, err := s.q().CountRecentEmailTokens(ctx, sqlcdb.CountRecentEmailTokensParams{
		UserID:    userID,
		Purpose:   purpose,
		CreatedAt: since,
	})
	return int(n), err
}

func (s *Store) LinkGitHubAccount(ctx context.Context, userID string, ghID int64, ghLogin, avatarURL string) error {
	n, err := s.q().LinkGitHubAccount(ctx, sqlcdb.LinkGitHubAccountParams{
		ID:          userID,
		GithubID:    &ghID,
		GithubLogin: &ghLogin,
		AvatarUrl:   avatarURL,
	})
	if err != nil {
		return mapPGError(err)
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}

// CreateInvite inserts a new invite code.
func (s *Store) CreateInvite(ctx context.Context, inv Invite) (*Invite, error) {
	if inv.Code == "" {
		inv.Code = NewID("inv")
	}
	if inv.MaxUses <= 0 {
		inv.MaxUses = 1
	}
	row, err := s.q().InsertInvite(ctx, sqlcdb.InsertInviteParams{
		Code:       inv.Code,
		CreatedBy:  nullString(inv.CreatedBy),
		Note:       inv.Note,
		TargetHint: inv.TargetHint,
		MaxUses:    int32(inv.MaxUses),
		ExpiresAt:  pgTime(inv.ExpiresAt),
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	inv.Uses = int(row.Uses)
	inv.CreatedAt = row.CreatedAt
	return &inv, nil
}

func (s *Store) GetInvite(ctx context.Context, code string) (*Invite, error) {
	row, err := s.q().GetInvite(ctx, strings.TrimSpace(code))
	if err != nil {
		return nil, mapPGError(err)
	}
	inv := inviteFromModel(row)
	return &inv, nil
}

func (s *Store) ListInvites(ctx context.Context) ([]Invite, error) {
	rows, err := s.q().ListInvites(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Invite, 0, len(rows))
	for _, row := range rows {
		out = append(out, inviteFromModel(row))
	}
	return out, nil
}

// FindActiveInviteByEmail returns the newest active invite targeting email.
func (s *Store) FindActiveInviteByEmail(ctx context.Context, email string) (*Invite, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, ErrNotFound
	}
	row, err := s.q().FindActiveInviteByEmail(ctx, email)
	if err != nil {
		return nil, mapPGError(err)
	}
	inv := inviteFromModel(row)
	return &inv, nil
}

func (s *Store) RevokeInvite(ctx context.Context, code string) error {
	return s.q().RevokeInvite(ctx, code)
}

// --- Sessions, API Tokens & CLI Device Codes ---

func (s *Store) CreateSession(ctx context.Context, tokenHash, userID, userAgent string, expiresAt time.Time) error {
	return s.q().InsertSession(ctx, sqlcdb.InsertSessionParams{
		TokenHash: tokenHash,
		UserID:    userID,
		UserAgent: userAgent,
		ExpiresAt: expiresAt,
	})
}

func (s *Store) GetUserBySessionHash(ctx context.Context, tokenHash string) (*User, error) {
	row, err := s.q().GetUserBySessionHash(ctx, tokenHash)
	if err != nil {
		return nil, mapPGError(err)
	}
	u := userFromModel(row)
	if u.SuspendedAt != nil {
		return nil, ErrNotFound
	}
	return &u, nil
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	return s.q().DeleteSession(ctx, tokenHash)
}

func (s *Store) CreateAPIToken(ctx context.Context, t APIToken) (*APIToken, error) {
	if t.ID == "" {
		t.ID = NewID("tok")
	}
	if t.Scopes == "" {
		t.Scopes = "repo:write"
	}
	createdAt, err := s.q().InsertAPIToken(ctx, sqlcdb.InsertAPITokenParams{
		ID:          t.ID,
		UserID:      t.UserID,
		Name:        t.Name,
		TokenPrefix: t.TokenPrefix,
		TokenHash:   t.TokenHash,
		Scopes:      t.Scopes,
		RepoID:      nullString(t.RepoID),
		ExpiresAt:   pgTime(t.ExpiresAt),
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	t.CreatedAt = createdAt
	return &t, nil
}

func (s *Store) AuthenticateAPIToken(ctx context.Context, tokenHash string) (*User, *APIToken, error) {
	row, err := s.q().AuthenticateAPIToken(ctx, tokenHash)
	if err != nil {
		return nil, nil, mapPGError(err)
	}
	u := userFromModel(sqlcdb.User{
		ID:              row.UserID,
		Handle:          row.UserHandle,
		Email:           row.Email,
		EmailVerifiedAt: row.EmailVerifiedAt,
		DisplayName:     row.DisplayName,
		AvatarUrl:       row.AvatarUrl,
		PasswordHash:    row.PasswordHash,
		GithubID:        row.GithubID,
		GithubLogin:     row.GithubLogin,
		IsAdmin:         row.IsAdmin,
		InvitedBy:       row.InvitedBy,
		SuspendedAt:     row.SuspendedAt,
		CreatedAt:       row.UserCreatedAt,
		UpdatedAt:       row.UserUpdatedAt,
	})
	tok := APIToken{
		ID:          row.TokenID,
		UserID:      row.TokenUserID,
		Name:        row.TokenName,
		TokenPrefix: row.TokenPrefix,
		TokenHash:   row.TokenHash,
		Scopes:      row.Scopes,
		RepoID:      derefString(row.RepoID),
		RepoSlug:    row.RepoSlug,
		LastUsedAt:  timePtr(row.LastUsedAt),
		ExpiresAt:   timePtr(row.ExpiresAt),
		RevokedAt:   timePtr(row.RevokedAt),
		CreatedAt:   row.TokenCreatedAt,
	}
	if u.SuspendedAt != nil {
		return nil, nil, ErrNotFound
	}
	if tok.LastUsedAt == nil || time.Since(*tok.LastUsedAt) >= 5*time.Minute {
		_ = s.q().UpdateAPITokenLastUsed(ctx, tok.ID)
	}
	return &u, &tok, nil
}

func (s *Store) ListAPITokens(ctx context.Context, userID string) ([]APIToken, error) {
	rows, err := s.q().ListAPITokens(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]APIToken, 0, len(rows))
	for _, row := range rows {
		out = append(out, APIToken{
			ID:          row.ID,
			UserID:      row.UserID,
			Name:        row.Name,
			TokenPrefix: row.TokenPrefix,
			TokenHash:   row.TokenHash,
			Scopes:      row.Scopes,
			RepoID:      derefString(row.RepoID),
			RepoSlug:    row.RepoSlug,
			LastUsedAt:  timePtr(row.LastUsedAt),
			ExpiresAt:   timePtr(row.ExpiresAt),
			RevokedAt:   timePtr(row.RevokedAt),
			CreatedAt:   row.CreatedAt,
		})
	}
	return out, nil
}

func (s *Store) RevokeAPIToken(ctx context.Context, userID, tokenID string) error {
	return s.q().RevokeAPIToken(ctx, sqlcdb.RevokeAPITokenParams{ID: tokenID, UserID: userID})
}

// --- User SSH Signing Keys ---

func (s *Store) CreateUserSSHKey(ctx context.Context, key UserSSHKey) (*UserSSHKey, error) {
	key.Title = strings.TrimSpace(key.Title)
	if key.Title == "" {
		key.Title = "SSH signing key"
	}
	if strings.TrimSpace(key.PublicKey) == "" || strings.TrimSpace(key.Fingerprint) == "" {
		return nil, ErrInvalidInput
	}
	if key.ID == "" {
		key.ID = NewID("key")
	}
	createdAt, err := s.q().InsertUserSSHKey(ctx, sqlcdb.InsertUserSSHKeyParams{
		ID:          key.ID,
		UserID:      key.UserID,
		Title:       key.Title,
		PublicKey:   key.PublicKey,
		Fingerprint: key.Fingerprint,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	key.CreatedAt = createdAt
	return &key, nil
}

func (s *Store) ListUserSSHKeys(ctx context.Context, userID string) ([]UserSSHKey, error) {
	rows, err := s.q().ListUserSSHKeys(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]UserSSHKey, 0, len(rows))
	for _, row := range rows {
		out = append(out, UserSSHKey{
			ID:          row.ID,
			UserID:      row.UserID,
			Title:       row.Title,
			PublicKey:   row.PublicKey,
			Fingerprint: row.Fingerprint,
			CreatedAt:   row.CreatedAt,
		})
	}
	return out, nil
}

func (s *Store) DeleteUserSSHKey(ctx context.Context, userID, keyID string) error {
	n, err := s.q().DeleteUserSSHKey(ctx, sqlcdb.DeleteUserSSHKeyParams{ID: keyID, UserID: userID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAllowedSigningKeysForRepo returns the registered SSH signing keys for the
// repository owner and collaborators with write/admin role, excluding
// suspended users.
func (s *Store) ListAllowedSigningKeysForRepo(ctx context.Context, repoID string) ([]RepoSigningKey, error) {
	rows, err := s.q().ListAllowedSigningKeysForRepo(ctx, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]RepoSigningKey, 0, len(rows))
	for _, row := range rows {
		out = append(out, RepoSigningKey{
			PublicKey:  row.PublicKey,
			UserEmail:  row.UserEmail,
			UserHandle: row.UserHandle,
		})
	}
	return out, nil
}

func (s *Store) CreateDeviceCode(ctx context.Context, deviceCodeHash, userCode string, expiresAt time.Time) error {
	err := s.q().InsertDeviceCode(ctx, sqlcdb.InsertDeviceCodeParams{
		DeviceCodeHash: deviceCodeHash,
		UserCode:       strings.ToUpper(strings.TrimSpace(userCode)),
		ExpiresAt:      expiresAt,
	})
	return mapPGError(err)
}

func (s *Store) ApproveDeviceCode(ctx context.Context, userCode, userID string) error {
	n, err := s.q().ApproveDeviceCode(ctx, sqlcdb.ApproveDeviceCodeParams{
		UserCode: strings.ToUpper(strings.TrimSpace(userCode)),
		UserID:   &userID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ConsumeApprovedDeviceCode atomically consumes an approved device code and
// returns the approving user's ID. Returns (userID, approved, err).
func (s *Store) ConsumeApprovedDeviceCode(ctx context.Context, deviceCodeHash string) (string, bool, error) {
	userID, err := s.q().ConsumeApprovedDeviceCode(ctx, deviceCodeHash)
	if err == nil {
		return derefString(userID), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	// Check whether the device code still exists and is merely pending.
	exists, err := s.q().DeviceCodeActiveExists(ctx, deviceCodeHash)
	if err != nil {
		return "", false, err
	}
	if !exists {
		return "", false, ErrNotFound
	}
	return "", false, nil
}

// --- Repositories, Collaborators, Branch Rules, Stars & Statuses ---

func (s *Store) CreateRepo(ctx context.Context, r Repo) (*Repo, error) {
	r.Name = strings.TrimSpace(r.Name)
	if err := ValidateRepoName(r.Name); err != nil {
		return nil, fmt.Errorf("%w: invalid repository name %q", err, r.Name)
	}
	if r.ID == "" {
		r.ID = NewID("rep")
	}
	if r.Visibility == "" {
		r.Visibility = "private"
	}
	if r.StorageMode == "" {
		r.StorageMode = "managed"
	}
	if r.StorageMode == "managed" && r.StoragePrefix == "" {
		r.StoragePrefix = "repos/" + r.ID
	}
	if r.DefaultBranch == "" {
		r.DefaultBranch = "main"
	}
	_, err := s.q().InsertRepo(ctx, sqlcdb.InsertRepoParams{
		ID:               r.ID,
		OwnerID:          r.OwnerID,
		Name:             r.Name,
		Description:      r.Description,
		Visibility:       r.Visibility,
		StorageMode:      r.StorageMode,
		StoragePrefix:    r.StoragePrefix,
		StorageUri:       r.StorageURI,
		StorageEndpoint:  r.StorageEndpoint,
		StoragePathStyle: r.StoragePathStyle,
		DefaultBranch:    r.DefaultBranch,
		WebhookUrl:       r.WebhookURL,
		WebhookSecret:    r.WebhookSecret,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	return s.GetRepoByID(ctx, r.ID)
}

func (s *Store) GetRepoByID(ctx context.Context, id string) (*Repo, error) {
	row, err := s.q().GetRepoByID(ctx, id)
	if err != nil {
		return nil, mapPGError(err)
	}
	r := repoFromFields(
		row.ID, row.OwnerID, row.OwnerHandle, row.Name, row.Description, row.Visibility,
		row.StorageMode, row.StoragePrefix, row.StorageUri, row.StorageEndpoint, row.StoragePathStyle,
		row.DefaultBranch, row.WebhookUrl, row.WebhookSecret, row.StarCount, row.LogicalBytes, row.PhysicalBytes,
		row.LastPushAt, row.CreatedAt, row.UpdatedAt,
	)
	return &r, nil
}

func (s *Store) GetRepoByOwnerName(ctx context.Context, ownerHandle, repoName string) (*Repo, error) {
	row, err := s.q().GetRepoByOwnerName(ctx, sqlcdb.GetRepoByOwnerNameParams{
		Lower:   strings.TrimSpace(ownerHandle),
		Lower_2: strings.TrimSpace(repoName),
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	r := repoFromFields(
		row.ID, row.OwnerID, row.OwnerHandle, row.Name, row.Description, row.Visibility,
		row.StorageMode, row.StoragePrefix, row.StorageUri, row.StorageEndpoint, row.StoragePathStyle,
		row.DefaultBranch, row.WebhookUrl, row.WebhookSecret, row.StarCount, row.LogicalBytes, row.PhysicalBytes,
		row.LastPushAt, row.CreatedAt, row.UpdatedAt,
	)
	return &r, nil
}

func (s *Store) ListReposForUser(ctx context.Context, userID string) ([]Repo, error) {
	rows, err := s.q().ListReposForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]Repo, 0, len(rows))
	for _, row := range rows {
		out = append(out, repoFromFields(
			row.ID, row.OwnerID, row.OwnerHandle, row.Name, row.Description, row.Visibility,
			row.StorageMode, row.StoragePrefix, row.StorageUri, row.StorageEndpoint, row.StoragePathStyle,
			row.DefaultBranch, row.WebhookUrl, row.WebhookSecret, row.StarCount, row.LogicalBytes, row.PhysicalBytes,
			row.LastPushAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	return out, nil
}

func (s *Store) CountReposByOwner(ctx context.Context, userID string) (int, error) {
	n, err := s.q().CountReposByOwner(ctx, userID)
	return int(n), err
}

func (s *Store) ListPublicRepos(ctx context.Context, limit int) ([]Repo, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.q().ListPublicRepos(ctx, int32(limit))
	if err != nil {
		return nil, err
	}
	out := make([]Repo, 0, len(rows))
	for _, row := range rows {
		out = append(out, repoFromFields(
			row.ID, row.OwnerID, row.OwnerHandle, row.Name, row.Description, row.Visibility,
			row.StorageMode, row.StoragePrefix, row.StorageUri, row.StorageEndpoint, row.StoragePathStyle,
			row.DefaultBranch, row.WebhookUrl, row.WebhookSecret, row.StarCount, row.LogicalBytes, row.PhysicalBytes,
			row.LastPushAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	return out, nil
}

// escapeLikePattern escapes LIKE wildcards in s and wraps the result in %...%
// so callers can use it with ILIKE ... ESCAPE '\'.
func escapeLikePattern(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('%')
	for _, r := range s {
		if r == '\\' || r == '%' || r == '_' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('%')
	return b.String()
}

// SearchPublicRepos lists public repositories matching q (owner/name or
// description), sorted by "stars" (default) or "active" (last push). It returns
// at most limit repositories plus whether another page exists.
func (s *Store) SearchPublicRepos(ctx context.Context, q, sortBy string, limit, offset int) ([]Repo, bool, error) {
	if sortBy != "active" {
		sortBy = "stars"
	}
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}
	if offset > math.MaxInt32 {
		return []Repo{}, false, nil
	}
	rows, err := s.q().SearchPublicRepos(ctx, sqlcdb.SearchPublicReposParams{
		Q:      escapeLikePattern(strings.TrimSpace(q)),
		SortBy: sortBy,
		Lim:    int32(limit + 1),
		Off:    int32(offset),
	})
	if err != nil {
		return nil, false, err
	}
	out := make([]Repo, 0, len(rows))
	for _, row := range rows {
		out = append(out, repoFromFields(
			row.ID, row.OwnerID, row.OwnerHandle, row.Name, row.Description, row.Visibility,
			row.StorageMode, row.StoragePrefix, row.StorageUri, row.StorageEndpoint, row.StoragePathStyle,
			row.DefaultBranch, row.WebhookUrl, row.WebhookSecret, row.StarCount, row.LogicalBytes, row.PhysicalBytes,
			row.LastPushAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	hasNext := false
	if len(out) > limit {
		out = out[:limit]
		hasNext = true
	}
	return out, hasNext, nil
}

func (s *Store) ListStarredRepos(ctx context.Context, userID string) ([]Repo, error) {
	rows, err := s.q().ListStarredRepos(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]Repo, 0, len(rows))
	for _, row := range rows {
		out = append(out, repoFromFields(
			row.ID, row.OwnerID, row.OwnerHandle, row.Name, row.Description, row.Visibility,
			row.StorageMode, row.StoragePrefix, row.StorageUri, row.StorageEndpoint, row.StoragePathStyle,
			row.DefaultBranch, row.WebhookUrl, row.WebhookSecret, row.StarCount, row.LogicalBytes, row.PhysicalBytes,
			row.LastPushAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	return out, nil
}

func (s *Store) UpdateRepoSettings(ctx context.Context, repoID, description, visibility, defaultBranch, webhookURL string) error {
	return s.q().UpdateRepoSettings(ctx, sqlcdb.UpdateRepoSettingsParams{
		ID:            repoID,
		Description:   description,
		Visibility:    visibility,
		DefaultBranch: defaultBranch,
		WebhookUrl:    webhookURL,
	})
}

// RenameRepo updates a repository's name after validating it. Collisions on
// (owner_id, lower(name)) surface as ErrConflict.
func (s *Store) RenameRepo(ctx context.Context, repoID, newName string) error {
	name := strings.TrimSpace(newName)
	if err := ValidateRepoName(name); err != nil {
		return fmt.Errorf("%w: invalid repository name %q", err, newName)
	}
	n, err := s.q().RenameRepo(ctx, sqlcdb.RenameRepoParams{ID: repoID, Name: name})
	if err != nil {
		return mapPGError(err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateRepoWebhookSecret(ctx context.Context, repoID, secret string) error {
	return s.q().UpdateRepoWebhookSecret(ctx, sqlcdb.UpdateRepoWebhookSecretParams{
		ID:            repoID,
		WebhookSecret: strings.TrimSpace(secret),
	})
}

func (s *Store) RecordWebhookDelivery(ctx context.Context, d WebhookDelivery) (*WebhookDelivery, error) {
	if d.ID == "" {
		d.ID = NewID("whd")
	}
	if strings.TrimSpace(d.Kind) == "" {
		d.Kind = "webhook"
	}
	deliveredAt, err := s.q().InsertWebhookDelivery(ctx, sqlcdb.InsertWebhookDeliveryParams{
		ID:              d.ID,
		RepoID:          d.RepoID,
		IntegrationID:   nullString(d.IntegrationID),
		Kind:            d.Kind,
		EventType:       d.EventType,
		TargetUrl:       d.TargetURL,
		PayloadJson:     d.PayloadJSON,
		StatusCode:      int32(d.StatusCode),
		ResponseExcerpt: d.ResponseExcerpt,
		ErrorText:       d.ErrorText,
		DurationMs:      d.DurationMS,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	d.DeliveredAt = deliveredAt
	return &d, nil
}

func (s *Store) ListWebhookDeliveries(ctx context.Context, repoID string, limit int) ([]WebhookDelivery, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.q().ListWebhookDeliveries(ctx, sqlcdb.ListWebhookDeliveriesParams{
		RepoID: repoID,
		Limit:  int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]WebhookDelivery, 0, len(rows))
	for _, row := range rows {
		out = append(out, WebhookDelivery{
			ID:              row.ID,
			RepoID:          row.RepoID,
			IntegrationID:   row.IntegrationID,
			Kind:            row.Kind,
			EventType:       row.EventType,
			TargetURL:       row.TargetUrl,
			PayloadJSON:     row.PayloadJson,
			StatusCode:      int(row.StatusCode),
			ResponseExcerpt: row.ResponseExcerpt,
			ErrorText:       row.ErrorText,
			DurationMS:      row.DurationMs,
			DeliveredAt:     row.DeliveredAt,
		})
	}
	return out, nil
}

func (s *Store) GetWebhookDelivery(ctx context.Context, repoID, deliveryID string) (*WebhookDelivery, error) {
	row, err := s.q().GetWebhookDelivery(ctx, sqlcdb.GetWebhookDeliveryParams{RepoID: repoID, ID: deliveryID})
	if err != nil {
		return nil, mapPGError(err)
	}
	return &WebhookDelivery{
		ID:              row.ID,
		RepoID:          row.RepoID,
		IntegrationID:   row.IntegrationID,
		Kind:            row.Kind,
		EventType:       row.EventType,
		TargetURL:       row.TargetUrl,
		PayloadJSON:     row.PayloadJson,
		StatusCode:      int(row.StatusCode),
		ResponseExcerpt: row.ResponseExcerpt,
		ErrorText:       row.ErrorText,
		DurationMS:      row.DurationMs,
		DeliveredAt:     row.DeliveredAt,
	}, nil
}

// --- Repo Integrations (Slack & Custom Signed Webhooks) ---

func (s *Store) ListRepoIntegrations(ctx context.Context, repoID string) ([]RepoIntegration, error) {
	rows, err := s.q().ListRepoIntegrations(ctx, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]RepoIntegration, 0, len(rows))
	for _, row := range rows {
		out = append(out, repoIntegrationFromModel(row))
	}
	return out, nil
}

func (s *Store) GetRepoIntegration(ctx context.Context, repoID, id string) (*RepoIntegration, error) {
	row, err := s.q().GetRepoIntegration(ctx, sqlcdb.GetRepoIntegrationParams{RepoID: repoID, ID: id})
	if err != nil {
		return nil, mapPGError(err)
	}
	in := repoIntegrationFromModel(row)
	return &in, nil
}

var defaultIntegrationEvents = []string{"push", "pull_request", "pull_request_comment", "commit_status"}

func (s *Store) CreateRepoIntegration(ctx context.Context, in RepoIntegration) (*RepoIntegration, error) {
	if in.ID == "" {
		in.ID = NewID("int")
	}
	in.Kind = strings.TrimSpace(in.Kind)
	if in.Kind != "slack" && in.Kind != "webhook" && in.Kind != "github_actions" {
		return nil, ErrInvalidInput
	}
	in.TargetURL = strings.TrimSpace(in.TargetURL)
	if in.TargetURL == "" {
		return nil, ErrInvalidInput
	}
	if len(in.Events) == 0 {
		in.Events = append([]string(nil), defaultIntegrationEvents...)
	}
	row, err := s.q().InsertRepoIntegration(ctx, sqlcdb.InsertRepoIntegrationParams{
		ID:           in.ID,
		RepoID:       in.RepoID,
		Kind:         in.Kind,
		Name:         strings.TrimSpace(in.Name),
		TargetUrl:    in.TargetURL,
		SecretEnc:    in.SecretEnc,
		Events:       in.Events,
		BranchFilter: strings.TrimSpace(in.BranchFilter),
		Enabled:      in.Enabled,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	in.CreatedAt = row.CreatedAt
	in.UpdatedAt = row.UpdatedAt
	return &in, nil
}

func (s *Store) DeleteRepoIntegration(ctx context.Context, repoID, id string) error {
	n, err := s.q().DeleteRepoIntegration(ctx, sqlcdb.DeleteRepoIntegrationParams{RepoID: repoID, ID: id})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ToggleRepoIntegration(ctx context.Context, repoID, id string, enabled bool) error {
	n, err := s.q().ToggleRepoIntegration(ctx, sqlcdb.ToggleRepoIntegrationParams{
		RepoID:  repoID,
		ID:      id,
		Enabled: enabled,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Linear Integration ---

func (s *Store) GetRepoLinearIntegration(ctx context.Context, repoID string) (*RepoLinearIntegration, error) {
	row, err := s.q().GetRepoLinearIntegration(ctx, repoID)
	if err != nil {
		return nil, mapPGError(err)
	}
	cfg := linearIntegrationFromModel(row)
	return &cfg, nil
}

func (s *Store) UpsertRepoLinearIntegration(ctx context.Context, cfg RepoLinearIntegration) (*RepoLinearIntegration, error) {
	teamKeys := cfg.TeamKeys
	if teamKeys == nil {
		teamKeys = []string{}
	}
	row, err := s.q().UpsertRepoLinearIntegration(ctx, sqlcdb.UpsertRepoLinearIntegrationParams{
		RepoID:            cfg.RepoID,
		WorkspaceSlug:     cfg.WorkspaceSlug,
		TeamKeys:          teamKeys,
		ApiKeyEnc:         cfg.APIKeyEnc,
		AutoAttachPr:      cfg.AutoAttachPR,
		TransitionOnOpen:  cfg.TransitionOnOpen,
		TransitionOnMerge: cfg.TransitionOnMerge,
		OnlyClosingWords:  cfg.OnlyClosingWords,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	out := linearIntegrationFromModel(row)
	return &out, nil
}

func (s *Store) UpdateLinearSyncStatus(ctx context.Context, repoID, status string) error {
	return s.q().UpdateLinearSyncStatus(ctx, sqlcdb.UpdateLinearSyncStatusParams{
		RepoID:         repoID,
		LastSyncStatus: truncateStatus(status),
	})
}

func truncateStatus(s string) string {
	s = strings.TrimSpace(s)
	const maxBytes = 512
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}

func (s *Store) DeleteRepoLinearIntegration(ctx context.Context, repoID string) error {
	return s.q().DeleteRepoLinearIntegration(ctx, repoID)
}

func (s *Store) CreateSlackOAuthFlow(ctx context.Context, f SlackOAuthFlow) (*SlackOAuthFlow, error) {
	if f.ID == "" {
		f.ID = NewID("sof")
	}
	if f.Mode == "" {
		f.Mode = "web"
	}
	if len(f.Events) == 0 {
		f.Events = []string{"push", "pull_request", "pull_request_comment", "commit_status"}
	}
	createdAt, err := s.q().InsertSlackOAuthFlow(ctx, sqlcdb.InsertSlackOAuthFlowParams{
		ID:           f.ID,
		RepoID:       f.RepoID,
		UserID:       f.UserID,
		Mode:         f.Mode,
		Name:         f.Name,
		Events:       f.Events,
		BranchFilter: f.BranchFilter,
		SendTest:     f.SendTest,
		StateHash:    f.StateHash,
		ExpiresAt:    f.ExpiresAt,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	f.Status = "pending"
	f.CreatedAt = createdAt
	return &f, nil
}

func (s *Store) GetSlackOAuthFlow(ctx context.Context, id string) (*SlackOAuthFlow, error) {
	row, err := s.q().GetSlackOAuthFlow(ctx, id)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &SlackOAuthFlow{
		ID:            row.ID,
		RepoID:        row.RepoID,
		UserID:        row.UserID,
		Mode:          row.Mode,
		Name:          row.Name,
		Events:        row.Events,
		BranchFilter:  row.BranchFilter,
		SendTest:      row.SendTest,
		StateHash:     row.StateHash,
		Status:        row.Status,
		IntegrationID: row.IntegrationID,
		ChannelName:   row.ChannelName,
		TeamName:      row.TeamName,
		ErrorText:     row.ErrorText,
		ExpiresAt:     row.ExpiresAt,
		CreatedAt:     row.CreatedAt,
	}, nil
}

func (s *Store) SetSlackOAuthFlowState(ctx context.Context, id, stateHash string) (bool, error) {
	n, err := s.q().SetSlackOAuthFlowState(ctx, sqlcdb.SetSlackOAuthFlowStateParams{
		ID:        id,
		StateHash: stateHash,
	})
	return n > 0, mapPGError(err)
}

func (s *Store) ClaimSlackOAuthFlow(ctx context.Context, id, stateHash string) (bool, error) {
	n, err := s.q().ClaimSlackOAuthFlow(ctx, sqlcdb.ClaimSlackOAuthFlowParams{
		ID:        id,
		StateHash: stateHash,
	})
	return n > 0, mapPGError(err)
}

func (s *Store) CompleteSlackOAuthFlow(ctx context.Context, id, integrationID, channelName, teamName string) (bool, error) {
	n, err := s.q().CompleteSlackOAuthFlow(ctx, sqlcdb.CompleteSlackOAuthFlowParams{
		ID:            id,
		IntegrationID: integrationID,
		ChannelName:   channelName,
		TeamName:      teamName,
	})
	return n > 0, mapPGError(err)
}

func (s *Store) FailSlackOAuthFlow(ctx context.Context, id, errText string) error {
	_, err := s.q().FailSlackOAuthFlow(ctx, sqlcdb.FailSlackOAuthFlowParams{
		ID:        id,
		ErrorText: errText,
	})
	return mapPGError(err)
}

// ListOpenPullRequestsByHeadSnapshot returns open pull requests whose current
// head snapshot matches snapshotHash (used to refresh Linear attachments when
// commit statuses change).
func (s *Store) ListOpenPullRequestsByHeadSnapshot(ctx context.Context, repoID, snapshotHash string) ([]PullRequest, error) {
	rows, err := s.q().ListOpenPullRequestsByHeadSnapshot(ctx, sqlcdb.ListOpenPullRequestsByHeadSnapshotParams{
		RepoID:       repoID,
		HeadSnapshot: snapshotHash,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PullRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, prFromFields(
			row.ID, row.RepoID, row.Number, row.Title, row.Body,
			row.AuthorID, row.AuthorHandle, row.HeadBranch, row.BaseBranch, row.HeadSnapshot, row.BaseSnapshot,
			row.State, row.MergedSnapshot, row.MergedBy, row.MergedAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	return out, nil
}

func (s *Store) TouchRepoPush(ctx context.Context, repoID string) error {
	return s.q().TouchRepoPush(ctx, repoID)
}

func (s *Store) UpdateRepoStats(ctx context.Context, repoID string, logicalBytes, physicalBytes int64) error {
	return s.q().UpdateRepoStats(ctx, sqlcdb.UpdateRepoStatsParams{
		ID:            repoID,
		LogicalBytes:  logicalBytes,
		PhysicalBytes: physicalBytes,
	})
}

func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	return s.q().DeleteRepo(ctx, repoID)
}

// EffectiveRole returns "admin", "write", "read", or "" for userID on repo.
func (s *Store) EffectiveRole(ctx context.Context, repo *Repo, user *User) (string, error) {
	if user != nil {
		if user.IsAdmin || repo.OwnerID == user.ID {
			return "admin", nil
		}
		role, err := s.q().GetCollaboratorRole(ctx, sqlcdb.GetCollaboratorRoleParams{
			RepoID: repo.ID,
			UserID: user.ID,
		})
		if err == nil {
			return role, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	if repo.Visibility == "public" {
		return "read", nil
	}
	return "", nil
}

func (s *Store) UpsertCollaborator(ctx context.Context, repoID, userID, role string) error {
	return s.q().UpsertCollaborator(ctx, sqlcdb.UpsertCollaboratorParams{
		RepoID: repoID,
		UserID: userID,
		Role:   role,
	})
}

func (s *Store) RemoveCollaborator(ctx context.Context, repoID, userID string) error {
	return s.q().RemoveCollaborator(ctx, sqlcdb.RemoveCollaboratorParams{
		RepoID: repoID,
		UserID: userID,
	})
}

func (s *Store) ListCollaborators(ctx context.Context, repoID string) ([]Collaborator, error) {
	rows, err := s.q().ListCollaborators(ctx, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]Collaborator, 0, len(rows))
	for _, row := range rows {
		out = append(out, Collaborator{
			RepoID:     row.RepoID,
			UserID:     row.UserID,
			UserHandle: row.UserHandle,
			Role:       row.Role,
			CreatedAt:  row.CreatedAt,
		})
	}
	return out, nil
}

// --- Branch Rules ---

func (s *Store) UpsertBranchRule(ctx context.Context, rule BranchRule) (*BranchRule, error) {
	if rule.ID == "" {
		rule.ID = NewID("brl")
	}
	rule.Pattern = strings.TrimSpace(rule.Pattern)
	if rule.Pattern == "" {
		return nil, ErrInvalidInput
	}
	requiredChecks := rule.RequiredChecks
	if requiredChecks == nil {
		requiredChecks = []string{}
	}
	row, err := s.q().UpsertBranchRule(ctx, sqlcdb.UpsertBranchRuleParams{
		ID:                rule.ID,
		RepoID:            rule.RepoID,
		Pattern:           rule.Pattern,
		RequirePr:         rule.RequirePR,
		AllowForcePush:    rule.AllowForcePush,
		RequireSigned:     rule.RequireSigned,
		RequireCi:         rule.RequireCI,
		RequiredApprovals: int32(rule.RequiredApprovals),
		RequiredChecks:    requiredChecks,
	})
	if err != nil {
		return nil, err
	}
	rule.ID = row.ID
	rule.CreatedAt = row.CreatedAt
	rule.RequiredChecks = requiredChecks
	return &rule, nil
}

func (s *Store) ListBranchRules(ctx context.Context, repoID string) ([]BranchRule, error) {
	rows, err := s.q().ListBranchRules(ctx, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]BranchRule, 0, len(rows))
	for _, row := range rows {
		out = append(out, BranchRule{
			ID:                row.ID,
			RepoID:            row.RepoID,
			Pattern:           row.Pattern,
			RequirePR:         row.RequirePr,
			AllowForcePush:    row.AllowForcePush,
			RequireSigned:     row.RequireSigned,
			RequireCI:         row.RequireCi,
			RequiredApprovals: int(row.RequiredApprovals),
			RequiredChecks:    row.RequiredChecks,
			CreatedAt:         row.CreatedAt,
		})
	}
	return out, nil
}

func (s *Store) DeleteBranchRule(ctx context.Context, repoID, ruleID string) error {
	return s.q().DeleteBranchRule(ctx, sqlcdb.DeleteBranchRuleParams{ID: ruleID, RepoID: repoID})
}

// --- Stars ---

func (s *Store) ToggleStar(ctx context.Context, userID, repoID string) (starred bool, count int, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q().WithTx(tx)

	n, err := q.DeleteStar(ctx, sqlcdb.DeleteStarParams{UserID: userID, RepoID: repoID})
	if err != nil {
		return false, 0, err
	}
	if n > 0 {
		cnt, err := q.DecrementStarCount(ctx, repoID)
		if err != nil {
			return false, 0, err
		}
		return false, int(cnt), tx.Commit(ctx)
	}
	if err := q.InsertStar(ctx, sqlcdb.InsertStarParams{UserID: userID, RepoID: repoID}); err != nil {
		return false, 0, err
	}
	cnt, err := q.IncrementStarCount(ctx, repoID)
	if err != nil {
		return false, 0, err
	}
	return true, int(cnt), tx.Commit(ctx)
}

func (s *Store) IsStarred(ctx context.Context, userID, repoID string) (bool, error) {
	return s.q().IsStarred(ctx, sqlcdb.IsStarredParams{UserID: userID, RepoID: repoID})
}

// --- Commit Statuses ---

func (s *Store) UpsertCommitStatus(ctx context.Context, st CommitStatus) (*CommitStatus, error) {
	if st.ID == "" {
		st.ID = NewID("cst")
	}
	row, err := s.q().UpsertCommitStatus(ctx, sqlcdb.UpsertCommitStatusParams{
		ID:           st.ID,
		RepoID:       st.RepoID,
		SnapshotHash: st.SnapshotHash,
		Context:      st.Context,
		State:        st.State,
		Description:  st.Description,
		TargetUrl:    st.TargetURL,
		CreatorID:    nullString(st.CreatorID),
	})
	if err != nil {
		return nil, err
	}
	st.ID = row.ID
	st.CreatedAt = row.CreatedAt
	st.UpdatedAt = row.UpdatedAt
	return &st, nil
}

func (s *Store) ListCommitStatuses(ctx context.Context, repoID, snapshotHash string) ([]CommitStatus, error) {
	rows, err := s.q().ListCommitStatuses(ctx, sqlcdb.ListCommitStatusesParams{
		RepoID:       repoID,
		SnapshotHash: snapshotHash,
	})
	if err != nil {
		return nil, err
	}
	out := make([]CommitStatus, 0, len(rows))
	for _, row := range rows {
		out = append(out, commitStatusFromModel(row))
	}
	return out, nil
}

// ListCommitStatusesForSnapshots fetches commit statuses for multiple snapshot
// hashes in a single Postgres round-trip, avoiding N+1 queries on commit logs
// and PR commit lists.
func (s *Store) ListCommitStatusesForSnapshots(ctx context.Context, repoID string, snapshotHashes []string) (map[string][]CommitStatus, error) {
	out := make(map[string][]CommitStatus)
	if len(snapshotHashes) == 0 {
		return out, nil
	}
	rows, err := s.q().ListCommitStatusesForSnapshots(ctx, sqlcdb.ListCommitStatusesForSnapshotsParams{
		RepoID:         repoID,
		SnapshotHashes: snapshotHashes,
	})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		cs := commitStatusFromModel(row)
		out[cs.SnapshotHash] = append(out[cs.SnapshotHash], cs)
	}
	return out, nil
}

// ListRepoStatusContexts returns every distinct commit status context ever
// reported on the repository, ordered alphabetically.
func (s *Store) ListRepoStatusContexts(ctx context.Context, repoID string) ([]string, error) {
	rows, err := s.q().ListRepoStatusContexts(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []string{}
	}
	return rows, nil
}

// --- Pull Requests & Comments ---

// CreatePullRequest allocates the next sequential per-repo PR number atomically
// and inserts the new open pull request.
func (s *Store) CreatePullRequest(ctx context.Context, pr PullRequest) (*PullRequest, error) {
	pr.Title = strings.TrimSpace(pr.Title)
	pr.HeadBranch = strings.TrimSpace(pr.HeadBranch)
	pr.BaseBranch = strings.TrimSpace(pr.BaseBranch)
	if pr.Title == "" || pr.HeadBranch == "" || pr.BaseBranch == "" || pr.HeadBranch == pr.BaseBranch {
		return nil, ErrInvalidInput
	}
	if pr.ID == "" {
		pr.ID = NewID("pr")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q().WithTx(tx)

	// Serialize PR numbering per repository via row lock on repos.
	if _, err := q.LockRepoForPullNumber(ctx, pr.RepoID); err != nil {
		return nil, mapPGError(err)
	}
	nextNum, err := q.NextPullRequestNumber(ctx, pr.RepoID)
	if err != nil {
		return nil, err
	}
	pr.Number = int(nextNum)
	pr.State = "open"

	if _, err := q.InsertPullRequest(ctx, sqlcdb.InsertPullRequestParams{
		ID:           pr.ID,
		RepoID:       pr.RepoID,
		Number:       int32(pr.Number),
		Title:        pr.Title,
		Body:         pr.Body,
		AuthorID:     nullString(pr.AuthorID),
		HeadBranch:   pr.HeadBranch,
		BaseBranch:   pr.BaseBranch,
		HeadSnapshot: pr.HeadSnapshot,
		BaseSnapshot: pr.BaseSnapshot,
	}); err != nil {
		return nil, mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetPullRequestByNumber(ctx, pr.RepoID, pr.Number)
}

func (s *Store) GetPullRequestByNumber(ctx context.Context, repoID string, number int) (*PullRequest, error) {
	row, err := s.q().GetPullRequestByNumber(ctx, sqlcdb.GetPullRequestByNumberParams{
		RepoID: repoID,
		Number: int32(number),
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	pr := prFromFields(
		row.ID, row.RepoID, row.Number, row.Title, row.Body,
		row.AuthorID, row.AuthorHandle, row.HeadBranch, row.BaseBranch, row.HeadSnapshot, row.BaseSnapshot,
		row.State, row.MergedSnapshot, row.MergedBy, row.MergedAt, row.CreatedAt, row.UpdatedAt,
	)
	return &pr, nil
}

func (s *Store) ListPullRequests(ctx context.Context, repoID, state string) ([]PullRequest, error) {
	if state == "" || state == "all" {
		rows, err := s.q().ListPullRequests(ctx, repoID)
		if err != nil {
			return nil, err
		}
		out := make([]PullRequest, 0, len(rows))
		for _, row := range rows {
			out = append(out, prFromFields(
				row.ID, row.RepoID, row.Number, row.Title, row.Body,
				row.AuthorID, row.AuthorHandle, row.HeadBranch, row.BaseBranch, row.HeadSnapshot, row.BaseSnapshot,
				row.State, row.MergedSnapshot, row.MergedBy, row.MergedAt, row.CreatedAt, row.UpdatedAt,
			))
		}
		return out, nil
	}
	rows, err := s.q().ListPullRequestsByState(ctx, sqlcdb.ListPullRequestsByStateParams{
		RepoID: repoID,
		State:  state,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PullRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, prFromFields(
			row.ID, row.RepoID, row.Number, row.Title, row.Body,
			row.AuthorID, row.AuthorHandle, row.HeadBranch, row.BaseBranch, row.HeadSnapshot, row.BaseSnapshot,
			row.State, row.MergedSnapshot, row.MergedBy, row.MergedAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	return out, nil
}

// SearchPullRequests filters pull requests in a repository by state ("open",
// "merged", "closed", or "all"), optional search query q (matching title,
// #number, branches, or author handle), and optional exact author handle.
func (s *Store) SearchPullRequests(ctx context.Context, repoID, state, q, author string) ([]PullRequest, error) {
	if state == "" {
		state = "all"
	}
	author = strings.TrimPrefix(strings.TrimSpace(author), "@")
	qPattern := ""
	if trimmed := strings.TrimSpace(q); trimmed != "" {
		qPattern = escapeLikePattern(trimmed)
	}
	rows, err := s.q().SearchPullRequests(ctx, sqlcdb.SearchPullRequestsParams{
		RepoID: repoID,
		State:  state,
		Author: author,
		Q:      qPattern,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PullRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, prFromFields(
			row.ID, row.RepoID, row.Number, row.Title, row.Body,
			row.AuthorID, row.AuthorHandle, row.HeadBranch, row.BaseBranch, row.HeadSnapshot, row.BaseSnapshot,
			row.State, row.MergedSnapshot, row.MergedBy, row.MergedAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	return out, nil
}

// ListPullRequestAuthors returns distinct author handles for pull requests in repoID.
func (s *Store) ListPullRequestAuthors(ctx context.Context, repoID string) ([]string, error) {
	return s.q().ListPullRequestAuthors(ctx, repoID)
}

// ListOpenPullRequestsForUser returns open pull requests across repositories
// the user owns or collaborates on, plus any PRs they authored, newest first.
func (s *Store) ListOpenPullRequestsForUser(ctx context.Context, userID string, limit int) ([]DashboardPullRequest, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.q().ListOpenPullRequestsForUser(ctx, sqlcdb.ListOpenPullRequestsForUserParams{
		UserID: userID,
		Lim:    int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]DashboardPullRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, DashboardPullRequest{
			ID:             row.ID,
			RepoID:         row.RepoID,
			RepoOwner:      row.RepoOwner,
			RepoName:       row.RepoName,
			Number:         int(row.Number),
			Title:          row.Title,
			Body:           row.Body,
			AuthorID:       derefString(row.AuthorID),
			AuthorHandle:   row.AuthorHandle,
			HeadBranch:     row.HeadBranch,
			BaseBranch:     row.BaseBranch,
			HeadSnapshot:   row.HeadSnapshot,
			BaseSnapshot:   row.BaseSnapshot,
			State:          row.State,
			MergedSnapshot: row.MergedSnapshot,
			MergedBy:       derefString(row.MergedBy),
			MergedAt:       timePtr(row.MergedAt),
			CreatedAt:      row.CreatedAt,
			UpdatedAt:      row.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Store) CountPullRequestsByState(ctx context.Context, repoID string) (openCount, mergedCount, closedCount int, err error) {
	rows, err := s.q().CountPullRequestsByState(ctx, repoID)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, row := range rows {
		switch row.State {
		case "open":
			openCount = int(row.Count)
		case "merged":
			mergedCount = int(row.Count)
		case "closed":
			closedCount = int(row.Count)
		}
	}
	return openCount, mergedCount, closedCount, nil
}

func (s *Store) MarkPullRequestMerged(ctx context.Context, prID, headSnap, baseSnap, mergedSnap, mergedByUserID string) error {
	n, err := s.q().MarkPullRequestMerged(ctx, sqlcdb.MarkPullRequestMergedParams{
		ID:             prID,
		HeadSnapshot:   headSnap,
		BaseSnapshot:   baseSnap,
		MergedSnapshot: mergedSnap,
		MergedBy:       nullString(mergedByUserID),
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) SetPullRequestState(ctx context.Context, prID, expectedState, newState string) error {
	n, err := s.q().SetPullRequestState(ctx, sqlcdb.SetPullRequestStateParams{
		ID:      prID,
		State:   expectedState,
		State_2: newState,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) UpdatePullRequest(ctx context.Context, prID, title, body string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return ErrInvalidInput
	}
	n, err := s.q().UpdatePullRequest(ctx, sqlcdb.UpdatePullRequestParams{
		ID:    prID,
		Title: title,
		Body:  body,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdatePullRequestBaseBranch retargets an open pull request to a new base
// branch and records the branch's current snapshot as base_snapshot.
func (s *Store) UpdatePullRequestBaseBranch(ctx context.Context, prID, baseBranch, baseSnapshot string) error {
	baseBranch = strings.TrimSpace(baseBranch)
	if baseBranch == "" || baseSnapshot == "" {
		return ErrInvalidInput
	}
	n, err := s.q().UpdatePullRequestBaseBranch(ctx, sqlcdb.UpdatePullRequestBaseBranchParams{
		ID:           prID,
		BaseBranch:   baseBranch,
		BaseSnapshot: baseSnapshot,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}

// RetargetOpenChildPullRequests moves every open PR in repoID whose base_branch
// is oldBase onto newBase and pins its base_snapshot to newBaseSnapshot
// (skipping any PR whose head_branch already equals newBase). Returns the
// retargeted PRs.
func (s *Store) RetargetOpenChildPullRequests(ctx context.Context, repoID, oldBase, newBase, newBaseSnapshot string) ([]PullRequest, error) {
	oldBase = strings.TrimSpace(oldBase)
	newBase = strings.TrimSpace(newBase)
	if repoID == "" || oldBase == "" || newBase == "" || oldBase == newBase {
		return nil, nil
	}
	rows, err := s.q().RetargetOpenChildPullRequests(ctx, sqlcdb.RetargetOpenChildPullRequestsParams{
		RepoID:       repoID,
		BaseBranch:   oldBase,
		BaseBranch_2: newBase,
		BaseSnapshot: newBaseSnapshot,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PullRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, prFromFields(
			row.ID, row.RepoID, row.Number, row.Title, row.Body,
			row.AuthorID, "", row.HeadBranch, row.BaseBranch, row.HeadSnapshot, row.BaseSnapshot,
			row.State, row.MergedSnapshot, row.MergedBy, row.MergedAt, row.CreatedAt, row.UpdatedAt,
		))
	}
	return out, nil
}

func (s *Store) CreatePRComment(ctx context.Context, prID, authorID, body string) (*PRComment, error) {
	return s.CreatePRCommentAnchored(ctx, PRComment{
		PRID:     prID,
		AuthorID: authorID,
		Body:     body,
	})
}

func (s *Store) CreatePRCommentAnchored(ctx context.Context, c PRComment) (*PRComment, error) {
	c.Body = strings.TrimSpace(c.Body)
	if c.Body == "" {
		return nil, ErrInvalidInput
	}
	if c.ID == "" {
		c.ID = NewID("prc")
	}
	createdAt, err := s.q().InsertPRComment(ctx, sqlcdb.InsertPRCommentParams{
		ID:           c.ID,
		PrID:         c.PRID,
		AuthorID:     nullString(c.AuthorID),
		Body:         c.Body,
		SnapshotHash: c.SnapshotHash,
		FilePath:     c.FilePath,
		AnchorKind:   c.AnchorKind,
		Side:         c.Side,
		LineStart:    int32(c.LineStart),
		LineEnd:      int32(c.LineEnd),
		Quote:        c.Quote,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	c.CreatedAt = createdAt
	if c.AuthorID != "" {
		if u, err := s.GetUserByID(ctx, c.AuthorID); err == nil {
			c.AuthorHandle = u.Handle
		}
	}
	return &c, nil
}

func (s *Store) ListPRComments(ctx context.Context, prID string) ([]PRComment, error) {
	rows, err := s.q().ListPRComments(ctx, prID)
	if err != nil {
		return nil, err
	}
	out := make([]PRComment, 0, len(rows))
	for _, row := range rows {
		out = append(out, PRComment{
			ID:           row.ID,
			PRID:         row.PrID,
			AuthorID:     derefString(row.AuthorID),
			AuthorHandle: row.AuthorHandle,
			Body:         row.Body,
			SnapshotHash: row.SnapshotHash,
			FilePath:     row.FilePath,
			AnchorKind:   row.AnchorKind,
			Side:         row.Side,
			LineStart:    int(row.LineStart),
			LineEnd:      int(row.LineEnd),
			Quote:        row.Quote,
			CreatedAt:    row.CreatedAt,
		})
	}
	return out, nil
}

func (s *Store) GetPRCommentByID(ctx context.Context, prID, commentID string) (*PRComment, error) {
	row, err := s.q().GetPRCommentByID(ctx, sqlcdb.GetPRCommentByIDParams{PrID: prID, ID: commentID})
	if err != nil {
		return nil, mapPGError(err)
	}
	return &PRComment{
		ID:           row.ID,
		PRID:         row.PrID,
		AuthorID:     derefString(row.AuthorID),
		AuthorHandle: row.AuthorHandle,
		Body:         row.Body,
		SnapshotHash: row.SnapshotHash,
		FilePath:     row.FilePath,
		AnchorKind:   row.AnchorKind,
		Side:         row.Side,
		LineStart:    int(row.LineStart),
		LineEnd:      int(row.LineEnd),
		Quote:        row.Quote,
		CreatedAt:    row.CreatedAt,
	}, nil
}

func (s *Store) UpdatePRComment(ctx context.Context, prID, commentID, body string) error {
	body = strings.TrimSpace(body)
	if body == "" {
		return ErrInvalidInput
	}
	n, err := s.q().UpdatePRComment(ctx, sqlcdb.UpdatePRCommentParams{
		PrID: prID,
		ID:   commentID,
		Body: body,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeletePRComment(ctx context.Context, prID, commentID string) error {
	n, err := s.q().DeletePRComment(ctx, sqlcdb.DeletePRCommentParams{PrID: prID, ID: commentID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- PR Reviews ---

func (s *Store) CreatePRReview(ctx context.Context, rev PRReview) (*PRReview, error) {
	if strings.TrimSpace(rev.PRID) == "" || strings.TrimSpace(rev.ReviewerID) == "" {
		return nil, ErrInvalidInput
	}
	switch rev.State {
	case "approved", "changes_requested", "commented":
	default:
		return nil, ErrInvalidInput
	}
	if rev.ID == "" {
		rev.ID = NewID("prv")
	}
	rev.Body = strings.TrimSpace(rev.Body)
	rev.SnapshotHash = strings.TrimSpace(rev.SnapshotHash)
	createdAt, err := s.q().InsertPRReview(ctx, sqlcdb.InsertPRReviewParams{
		ID:           rev.ID,
		PrID:         rev.PRID,
		ReviewerID:   &rev.ReviewerID,
		State:        rev.State,
		Body:         rev.Body,
		SnapshotHash: rev.SnapshotHash,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	rev.CreatedAt = createdAt
	if u, err := s.GetUserByID(ctx, rev.ReviewerID); err == nil {
		rev.ReviewerHandle = u.Handle
	}
	return &rev, nil
}

func (s *Store) ListPRReviews(ctx context.Context, prID string) ([]PRReview, error) {
	rows, err := s.q().ListPRReviews(ctx, prID)
	if err != nil {
		return nil, err
	}
	out := make([]PRReview, 0, len(rows))
	for _, row := range rows {
		out = append(out, PRReview{
			ID:             row.ID,
			PRID:           row.PrID,
			ReviewerID:     derefString(row.ReviewerID),
			ReviewerHandle: row.ReviewerHandle,
			State:          row.State,
			Body:           row.Body,
			SnapshotHash:   row.SnapshotHash,
			CreatedAt:      row.CreatedAt,
		})
	}
	return out, nil
}

// ListBindingPRReviews returns the latest binding (approved or
// changes_requested) verdict per reviewer for a pull request. It excludes
// commented reviews, the PR author, suspended users, deleted reviewers, and
// reviewers who no longer hold write/admin access to the repository. There is
// intentionally no LIMIT so merge gating can never be truncated.
func (s *Store) ListBindingPRReviews(ctx context.Context, repoID, prID string) ([]PRReview, error) {
	rows, err := s.q().ListBindingPRReviews(ctx, sqlcdb.ListBindingPRReviewsParams{
		RepoID: repoID,
		PrID:   prID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PRReview, 0, len(rows))
	for _, row := range rows {
		out = append(out, PRReview{
			ID:             row.ID,
			PRID:           row.PrID,
			ReviewerID:     derefString(row.ReviewerID),
			ReviewerHandle: row.ReviewerHandle,
			State:          row.State,
			Body:           row.Body,
			SnapshotHash:   row.SnapshotHash,
			CreatedAt:      row.CreatedAt,
		})
	}
	return out, nil
}

// --- Early-Access Waitlist ---

func (s *Store) UpsertWaitlistRequest(ctx context.Context, email, note string) (*WaitlistRequest, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, ErrInvalidInput
	}
	note = strings.TrimSpace(note)
	row, err := s.q().UpsertWaitlistRequest(ctx, sqlcdb.UpsertWaitlistRequestParams{
		ID:    NewID("wl"),
		Email: email,
		Note:  note,
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	req := waitlistFromModel(row)
	return &req, nil
}

func (s *Store) GetWaitlistRequest(ctx context.Context, id string) (*WaitlistRequest, error) {
	row, err := s.q().GetWaitlistRequest(ctx, id)
	if err != nil {
		return nil, mapPGError(err)
	}
	req := waitlistFromModel(row)
	return &req, nil
}

func (s *Store) ListWaitlistRequests(ctx context.Context) ([]WaitlistRequest, error) {
	rows, err := s.q().ListWaitlistRequests(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]WaitlistRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, waitlistFromModel(row))
	}
	return out, nil
}

// MarkWaitlistStatus transitions a pending waitlist request to a new status.
// It returns ErrConflict when the row is no longer pending (so stale admin
// tabs can never overwrite an invited request to dismissed) and ErrNotFound
// when the row does not exist.
func (s *Store) MarkWaitlistStatus(ctx context.Context, id, status string) error {
	switch status {
	case "pending", "invited", "dismissed":
	default:
		return ErrInvalidInput
	}
	n, err := s.q().MarkWaitlistStatus(ctx, sqlcdb.MarkWaitlistStatusParams{ID: id, Status: status})
	if err != nil {
		return err
	}
	if n == 0 {
		exists, err := s.q().WaitlistRequestExists(ctx, id)
		if err != nil {
			return err
		}
		if exists {
			return ErrConflict
		}
		return ErrNotFound
	}
	return nil
}

// MarkWaitlistDismissed dismisses a still-pending waitlist request.
func (s *Store) MarkWaitlistDismissed(ctx context.Context, id string) error {
	return s.MarkWaitlistStatus(ctx, id, "dismissed")
}

// ApproveWaitlistAndCreateInvite atomically transitions a pending waitlist
// request to 'invited' and inserts a single-use invite in the same DB
// transaction. It returns ErrConflict if the request is no longer pending, so
// concurrent approvals can never mint duplicate invites.
func (s *Store) ApproveWaitlistAndCreateInvite(ctx context.Context, waitlistID, createdByUserID, note string) (*WaitlistRequest, *Invite, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q().WithTx(tx)

	reqRow, err := q.MarkWaitlistInvited(ctx, waitlistID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrConflict
		}
		return nil, nil, mapPGError(err)
	}
	req := waitlistFromModel(reqRow)

	inv := Invite{
		Code:       NewID("inv"),
		CreatedBy:  createdByUserID,
		Note:       strings.TrimSpace(note),
		TargetHint: req.Email,
		MaxUses:    1,
	}
	row, err := q.InsertInvite(ctx, sqlcdb.InsertInviteParams{
		Code:       inv.Code,
		CreatedBy:  nullString(inv.CreatedBy),
		Note:       inv.Note,
		TargetHint: inv.TargetHint,
		MaxUses:    int32(inv.MaxUses),
		ExpiresAt:  pgTime(inv.ExpiresAt),
	})
	if err != nil {
		return nil, nil, mapPGError(err)
	}
	inv.Uses = int(row.Uses)
	inv.CreatedAt = row.CreatedAt
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return &req, &inv, nil
}
