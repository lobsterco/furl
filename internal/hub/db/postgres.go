package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store wraps a pgx connection pool for the furl Hub control plane.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects to Postgres and applies embedded Goose migrations.
func Open(ctx context.Context, databaseURL string) (*Store, error) {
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
	if err := Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{pool: pool}, nil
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

	if p.BootstrapFirstAdmin {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(73829104)`); err != nil {
			return nil, err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil {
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
		var creator *string
		err := tx.QueryRow(ctx, `
			UPDATE invites
			SET uses = uses + 1
			WHERE code = $1
			  AND revoked_at IS NULL
			  AND (expires_at IS NULL OR expires_at > now())
			  AND uses < max_uses
			RETURNING created_by
		`, code).Scan(&creator)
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
	err = tx.QueryRow(ctx, `
		INSERT INTO users (id, handle, email, email_verified_at, display_name, avatar_url, password_hash, github_id, github_login, is_admin, invited_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING created_at, updated_at
	`, u.ID, u.Handle, nullString(u.Email), verifiedAt, u.DisplayName, u.AvatarURL, nullString(u.PasswordHash),
		u.GitHubID, nullString(u.GitHubLogin), u.IsAdmin, invitedBy).Scan(&u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &u, nil
}

func scanUser(row pgx.Row) (*User, error) {
	var (
		u         User
		email     *string
		pwHash    *string
		ghLogin   *string
		invitedBy *string
	)
	err := row.Scan(
		&u.ID, &u.Handle, &email, &u.EmailVerifiedAt, &u.DisplayName, &u.AvatarURL,
		&pwHash, &u.GitHubID, &ghLogin, &u.IsAdmin, &invitedBy, &u.SuspendedAt,
		&u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	u.Email = derefString(email)
	u.PasswordHash = derefString(pwHash)
	u.GitHubLogin = derefString(ghLogin)
	u.InvitedBy = derefString(invitedBy)
	return &u, nil
}

const userColumns = `id, handle, email, email_verified_at, display_name, avatar_url, password_hash, github_id, github_login, is_admin, invited_by, suspended_at, created_at, updated_at`

func (s *Store) GetUserByID(ctx context.Context, id string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, id))
}

func (s *Store) GetUserByHandle(ctx context.Context, handle string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE lower(handle) = lower($1)`, strings.TrimSpace(handle)))
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, ErrNotFound
	}
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE lower(email) = lower($1) LIMIT 1`, email))
}

func (s *Store) GetUserByLogin(ctx context.Context, login string) (*User, error) {
	login = strings.TrimSpace(login)
	return scanUser(s.pool.QueryRow(ctx, `
		SELECT `+userColumns+` FROM users
		WHERE lower(handle) = lower($1) OR lower(email) = lower($1)
		LIMIT 1
	`, login))
}

func (s *Store) GetUserByGitHubID(ctx context.Context, ghID int64) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE github_id = $1`, ghID))
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+userColumns+` FROM users ORDER BY created_at ASC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

func (s *Store) SetUserAdmin(ctx context.Context, userID string, isAdmin bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE users SET is_admin = $2, updated_at = now() WHERE id = $1`, userID, isAdmin)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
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

	var tag pgconn.CommandTag
	if suspended {
		tag, err = tx.Exec(ctx, `UPDATE users SET suspended_at = now(), updated_at = now() WHERE id = $1`, userID)
	} else {
		tag, err = tx.Exec(ctx, `UPDATE users SET suspended_at = NULL, updated_at = now() WHERE id = $1`, userID)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if suspended {
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// DeleteUser removes a user row; foreign keys cascade or null out dependent
// records according to the schema.
func (s *Store) DeleteUser(ctx context.Context, userID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkEmailVerified marks a user's email verified when it still matches the
// token's bound email, optionally granting is_admin=true when the verified
// address matches HUB_ADMIN_EMAILS.
func (s *Store) MarkEmailVerified(ctx context.Context, userID, email string, grantAdmin bool) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `
		UPDATE users
		SET email_verified_at = coalesce(email_verified_at, now()),
		    is_admin = CASE WHEN $3 THEN TRUE ELSE is_admin END,
		    updated_at = now()
		WHERE id = $1 AND lower(email) = lower($2)
		RETURNING `+userColumns, userID, strings.TrimSpace(email), grantAdmin))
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

	tag, err := tx.Exec(ctx, `
		UPDATE users
		SET password_hash = $2,
		    email_verified_at = coalesce(email_verified_at, now()),
		    is_admin = CASE WHEN $4 THEN TRUE ELSE is_admin END,
		    updated_at = now()
		WHERE id = $1 AND lower(email) = lower($3)
	`, userID, passwordHash, strings.TrimSpace(email), grantAdmin)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE api_tokens SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CreateEmailToken(ctx context.Context, tokenHash, userID, email, purpose string, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO email_tokens (token_hash, user_id, email, purpose, expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`, tokenHash, userID, strings.TrimSpace(email), purpose, expiresAt)
	return mapPGError(err)
}

// ConsumeEmailToken atomically marks a matching unused, unexpired token as
// used and returns its (userID, email).
func (s *Store) ConsumeEmailToken(ctx context.Context, tokenHash, purpose string) (userID, email string, err error) {
	err = s.pool.QueryRow(ctx, `
		UPDATE email_tokens
		SET used_at = now()
		WHERE token_hash = $1
		  AND purpose = $2
		  AND used_at IS NULL
		  AND expires_at > now()
		RETURNING user_id, email
	`, tokenHash, purpose).Scan(&userID, &email)
	if err != nil {
		return "", "", mapPGError(err)
	}
	return userID, email, nil
}

// PeekEmailToken checks whether an email token is currently valid without
// consuming it (used by GET confirmation pages so email link-scanners cannot
// burn single-use tokens).
func (s *Store) PeekEmailToken(ctx context.Context, tokenHash, purpose string) (userID, email string, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT user_id, email
		FROM email_tokens
		WHERE token_hash = $1
		  AND purpose = $2
		  AND used_at IS NULL
		  AND expires_at > now()
	`, tokenHash, purpose).Scan(&userID, &email)
	if err != nil {
		return "", "", mapPGError(err)
	}
	return userID, email, nil
}

// RecentEmailTokenCount counts tokens issued for (userID, purpose) since cutoff
// to bound outgoing email sends per account.
func (s *Store) RecentEmailTokenCount(ctx context.Context, userID, purpose string, since time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM email_tokens
		WHERE user_id = $1 AND purpose = $2 AND created_at >= $3
	`, userID, purpose, since).Scan(&n)
	return n, err
}

func (s *Store) LinkGitHubAccount(ctx context.Context, userID string, ghID int64, ghLogin, avatarURL string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE users
		SET github_id = $2,
		    github_login = $3,
		    avatar_url = CASE WHEN avatar_url = '' THEN $4 ELSE avatar_url END,
		    updated_at = now()
		WHERE id = $1 AND (github_id IS NULL OR github_id = $2)
	`, userID, ghID, ghLogin, avatarURL)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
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
	err := s.pool.QueryRow(ctx, `
		INSERT INTO invites (code, created_by, note, target_hint, max_uses, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING uses, created_at
	`, inv.Code, nullString(inv.CreatedBy), inv.Note, inv.TargetHint, inv.MaxUses, inv.ExpiresAt).
		Scan(&inv.Uses, &inv.CreatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &inv, nil
}

func (s *Store) GetInvite(ctx context.Context, code string) (*Invite, error) {
	var (
		inv       Invite
		createdBy *string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT code, created_by, note, target_hint, max_uses, uses, expires_at, revoked_at, created_at
		FROM invites WHERE code = $1
	`, strings.TrimSpace(code)).Scan(
		&inv.Code, &createdBy, &inv.Note, &inv.TargetHint, &inv.MaxUses,
		&inv.Uses, &inv.ExpiresAt, &inv.RevokedAt, &inv.CreatedAt,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	inv.CreatedBy = derefString(createdBy)
	return &inv, nil
}

func (s *Store) ListInvites(ctx context.Context) ([]Invite, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT code, created_by, note, target_hint, max_uses, uses, expires_at, revoked_at, created_at
		FROM invites ORDER BY created_at DESC LIMIT 200
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		var createdBy *string
		if err := rows.Scan(&inv.Code, &createdBy, &inv.Note, &inv.TargetHint, &inv.MaxUses,
			&inv.Uses, &inv.ExpiresAt, &inv.RevokedAt, &inv.CreatedAt); err != nil {
			return nil, err
		}
		inv.CreatedBy = derefString(createdBy)
		out = append(out, inv)
	}
	return out, rows.Err()
}

// FindActiveInviteByEmail returns the newest active invite targeting email.
func (s *Store) FindActiveInviteByEmail(ctx context.Context, email string) (*Invite, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, ErrNotFound
	}
	var (
		inv       Invite
		createdBy *string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT code, created_by, note, target_hint, max_uses, uses, expires_at, revoked_at, created_at
		FROM invites
		WHERE lower(target_hint) = lower($1)
		  AND revoked_at IS NULL
		  AND uses < max_uses
		  AND (expires_at IS NULL OR expires_at > now())
		ORDER BY created_at DESC
		LIMIT 1
	`, email).Scan(
		&inv.Code, &createdBy, &inv.Note, &inv.TargetHint, &inv.MaxUses,
		&inv.Uses, &inv.ExpiresAt, &inv.RevokedAt, &inv.CreatedAt,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	inv.CreatedBy = derefString(createdBy)
	return &inv, nil
}

func (s *Store) RevokeInvite(ctx context.Context, code string) error {
	_, err := s.pool.Exec(ctx, `UPDATE invites SET revoked_at = now() WHERE code = $1 AND revoked_at IS NULL`, code)
	return err
}

// --- Sessions, API Tokens & CLI Device Codes ---

func (s *Store) CreateSession(ctx context.Context, tokenHash, userID, userAgent string, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sessions (token_hash, user_id, user_agent, expires_at)
		VALUES ($1, $2, $3, $4)
	`, tokenHash, userID, userAgent, expiresAt)
	return err
}

func (s *Store) GetUserBySessionHash(ctx context.Context, tokenHash string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `
		SELECT u.id, u.handle, u.email, u.email_verified_at, u.display_name, u.avatar_url,
		       u.password_hash, u.github_id, u.github_login, u.is_admin, u.invited_by,
		       u.suspended_at, u.created_at, u.updated_at
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > now()
	`, tokenHash))
	if err != nil {
		return nil, err
	}
	if u.SuspendedAt != nil {
		return nil, ErrNotFound
	}
	return u, nil
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash)
	return err
}

func (s *Store) CreateAPIToken(ctx context.Context, t APIToken) (*APIToken, error) {
	if t.ID == "" {
		t.ID = NewID("tok")
	}
	if t.Scopes == "" {
		t.Scopes = "repo:write"
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO api_tokens (id, user_id, name, token_prefix, token_hash, scopes, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING created_at
	`, t.ID, t.UserID, t.Name, t.TokenPrefix, t.TokenHash, t.Scopes, t.ExpiresAt).Scan(&t.CreatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &t, nil
}

func (s *Store) AuthenticateAPIToken(ctx context.Context, tokenHash string) (*User, *APIToken, error) {
	var (
		u         User
		tok       APIToken
		email     *string
		pwHash    *string
		ghLogin   *string
		invitedBy *string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT u.id, u.handle, u.email, u.email_verified_at, u.display_name, u.avatar_url,
		       u.password_hash, u.github_id, u.github_login, u.is_admin, u.invited_by,
		       u.suspended_at, u.created_at, u.updated_at,
		       t.id, t.user_id, t.name, t.token_prefix, t.token_hash, t.scopes,
		       t.last_used_at, t.expires_at, t.revoked_at, t.created_at
		FROM api_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = $1
		  AND t.revoked_at IS NULL
		  AND (t.expires_at IS NULL OR t.expires_at > now())
	`, tokenHash).Scan(
		&u.ID, &u.Handle, &email, &u.EmailVerifiedAt, &u.DisplayName, &u.AvatarURL,
		&pwHash, &u.GitHubID, &ghLogin, &u.IsAdmin, &invitedBy, &u.SuspendedAt,
		&u.CreatedAt, &u.UpdatedAt,
		&tok.ID, &tok.UserID, &tok.Name, &tok.TokenPrefix, &tok.TokenHash, &tok.Scopes,
		&tok.LastUsedAt, &tok.ExpiresAt, &tok.RevokedAt, &tok.CreatedAt,
	)
	if err != nil {
		return nil, nil, mapPGError(err)
	}
	u.Email = derefString(email)
	u.PasswordHash = derefString(pwHash)
	u.GitHubLogin = derefString(ghLogin)
	u.InvitedBy = derefString(invitedBy)
	if u.SuspendedAt != nil {
		return nil, nil, ErrNotFound
	}
	if tok.LastUsedAt == nil || time.Since(*tok.LastUsedAt) >= 5*time.Minute {
		_, _ = s.pool.Exec(ctx, `
			UPDATE api_tokens SET last_used_at = now()
			WHERE id = $1
			  AND (last_used_at IS NULL OR last_used_at < now() - interval '5 minutes')
		`, tok.ID)
	}
	return &u, &tok, nil
}

func (s *Store) ListAPITokens(ctx context.Context, userID string) ([]APIToken, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, name, token_prefix, token_hash, scopes, last_used_at, expires_at, revoked_at, created_at
		FROM api_tokens
		WHERE user_id = $1 AND revoked_at IS NULL
		ORDER BY created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name, &t.TokenPrefix, &t.TokenHash, &t.Scopes,
			&t.LastUsedAt, &t.ExpiresAt, &t.RevokedAt, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) RevokeAPIToken(ctx context.Context, userID, tokenID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL
	`, tokenID, userID)
	return err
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
	err := s.pool.QueryRow(ctx, `
		INSERT INTO user_ssh_keys (id, user_id, title, public_key, fingerprint)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at
	`, key.ID, key.UserID, key.Title, key.PublicKey, key.Fingerprint).Scan(&key.CreatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &key, nil
}

func (s *Store) ListUserSSHKeys(ctx context.Context, userID string) ([]UserSSHKey, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, title, public_key, fingerprint, created_at
		FROM user_ssh_keys
		WHERE user_id = $1
		ORDER BY created_at DESC, id DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserSSHKey
	for rows.Next() {
		var k UserSSHKey
		if err := rows.Scan(&k.ID, &k.UserID, &k.Title, &k.PublicKey, &k.Fingerprint, &k.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) DeleteUserSSHKey(ctx context.Context, userID, keyID string) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM user_ssh_keys
		WHERE id = $1 AND user_id = $2
	`, keyID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAllowedSigningKeysForRepo returns the registered SSH signing keys for the
// repository owner and collaborators with write/admin role, excluding
// suspended users.
func (s *Store) ListAllowedSigningKeysForRepo(ctx context.Context, repoID string) ([]RepoSigningKey, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT k.public_key, COALESCE(u.email, ''), u.handle
		FROM user_ssh_keys k
		JOIN users u ON u.id = k.user_id
		JOIN repos r ON r.id = $1
		WHERE u.suspended_at IS NULL
		  AND (
			r.owner_id = u.id
			OR EXISTS (
				SELECT 1 FROM repo_collaborators c
				WHERE c.repo_id = r.id
				  AND c.user_id = u.id
				  AND c.role IN ('write', 'admin')
			)
		  )
		ORDER BY k.created_at ASC, k.id ASC
	`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoSigningKey
	for rows.Next() {
		var k RepoSigningKey
		if err := rows.Scan(&k.PublicKey, &k.UserEmail, &k.UserHandle); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) CreateDeviceCode(ctx context.Context, deviceCodeHash, userCode string, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO device_codes (device_code_hash, user_code, expires_at)
		VALUES ($1, $2, $3)
	`, deviceCodeHash, strings.ToUpper(strings.TrimSpace(userCode)), expiresAt)
	return mapPGError(err)
}

func (s *Store) ApproveDeviceCode(ctx context.Context, userCode, userID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE device_codes
		SET user_id = $2, approved_at = now()
		WHERE user_code = $1
		  AND approved_at IS NULL
		  AND consumed_at IS NULL
		  AND expires_at > now()
	`, strings.ToUpper(strings.TrimSpace(userCode)), userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ConsumeApprovedDeviceCode atomically consumes an approved device code and
// returns the approving user's ID. Returns (userID, approved, err).
func (s *Store) ConsumeApprovedDeviceCode(ctx context.Context, deviceCodeHash string) (string, bool, error) {
	var userID *string
	err := s.pool.QueryRow(ctx, `
		UPDATE device_codes
		SET consumed_at = now()
		WHERE device_code_hash = $1
		  AND approved_at IS NOT NULL
		  AND consumed_at IS NULL
		  AND expires_at > now()
		RETURNING user_id
	`, deviceCodeHash).Scan(&userID)
	if err == nil {
		return derefString(userID), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	// Check whether the device code still exists and is merely pending.
	var exists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM device_codes
			WHERE device_code_hash = $1 AND consumed_at IS NULL AND expires_at > now()
		)
	`, deviceCodeHash).Scan(&exists); err != nil {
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
	err := s.pool.QueryRow(ctx, `
		INSERT INTO repos (
			id, owner_id, name, description, visibility, storage_mode,
			storage_prefix, storage_uri, storage_endpoint, storage_path_style,
			default_branch, webhook_url, webhook_secret
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		RETURNING created_at, updated_at
	`, r.ID, r.OwnerID, r.Name, r.Description, r.Visibility, r.StorageMode,
		r.StoragePrefix, r.StorageURI, r.StorageEndpoint, r.StoragePathStyle,
		r.DefaultBranch, r.WebhookURL, r.WebhookSecret).Scan(&r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return s.GetRepoByID(ctx, r.ID)
}

const repoSelect = `
	SELECT r.id, r.owner_id, u.handle, r.name, r.description, r.visibility,
	       r.storage_mode, r.storage_prefix, r.storage_uri, r.storage_endpoint, r.storage_path_style,
	       r.default_branch, r.webhook_url, r.webhook_secret, r.star_count, r.logical_bytes, r.physical_bytes,
	       r.last_push_at, r.created_at, r.updated_at
	FROM repos r
	JOIN users u ON u.id = r.owner_id
`

func scanRepo(row pgx.Row) (*Repo, error) {
	var r Repo
	err := row.Scan(
		&r.ID, &r.OwnerID, &r.OwnerHandle, &r.Name, &r.Description, &r.Visibility,
		&r.StorageMode, &r.StoragePrefix, &r.StorageURI, &r.StorageEndpoint, &r.StoragePathStyle,
		&r.DefaultBranch, &r.WebhookURL, &r.WebhookSecret, &r.StarCount, &r.LogicalBytes, &r.PhysicalBytes,
		&r.LastPushAt, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &r, nil
}

func (s *Store) GetRepoByID(ctx context.Context, id string) (*Repo, error) {
	return scanRepo(s.pool.QueryRow(ctx, repoSelect+` WHERE r.id = $1`, id))
}

func (s *Store) GetRepoByOwnerName(ctx context.Context, ownerHandle, repoName string) (*Repo, error) {
	return scanRepo(s.pool.QueryRow(ctx, repoSelect+` WHERE lower(u.handle) = lower($1) AND lower(r.name) = lower($2)`,
		strings.TrimSpace(ownerHandle), strings.TrimSpace(repoName)))
}

func (s *Store) ListReposForUser(ctx context.Context, userID string) ([]Repo, error) {
	rows, err := s.pool.Query(ctx, repoSelect+`
		WHERE r.owner_id = $1
		   OR EXISTS (SELECT 1 FROM repo_collaborators c WHERE c.repo_id = r.id AND c.user_id = $1)
		ORDER BY coalesce(r.last_push_at, r.updated_at) DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *Store) CountReposByOwner(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM repos WHERE owner_id = $1`, userID).Scan(&n)
	return n, err
}

func (s *Store) ListPublicRepos(ctx context.Context, limit int) ([]Repo, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, repoSelect+`
		WHERE r.visibility = 'public'
		ORDER BY r.star_count DESC, coalesce(r.last_push_at, r.updated_at) DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *Store) ListStarredRepos(ctx context.Context, userID string) ([]Repo, error) {
	rows, err := s.pool.Query(ctx, repoSelect+`
		JOIN stars st ON st.repo_id = r.id
		WHERE st.user_id = $1
		  AND (
		    r.visibility = 'public'
		    OR r.owner_id = $1
		    OR EXISTS (SELECT 1 FROM repo_collaborators c WHERE c.repo_id = r.id AND c.user_id = $1)
		  )
		ORDER BY st.created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *Store) UpdateRepoSettings(ctx context.Context, repoID, description, visibility, defaultBranch, webhookURL string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE repos
		SET description = $2,
		    visibility = $3,
		    default_branch = $4,
		    webhook_url = $5,
		    updated_at = now()
		WHERE id = $1
	`, repoID, description, visibility, defaultBranch, webhookURL)
	return err
}

func (s *Store) UpdateRepoWebhookSecret(ctx context.Context, repoID, secret string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE repos
		SET webhook_secret = $2,
		    updated_at = now()
		WHERE id = $1
	`, repoID, strings.TrimSpace(secret))
	return err
}

func (s *Store) RecordWebhookDelivery(ctx context.Context, d WebhookDelivery) (*WebhookDelivery, error) {
	if d.ID == "" {
		d.ID = NewID("whd")
	}
	if strings.TrimSpace(d.Kind) == "" {
		d.Kind = "webhook"
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO webhook_deliveries (
			id, repo_id, integration_id, kind, event_type, target_url, payload_json,
			status_code, response_excerpt, error_text, duration_ms
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		RETURNING delivered_at
	`, d.ID, d.RepoID, nullString(d.IntegrationID), d.Kind, d.EventType, d.TargetURL, d.PayloadJSON,
		d.StatusCode, d.ResponseExcerpt, d.ErrorText, d.DurationMS).Scan(&d.DeliveredAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &d, nil
}

func (s *Store) ListWebhookDeliveries(ctx context.Context, repoID string, limit int) ([]WebhookDelivery, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, repo_id, coalesce(integration_id, ''), kind, event_type, target_url, payload_json,
		       status_code, response_excerpt, error_text, duration_ms, delivered_at
		FROM webhook_deliveries
		WHERE repo_id = $1
		ORDER BY delivered_at DESC, id DESC
		LIMIT $2
	`, repoID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebhookDelivery
	for rows.Next() {
		var d WebhookDelivery
		if err := rows.Scan(
			&d.ID, &d.RepoID, &d.IntegrationID, &d.Kind, &d.EventType, &d.TargetURL, &d.PayloadJSON,
			&d.StatusCode, &d.ResponseExcerpt, &d.ErrorText, &d.DurationMS, &d.DeliveredAt,
		); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) GetWebhookDelivery(ctx context.Context, repoID, deliveryID string) (*WebhookDelivery, error) {
	var d WebhookDelivery
	err := s.pool.QueryRow(ctx, `
		SELECT id, repo_id, coalesce(integration_id, ''), kind, event_type, target_url, payload_json,
		       status_code, response_excerpt, error_text, duration_ms, delivered_at
		FROM webhook_deliveries
		WHERE repo_id = $1 AND id = $2
	`, repoID, deliveryID).Scan(
		&d.ID, &d.RepoID, &d.IntegrationID, &d.Kind, &d.EventType, &d.TargetURL, &d.PayloadJSON,
		&d.StatusCode, &d.ResponseExcerpt, &d.ErrorText, &d.DurationMS, &d.DeliveredAt,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &d, nil
}

// --- Repo Integrations (Slack & Custom Signed Webhooks) ---

func (s *Store) ListRepoIntegrations(ctx context.Context, repoID string) ([]RepoIntegration, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, repo_id, kind, name, target_url, secret_enc, events, branch_filter, enabled, created_at, updated_at
		FROM repo_integrations
		WHERE repo_id = $1
		ORDER BY created_at ASC, id ASC
	`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoIntegration
	for rows.Next() {
		var in RepoIntegration
		if err := rows.Scan(&in.ID, &in.RepoID, &in.Kind, &in.Name, &in.TargetURL, &in.SecretEnc,
			&in.Events, &in.BranchFilter, &in.Enabled, &in.CreatedAt, &in.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func (s *Store) GetRepoIntegration(ctx context.Context, repoID, id string) (*RepoIntegration, error) {
	var in RepoIntegration
	err := s.pool.QueryRow(ctx, `
		SELECT id, repo_id, kind, name, target_url, secret_enc, events, branch_filter, enabled, created_at, updated_at
		FROM repo_integrations
		WHERE repo_id = $1 AND id = $2
	`, repoID, id).Scan(&in.ID, &in.RepoID, &in.Kind, &in.Name, &in.TargetURL, &in.SecretEnc,
		&in.Events, &in.BranchFilter, &in.Enabled, &in.CreatedAt, &in.UpdatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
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
	err := s.pool.QueryRow(ctx, `
		INSERT INTO repo_integrations (id, repo_id, kind, name, target_url, secret_enc, events, branch_filter, enabled)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		RETURNING created_at, updated_at
	`, in.ID, in.RepoID, in.Kind, strings.TrimSpace(in.Name), in.TargetURL, in.SecretEnc,
		in.Events, strings.TrimSpace(in.BranchFilter), in.Enabled).
		Scan(&in.CreatedAt, &in.UpdatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &in, nil
}

func (s *Store) DeleteRepoIntegration(ctx context.Context, repoID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM repo_integrations WHERE repo_id = $1 AND id = $2`, repoID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ToggleRepoIntegration(ctx context.Context, repoID, id string, enabled bool) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE repo_integrations SET enabled = $3, updated_at = now()
		WHERE repo_id = $1 AND id = $2
	`, repoID, id, enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Linear Integration ---

func (s *Store) GetRepoLinearIntegration(ctx context.Context, repoID string) (*RepoLinearIntegration, error) {
	var cfg RepoLinearIntegration
	err := s.pool.QueryRow(ctx, `
		SELECT repo_id, workspace_slug, team_keys, api_key_enc,
		       auto_attach_pr, transition_on_open, transition_on_merge, only_closing_words,
		       last_sync_status, last_sync_at, created_at, updated_at
		FROM repo_linear_integrations
		WHERE repo_id = $1
	`, repoID).Scan(&cfg.RepoID, &cfg.WorkspaceSlug, &cfg.TeamKeys, &cfg.APIKeyEnc,
		&cfg.AutoAttachPR, &cfg.TransitionOnOpen, &cfg.TransitionOnMerge, &cfg.OnlyClosingWords,
		&cfg.LastSyncStatus, &cfg.LastSyncAt, &cfg.CreatedAt, &cfg.UpdatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &cfg, nil
}

func (s *Store) UpsertRepoLinearIntegration(ctx context.Context, cfg RepoLinearIntegration) (*RepoLinearIntegration, error) {
	teamKeys := cfg.TeamKeys
	if teamKeys == nil {
		teamKeys = []string{}
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO repo_linear_integrations (
			repo_id, workspace_slug, team_keys, api_key_enc,
			auto_attach_pr, transition_on_open, transition_on_merge, only_closing_words
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (repo_id) DO UPDATE SET
			workspace_slug = EXCLUDED.workspace_slug,
			team_keys = EXCLUDED.team_keys,
			api_key_enc = EXCLUDED.api_key_enc,
			auto_attach_pr = EXCLUDED.auto_attach_pr,
			transition_on_open = EXCLUDED.transition_on_open,
			transition_on_merge = EXCLUDED.transition_on_merge,
			only_closing_words = EXCLUDED.only_closing_words,
			updated_at = now()
		RETURNING repo_id, workspace_slug, team_keys, api_key_enc,
		          auto_attach_pr, transition_on_open, transition_on_merge, only_closing_words,
		          last_sync_status, last_sync_at, created_at, updated_at
	`, cfg.RepoID, cfg.WorkspaceSlug, teamKeys, cfg.APIKeyEnc,
		cfg.AutoAttachPR, cfg.TransitionOnOpen, cfg.TransitionOnMerge, cfg.OnlyClosingWords).
		Scan(&cfg.RepoID, &cfg.WorkspaceSlug, &cfg.TeamKeys, &cfg.APIKeyEnc,
			&cfg.AutoAttachPR, &cfg.TransitionOnOpen, &cfg.TransitionOnMerge, &cfg.OnlyClosingWords,
			&cfg.LastSyncStatus, &cfg.LastSyncAt, &cfg.CreatedAt, &cfg.UpdatedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &cfg, nil
}

func (s *Store) UpdateLinearSyncStatus(ctx context.Context, repoID, status string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE repo_linear_integrations
		SET last_sync_status = $2, last_sync_at = now(), updated_at = now()
		WHERE repo_id = $1
	`, repoID, truncateStatus(status))
	return err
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
	_, err := s.pool.Exec(ctx, `DELETE FROM repo_linear_integrations WHERE repo_id = $1`, repoID)
	return err
}

// ListOpenPullRequestsByHeadSnapshot returns open pull requests whose current
// head snapshot matches snapshotHash (used to refresh Linear attachments when
// commit statuses change).
func (s *Store) ListOpenPullRequestsByHeadSnapshot(ctx context.Context, repoID, snapshotHash string) ([]PullRequest, error) {
	rows, err := s.pool.Query(ctx, prSelect+`
		WHERE p.repo_id = $1 AND p.state = 'open' AND p.head_snapshot = $2
		ORDER BY p.number DESC LIMIT 50
	`, repoID, snapshotHash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PullRequest
	for rows.Next() {
		pr, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *pr)
	}
	return out, rows.Err()
}

func (s *Store) TouchRepoPush(ctx context.Context, repoID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE repos SET last_push_at = now(), updated_at = now() WHERE id = $1`, repoID)
	return err
}

func (s *Store) UpdateRepoStats(ctx context.Context, repoID string, logicalBytes, physicalBytes int64) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE repos SET logical_bytes = $2, physical_bytes = $3, updated_at = now() WHERE id = $1
	`, repoID, logicalBytes, physicalBytes)
	return err
}

func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM repos WHERE id = $1`, repoID)
	return err
}

// EffectiveRole returns "admin", "write", "read", or "" for userID on repo.
func (s *Store) EffectiveRole(ctx context.Context, repo *Repo, user *User) (string, error) {
	if user != nil {
		if user.IsAdmin || repo.OwnerID == user.ID {
			return "admin", nil
		}
		var role string
		err := s.pool.QueryRow(ctx, `
			SELECT role FROM repo_collaborators WHERE repo_id = $1 AND user_id = $2
		`, repo.ID, user.ID).Scan(&role)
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
	_, err := s.pool.Exec(ctx, `
		INSERT INTO repo_collaborators (repo_id, user_id, role)
		VALUES ($1, $2, $3)
		ON CONFLICT (repo_id, user_id) DO UPDATE SET role = EXCLUDED.role
	`, repoID, userID, role)
	return err
}

func (s *Store) RemoveCollaborator(ctx context.Context, repoID, userID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM repo_collaborators WHERE repo_id = $1 AND user_id = $2`, repoID, userID)
	return err
}

func (s *Store) ListCollaborators(ctx context.Context, repoID string) ([]Collaborator, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.repo_id, c.user_id, u.handle, c.role, c.created_at
		FROM repo_collaborators c
		JOIN users u ON u.id = c.user_id
		WHERE c.repo_id = $1
		ORDER BY lower(u.handle)
	`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Collaborator
	for rows.Next() {
		var c Collaborator
		if err := rows.Scan(&c.RepoID, &c.UserID, &c.UserHandle, &c.Role, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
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
	err := s.pool.QueryRow(ctx, `
		INSERT INTO branch_rules (id, repo_id, pattern, require_pr, allow_force_push, require_signed, require_ci, required_approvals)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (repo_id, pattern) DO UPDATE
		SET require_pr = EXCLUDED.require_pr,
		    allow_force_push = EXCLUDED.allow_force_push,
		    require_signed = EXCLUDED.require_signed,
		    require_ci = EXCLUDED.require_ci,
		    required_approvals = EXCLUDED.required_approvals
		RETURNING id, created_at
	`, rule.ID, rule.RepoID, rule.Pattern, rule.RequirePR, rule.AllowForcePush, rule.RequireSigned, rule.RequireCI, rule.RequiredApprovals).
		Scan(&rule.ID, &rule.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &rule, nil
}

func (s *Store) ListBranchRules(ctx context.Context, repoID string) ([]BranchRule, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, repo_id, pattern, require_pr, allow_force_push, require_signed, require_ci, required_approvals, created_at
		FROM branch_rules
		WHERE repo_id = $1
		ORDER BY pattern ASC
	`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BranchRule
	for rows.Next() {
		var r BranchRule
		if err := rows.Scan(&r.ID, &r.RepoID, &r.Pattern, &r.RequirePR, &r.AllowForcePush, &r.RequireSigned, &r.RequireCI, &r.RequiredApprovals, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) DeleteBranchRule(ctx context.Context, repoID, ruleID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM branch_rules WHERE id = $1 AND repo_id = $2`, ruleID, repoID)
	return err
}

// --- Stars ---

func (s *Store) ToggleStar(ctx context.Context, userID, repoID string) (starred bool, count int, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `DELETE FROM stars WHERE user_id = $1 AND repo_id = $2`, userID, repoID)
	if err != nil {
		return false, 0, err
	}
	if tag.RowsAffected() > 0 {
		err = tx.QueryRow(ctx, `UPDATE repos SET star_count = GREATEST(star_count - 1, 0) WHERE id = $1 RETURNING star_count`, repoID).Scan(&count)
		if err != nil {
			return false, 0, err
		}
		return false, count, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO stars (user_id, repo_id) VALUES ($1, $2)`, userID, repoID); err != nil {
		return false, 0, err
	}
	if err := tx.QueryRow(ctx, `UPDATE repos SET star_count = star_count + 1 WHERE id = $1 RETURNING star_count`, repoID).Scan(&count); err != nil {
		return false, 0, err
	}
	return true, count, tx.Commit(ctx)
}

func (s *Store) IsStarred(ctx context.Context, userID, repoID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM stars WHERE user_id = $1 AND repo_id = $2)`, userID, repoID).Scan(&ok)
	return ok, err
}

// --- Commit Statuses ---

func (s *Store) UpsertCommitStatus(ctx context.Context, st CommitStatus) (*CommitStatus, error) {
	if st.ID == "" {
		st.ID = NewID("cst")
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO commit_statuses (id, repo_id, snapshot_hash, context, state, description, target_url, creator_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (repo_id, snapshot_hash, context) DO UPDATE
		SET state = EXCLUDED.state,
		    description = EXCLUDED.description,
		    target_url = EXCLUDED.target_url,
		    creator_id = EXCLUDED.creator_id,
		    updated_at = now()
		RETURNING id, created_at, updated_at
	`, st.ID, st.RepoID, st.SnapshotHash, st.Context, st.State, st.Description, st.TargetURL, nullString(st.CreatorID)).
		Scan(&st.ID, &st.CreatedAt, &st.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *Store) ListCommitStatuses(ctx context.Context, repoID, snapshotHash string) ([]CommitStatus, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, repo_id, snapshot_hash, context, state, description, target_url, creator_id, created_at, updated_at
		FROM commit_statuses
		WHERE repo_id = $1 AND snapshot_hash = $2
		ORDER BY context ASC
	`, repoID, snapshotHash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommitStatus
	for rows.Next() {
		var cs CommitStatus
		var creator *string
		if err := rows.Scan(&cs.ID, &cs.RepoID, &cs.SnapshotHash, &cs.Context, &cs.State,
			&cs.Description, &cs.TargetURL, &creator, &cs.CreatedAt, &cs.UpdatedAt); err != nil {
			return nil, err
		}
		cs.CreatorID = derefString(creator)
		out = append(out, cs)
	}
	return out, rows.Err()
}

// ListCommitStatusesForSnapshots fetches commit statuses for multiple snapshot
// hashes in a single Postgres round-trip, avoiding N+1 queries on commit logs
// and PR commit lists.
func (s *Store) ListCommitStatusesForSnapshots(ctx context.Context, repoID string, snapshotHashes []string) (map[string][]CommitStatus, error) {
	out := make(map[string][]CommitStatus)
	if len(snapshotHashes) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, repo_id, snapshot_hash, context, state, description, target_url, creator_id, created_at, updated_at
		FROM commit_statuses
		WHERE repo_id = $1 AND snapshot_hash = ANY($2)
		ORDER BY snapshot_hash ASC, context ASC
	`, repoID, snapshotHashes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cs CommitStatus
		var creator *string
		if err := rows.Scan(&cs.ID, &cs.RepoID, &cs.SnapshotHash, &cs.Context, &cs.State,
			&cs.Description, &cs.TargetURL, &creator, &cs.CreatedAt, &cs.UpdatedAt); err != nil {
			return nil, err
		}
		cs.CreatorID = derefString(creator)
		out[cs.SnapshotHash] = append(out[cs.SnapshotHash], cs)
	}
	return out, rows.Err()
}

// --- Pull Requests & Comments ---

const prSelect = `
	SELECT p.id, p.repo_id, p.number, p.title, p.body, p.author_id, coalesce(u.handle, 'deleted'),
	       p.head_branch, p.base_branch, p.head_snapshot, p.base_snapshot,
	       p.state, p.merged_snapshot, p.merged_by, p.merged_at, p.created_at, p.updated_at
	FROM pull_requests p
	LEFT JOIN users u ON u.id = p.author_id
`

func scanPR(row pgx.Row) (*PullRequest, error) {
	var (
		pr       PullRequest
		authorID *string
		mergedBy *string
	)
	err := row.Scan(
		&pr.ID, &pr.RepoID, &pr.Number, &pr.Title, &pr.Body, &authorID, &pr.AuthorHandle,
		&pr.HeadBranch, &pr.BaseBranch, &pr.HeadSnapshot, &pr.BaseSnapshot,
		&pr.State, &pr.MergedSnapshot, &mergedBy, &pr.MergedAt, &pr.CreatedAt, &pr.UpdatedAt,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	pr.AuthorID = derefString(authorID)
	pr.MergedBy = derefString(mergedBy)
	return &pr, nil
}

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

	// Serialize PR numbering per repository via row lock on repos.
	var lockedID string
	if err := tx.QueryRow(ctx, `SELECT id FROM repos WHERE id = $1 FOR UPDATE`, pr.RepoID).Scan(&lockedID); err != nil {
		return nil, mapPGError(err)
	}
	var nextNum int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(number), 0) + 1 FROM pull_requests WHERE repo_id = $1`, pr.RepoID).Scan(&nextNum); err != nil {
		return nil, err
	}
	pr.Number = nextNum
	pr.State = "open"

	if err := tx.QueryRow(ctx, `
		INSERT INTO pull_requests (
			id, repo_id, number, title, body, author_id,
			head_branch, base_branch, head_snapshot, base_snapshot, state
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'open')
		RETURNING created_at, updated_at
	`, pr.ID, pr.RepoID, pr.Number, pr.Title, pr.Body, nullString(pr.AuthorID),
		pr.HeadBranch, pr.BaseBranch, pr.HeadSnapshot, pr.BaseSnapshot).Scan(&pr.CreatedAt, &pr.UpdatedAt); err != nil {
		return nil, mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetPullRequestByNumber(ctx, pr.RepoID, pr.Number)
}

func (s *Store) GetPullRequestByNumber(ctx context.Context, repoID string, number int) (*PullRequest, error) {
	return scanPR(s.pool.QueryRow(ctx, prSelect+` WHERE p.repo_id = $1 AND p.number = $2`, repoID, number))
}

func (s *Store) ListPullRequests(ctx context.Context, repoID, state string) ([]PullRequest, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if state == "" || state == "all" {
		rows, err = s.pool.Query(ctx, prSelect+` WHERE p.repo_id = $1 ORDER BY p.number DESC LIMIT 200`, repoID)
	} else {
		rows, err = s.pool.Query(ctx, prSelect+` WHERE p.repo_id = $1 AND p.state = $2 ORDER BY p.number DESC LIMIT 200`, repoID, state)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PullRequest
	for rows.Next() {
		pr, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *pr)
	}
	return out, rows.Err()
}

func (s *Store) CountPullRequestsByState(ctx context.Context, repoID string) (openCount, mergedCount, closedCount int, err error) {
	rows, err := s.pool.Query(ctx, `SELECT state, count(*) FROM pull_requests WHERE repo_id = $1 GROUP BY state`, repoID)
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var cnt int
		if err := rows.Scan(&st, &cnt); err != nil {
			return 0, 0, 0, err
		}
		switch st {
		case "open":
			openCount = cnt
		case "merged":
			mergedCount = cnt
		case "closed":
			closedCount = cnt
		}
	}
	return openCount, mergedCount, closedCount, rows.Err()
}

func (s *Store) MarkPullRequestMerged(ctx context.Context, prID, headSnap, baseSnap, mergedSnap, mergedByUserID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pull_requests
		SET state = 'merged',
		    head_snapshot = $2,
		    base_snapshot = $3,
		    merged_snapshot = $4,
		    merged_by = $5,
		    merged_at = now(),
		    updated_at = now()
		WHERE id = $1 AND state = 'open'
	`, prID, headSnap, baseSnap, mergedSnap, nullString(mergedByUserID))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) SetPullRequestState(ctx context.Context, prID, expectedState, newState string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pull_requests
		SET state = $3, updated_at = now()
		WHERE id = $1 AND state = $2
	`, prID, expectedState, newState)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) UpdatePullRequest(ctx context.Context, prID, title, body string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return ErrInvalidInput
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE pull_requests
		SET title = $2, body = $3, updated_at = now()
		WHERE id = $1
	`, prID, title, body)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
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
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO pr_comments (
			id, pr_id, author_id, body,
			snapshot_hash, file_path, anchor_kind, side, line_start, line_end, quote
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING created_at
	`, c.ID, c.PRID, nullString(c.AuthorID), c.Body,
		c.SnapshotHash, c.FilePath, c.AnchorKind, c.Side, c.LineStart, c.LineEnd, c.Quote,
	).Scan(&c.CreatedAt); err != nil {
		return nil, mapPGError(err)
	}
	if c.AuthorID != "" {
		if u, err := s.GetUserByID(ctx, c.AuthorID); err == nil {
			c.AuthorHandle = u.Handle
		}
	}
	return &c, nil
}

func (s *Store) ListPRComments(ctx context.Context, prID string) ([]PRComment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.pr_id, c.author_id, coalesce(u.handle, 'deleted'), c.body,
		       c.snapshot_hash, c.file_path, c.anchor_kind, c.side, c.line_start, c.line_end, c.quote,
		       c.created_at
		FROM pr_comments c
		LEFT JOIN users u ON u.id = c.author_id
		WHERE c.pr_id = $1
		ORDER BY c.created_at ASC
		LIMIT 500
	`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRComment
	for rows.Next() {
		var c PRComment
		var authorID *string
		if err := rows.Scan(
			&c.ID, &c.PRID, &authorID, &c.AuthorHandle, &c.Body,
			&c.SnapshotHash, &c.FilePath, &c.AnchorKind, &c.Side, &c.LineStart, &c.LineEnd, &c.Quote,
			&c.CreatedAt,
		); err != nil {
			return nil, err
		}
		c.AuthorID = derefString(authorID)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetPRCommentByID(ctx context.Context, prID, commentID string) (*PRComment, error) {
	var c PRComment
	var authorID *string
	err := s.pool.QueryRow(ctx, `
		SELECT c.id, c.pr_id, c.author_id, coalesce(u.handle, 'deleted'), c.body,
		       c.snapshot_hash, c.file_path, c.anchor_kind, c.side, c.line_start, c.line_end, c.quote,
		       c.created_at
		FROM pr_comments c
		LEFT JOIN users u ON u.id = c.author_id
		WHERE c.pr_id = $1 AND c.id = $2
	`, prID, commentID).Scan(
		&c.ID, &c.PRID, &authorID, &c.AuthorHandle, &c.Body,
		&c.SnapshotHash, &c.FilePath, &c.AnchorKind, &c.Side, &c.LineStart, &c.LineEnd, &c.Quote,
		&c.CreatedAt,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	c.AuthorID = derefString(authorID)
	return &c, nil
}

func (s *Store) UpdatePRComment(ctx context.Context, prID, commentID, body string) error {
	body = strings.TrimSpace(body)
	if body == "" {
		return ErrInvalidInput
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE pr_comments SET body = $3 WHERE pr_id = $1 AND id = $2
	`, prID, commentID, body)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeletePRComment(ctx context.Context, prID, commentID string) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM pr_comments WHERE pr_id = $1 AND id = $2
	`, prID, commentID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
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
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO pr_reviews (id, pr_id, reviewer_id, state, body, snapshot_hash)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING created_at
	`, rev.ID, rev.PRID, rev.ReviewerID, rev.State, rev.Body, rev.SnapshotHash).Scan(&rev.CreatedAt); err != nil {
		return nil, mapPGError(err)
	}
	if u, err := s.GetUserByID(ctx, rev.ReviewerID); err == nil {
		rev.ReviewerHandle = u.Handle
	}
	return &rev, nil
}

func (s *Store) ListPRReviews(ctx context.Context, prID string) ([]PRReview, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT r.id, r.pr_id, r.reviewer_id, coalesce(u.handle, 'deleted'), r.state, r.body, r.snapshot_hash, r.created_at
		FROM pr_reviews r
		LEFT JOIN users u ON u.id = r.reviewer_id
		WHERE r.pr_id = $1
		ORDER BY r.created_at ASC, r.id ASC
		LIMIT 500
	`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRReview
	for rows.Next() {
		var r PRReview
		var reviewerID *string
		if err := rows.Scan(
			&r.ID, &r.PRID, &reviewerID, &r.ReviewerHandle, &r.State, &r.Body, &r.SnapshotHash, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		r.ReviewerID = derefString(reviewerID)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListBindingPRReviews returns the latest binding (approved or
// changes_requested) verdict per reviewer for a pull request. It excludes
// commented reviews, the PR author, suspended users, deleted reviewers, and
// reviewers who no longer hold write/admin access to the repository. There is
// intentionally no LIMIT so merge gating can never be truncated.
func (s *Store) ListBindingPRReviews(ctx context.Context, repoID, prID string) ([]PRReview, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (r.reviewer_id)
		       r.id, r.pr_id, r.reviewer_id, coalesce(u.handle, 'deleted'), r.state, r.body, r.snapshot_hash, r.created_at
		FROM pr_reviews r
		JOIN users u ON u.id = r.reviewer_id
		JOIN pull_requests p ON p.id = r.pr_id
		JOIN repos rp ON rp.id = p.repo_id
		WHERE p.repo_id = $1
		  AND r.pr_id = $2
		  AND r.state IN ('approved', 'changes_requested')
		  AND u.suspended_at IS NULL
		  AND r.reviewer_id IS NOT NULL
		  AND r.reviewer_id <> coalesce(p.author_id, '')
		  AND (
			rp.owner_id = u.id
			OR u.is_admin = TRUE
			OR EXISTS (
				SELECT 1 FROM repo_collaborators c
				WHERE c.repo_id = $1
				  AND c.user_id = u.id
				  AND c.role IN ('write', 'admin')
			)
		  )
		ORDER BY r.reviewer_id, r.created_at DESC, r.id DESC
	`, repoID, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRReview
	for rows.Next() {
		var r PRReview
		var reviewerID *string
		if err := rows.Scan(
			&r.ID, &r.PRID, &reviewerID, &r.ReviewerHandle, &r.State, &r.Body, &r.SnapshotHash, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		r.ReviewerID = derefString(reviewerID)
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- Early-Access Waitlist ---

func (s *Store) UpsertWaitlistRequest(ctx context.Context, email, note string) (*WaitlistRequest, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, ErrInvalidInput
	}
	note = strings.TrimSpace(note)
	var req WaitlistRequest
	err := s.pool.QueryRow(ctx, `
		INSERT INTO waitlist_requests (id, email, note, status)
		VALUES ($1, $2, $3, 'pending')
		ON CONFLICT (lower(email)) DO UPDATE
		SET note = CASE WHEN waitlist_requests.status = 'pending' THEN EXCLUDED.note ELSE waitlist_requests.note END
		RETURNING id, email, note, status, created_at, invited_at
	`, NewID("wl"), email, note).Scan(&req.ID, &req.Email, &req.Note, &req.Status, &req.CreatedAt, &req.InvitedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &req, nil
}

func (s *Store) GetWaitlistRequest(ctx context.Context, id string) (*WaitlistRequest, error) {
	var req WaitlistRequest
	err := s.pool.QueryRow(ctx, `
		SELECT id, email, note, status, created_at, invited_at
		FROM waitlist_requests
		WHERE id = $1
	`, id).Scan(&req.ID, &req.Email, &req.Note, &req.Status, &req.CreatedAt, &req.InvitedAt)
	if err != nil {
		return nil, mapPGError(err)
	}
	return &req, nil
}

func (s *Store) ListWaitlistRequests(ctx context.Context) ([]WaitlistRequest, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, email, note, status, created_at, invited_at
		FROM waitlist_requests
		ORDER BY CASE status WHEN 'pending' THEN 0 ELSE 1 END, created_at DESC
		LIMIT 500
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WaitlistRequest
	for rows.Next() {
		var req WaitlistRequest
		if err := rows.Scan(&req.ID, &req.Email, &req.Note, &req.Status, &req.CreatedAt, &req.InvitedAt); err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, rows.Err()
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
	tag, err := s.pool.Exec(ctx, `
		UPDATE waitlist_requests
		SET status = $2,
		    invited_at = CASE WHEN $2 = 'invited' THEN now() ELSE invited_at END
		WHERE id = $1 AND status = 'pending'
	`, id, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM waitlist_requests WHERE id = $1)`, id).Scan(&exists); err != nil {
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

	var req WaitlistRequest
	err = tx.QueryRow(ctx, `
		UPDATE waitlist_requests
		SET status = 'invited', invited_at = now()
		WHERE id = $1 AND status = 'pending'
		RETURNING id, email, note, status, created_at, invited_at
	`, waitlistID).Scan(&req.ID, &req.Email, &req.Note, &req.Status, &req.CreatedAt, &req.InvitedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrConflict
		}
		return nil, nil, mapPGError(err)
	}
	inv := Invite{
		Code:       NewID("inv"),
		CreatedBy:  createdByUserID,
		Note:       strings.TrimSpace(note),
		TargetHint: req.Email,
		MaxUses:    1,
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO invites (code, created_by, note, target_hint, max_uses, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING uses, created_at
	`, inv.Code, nullString(inv.CreatedBy), inv.Note, inv.TargetHint, inv.MaxUses, inv.ExpiresAt).
		Scan(&inv.Uses, &inv.CreatedAt); err != nil {
		return nil, nil, mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return &req, &inv, nil
}
