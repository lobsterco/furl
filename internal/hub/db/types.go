// Package db implements the lean Postgres control-plane store for hub.furl.sh.
//
// Only identity, invites, auth tokens, repository coordinates, permissions,
// branch protection rules, stars, pull requests, and commit statuses live in
// Postgres. All repository blobs, Prolly manifests, snapshots, refs, and cached
// diffs live directly in object storage (Cloudflare R2 / S3 / GCS).
package db

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	ErrNotFound      = errors.New("hub db: not found")
	ErrConflict      = errors.New("hub db: already exists")
	ErrInvalidInvite = errors.New("hub db: invite is invalid, expired, or exhausted")
	ErrInvalidInput  = errors.New("hub db: invalid input")
)

var (
	handleRE   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{1,38}$`)
	repoNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,99}$`)
)

// NewID generates a compact vanity ID such as "usr_..." or "rep_...".
func NewID(prefix string) string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

// ValidateHandle validates a user handle (2-39 ASCII alphanumeric, '-', '_').
func ValidateHandle(h string) error {
	h = strings.TrimSpace(h)
	if !handleRE.MatchString(h) {
		return ErrInvalidInput
	}
	lower := strings.ToLower(h)
	switch lower {
	case "api", "auth", "login", "logout", "register", "signup", "settings", "admin",
		"new", "explore", "stars", "device", "invite", "invites", "static", "health",
		"healthz", "oembed", "og", "badge", "d", "docs", "install.sh", "favicon.ico":
		return ErrInvalidInput
	}
	return nil
}

// ValidateRepoName validates a repository name.
func ValidateRepoName(name string) error {
	name = strings.TrimSpace(name)
	if !repoNameRE.MatchString(name) || name == "." || name == ".." {
		return ErrInvalidInput
	}
	return nil
}

type User struct {
	ID              string
	Handle          string
	Email           string
	EmailVerifiedAt *time.Time
	DisplayName     string
	AvatarURL       string
	PasswordHash    string
	GitHubID        *int64
	GitHubLogin     string
	IsAdmin         bool
	InvitedBy       string
	SuspendedAt     *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func (u *User) IsEmailVerified() bool {
	return u != nil && u.EmailVerifiedAt != nil
}

type EmailToken struct {
	TokenHash string
	UserID    string
	Email     string
	Purpose   string // "verify_email" | "reset_password" | "magic_login"
	ExpiresAt time.Time
	UsedAt    *time.Time
	CreatedAt time.Time
}

type Invite struct {
	Code       string
	CreatedBy  string
	Note       string
	TargetHint string
	MaxUses    int
	Uses       int
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
	CreatedAt  time.Time
}

func (i Invite) IsActive(now time.Time) bool {
	if i.RevokedAt != nil {
		return false
	}
	if i.ExpiresAt != nil && now.After(*i.ExpiresAt) {
		return false
	}
	return i.Uses < i.MaxUses
}

type Session struct {
	TokenHash  string
	UserID     string
	UserAgent  string
	ExpiresAt  time.Time
	CreatedAt  time.Time
	LastSeenAt time.Time
}

type APIToken struct {
	ID          string
	UserID      string
	Name        string
	TokenPrefix string
	TokenHash   string
	Scopes      string
	RepoID      string // empty = user-wide PAT; non-empty = locked to a single repository
	RepoSlug    string // "owner/repo" when RepoID != ""
	LastUsedAt  *time.Time
	ExpiresAt   *time.Time
	RevokedAt   *time.Time
	CreatedAt   time.Time
}

type UserSSHKey struct {
	ID          string    `json:"id"`
	UserID      string    `json:"-"`
	Title       string    `json:"title"`
	PublicKey   string    `json:"public_key"`
	Fingerprint string    `json:"fingerprint"`
	CreatedAt   time.Time `json:"created_at"`
}

// RepoSigningKey is one trusted signing key and its owning user identity for
// verifying commits pushed to a repository.
type RepoSigningKey struct {
	PublicKey  string
	UserEmail  string
	UserHandle string
}

type DeviceCode struct {
	DeviceCodeHash string
	UserCode       string
	UserID         string
	ApprovedAt     *time.Time
	ConsumedAt     *time.Time
	ExpiresAt      time.Time
	CreatedAt      time.Time
}

type Repo struct {
	ID               string
	OwnerID          string
	OwnerHandle      string
	Name             string
	Description      string
	Visibility       string // "public" | "private"
	StorageMode      string // "managed" | "byobs"
	StoragePrefix    string
	StorageURI       string
	StorageEndpoint  string
	StoragePathStyle bool
	DefaultBranch    string
	WebhookURL       string
	WebhookSecret    string
	StarCount        int
	LogicalBytes     int64
	PhysicalBytes    int64
	LastPushAt       *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type Collaborator struct {
	RepoID     string
	UserID     string
	UserHandle string
	Role       string // "read" | "write" | "admin"
	CreatedAt  time.Time
}

type BranchRule struct {
	ID                string
	RepoID            string
	Pattern           string
	RequirePR         bool
	AllowForcePush    bool
	RequireSigned     bool
	RequireCI         bool
	RequiredApprovals int
	RequiredChecks    []string
	CreatedAt         time.Time
}

type CommitStatus struct {
	ID           string
	RepoID       string
	SnapshotHash string
	Context      string
	State        string // "pending" | "success" | "failure" | "error"
	Description  string
	TargetURL    string
	CreatorID    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type PullRequest struct {
	ID             string     `json:"id"`
	RepoID         string     `json:"repo_id"`
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	AuthorID       string     `json:"author_id,omitempty"`
	AuthorHandle   string     `json:"author"`
	HeadBranch     string     `json:"head_branch"`
	BaseBranch     string     `json:"base_branch"`
	HeadSnapshot   string     `json:"head_snapshot"`
	BaseSnapshot   string     `json:"base_snapshot"`
	State          string     `json:"state"` // "open" | "merged" | "closed"
	MergedSnapshot string     `json:"merged_snapshot,omitempty"`
	MergedBy       string     `json:"merged_by,omitempty"`
	MergedAt       *time.Time `json:"merged_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// DashboardPullRequest is an open pull request enriched with its repository
// coordinates for the signed-in cockpit at /.
type DashboardPullRequest struct {
	ID             string     `json:"id"`
	RepoID         string     `json:"repo_id"`
	RepoOwner      string     `json:"repo_owner"`
	RepoName       string     `json:"repo_name"`
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	AuthorID       string     `json:"author_id,omitempty"`
	AuthorHandle   string     `json:"author"`
	HeadBranch     string     `json:"head_branch"`
	BaseBranch     string     `json:"base_branch"`
	HeadSnapshot   string     `json:"head_snapshot"`
	BaseSnapshot   string     `json:"base_snapshot"`
	State          string     `json:"state"` // "open" | "merged" | "closed"
	MergedSnapshot string     `json:"merged_snapshot,omitempty"`
	MergedBy       string     `json:"merged_by,omitempty"`
	MergedAt       *time.Time `json:"merged_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

type PRComment struct {
	ID           string    `json:"id"`
	PRID         string    `json:"pr_id"`
	AuthorID     string    `json:"author_id,omitempty"`
	AuthorHandle string    `json:"author"`
	Body         string    `json:"body"`
	SnapshotHash string    `json:"snapshot_hash,omitempty"` // immutable snapshot pinned when comment was written (empty for general comments)
	FilePath     string    `json:"file_path,omitempty"`     // non-empty for inline diff comments
	AnchorKind   string    `json:"anchor_kind,omitempty"`   // "" | "line" | "row"
	Side         string    `json:"side,omitempty"`          // "" | "old" | "new"
	LineStart    int       `json:"line_start,omitempty"`
	LineEnd      int       `json:"line_end,omitempty"`
	Quote        string    `json:"quote,omitempty"` // optional code/row excerpt for display in Conversation timeline
	CreatedAt    time.Time `json:"created_at"`
}

type PRReview struct {
	ID             string    `json:"id"`
	PRID           string    `json:"pr_id"`
	ReviewerID     string    `json:"reviewer_id,omitempty"`
	ReviewerHandle string    `json:"reviewer"`
	State          string    `json:"state"` // "approved" | "changes_requested" | "commented"
	Body           string    `json:"body"`
	SnapshotHash   string    `json:"snapshot_hash,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

type WaitlistRequest struct {
	ID        string     `json:"id"`
	Email     string     `json:"email"`
	Note      string     `json:"note"`
	Status    string     `json:"status"` // "pending" | "invited" | "dismissed"
	CreatedAt time.Time  `json:"created_at"`
	InvitedAt *time.Time `json:"invited_at,omitempty"`
}

type WebhookDelivery struct {
	ID              string    `json:"id"`
	RepoID          string    `json:"repo_id"`
	IntegrationID   string    `json:"integration_id,omitempty"`
	Kind            string    `json:"kind"`
	EventType       string    `json:"event_type"`
	TargetURL       string    `json:"target_url"`
	PayloadJSON     string    `json:"payload_json"`
	StatusCode      int       `json:"status_code"`
	ResponseExcerpt string    `json:"response_excerpt"`
	ErrorText       string    `json:"error_text"`
	DurationMS      int64     `json:"duration_ms"`
	DeliveredAt     time.Time `json:"delivered_at"`
}

type RepoIntegration struct {
	ID           string    `json:"id"`
	RepoID       string    `json:"repo_id"`
	Kind         string    `json:"kind"` // "slack" | "webhook" | "github_actions"
	Name         string    `json:"name"`
	TargetURL    string    `json:"target_url"`
	SecretEnc    string    `json:"-"`
	Events       []string  `json:"events"`
	BranchFilter string    `json:"branch_filter"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type RepoLinearIntegration struct {
	RepoID            string     `json:"repo_id"`
	WorkspaceSlug     string     `json:"workspace_slug"`
	TeamKeys          []string   `json:"team_keys"`
	APIKeyEnc         string     `json:"-"`
	AutoAttachPR      bool       `json:"auto_attach_pr"`
	TransitionOnOpen  bool       `json:"transition_on_open"`
	TransitionOnMerge bool       `json:"transition_on_merge"`
	OnlyClosingWords  bool       `json:"only_closing_words"`
	LastSyncStatus    string     `json:"last_sync_status"`
	LastSyncAt        *time.Time `json:"last_sync_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type SlackOAuthFlow struct {
	ID            string
	RepoID        string
	UserID        string
	Mode          string // "web" | "cli"
	Name          string
	Events        []string
	BranchFilter  string
	SendTest      bool
	StateHash     string
	Status        string // "pending" | "completing" | "completed" | "failed"
	IntegrationID string
	ChannelName   string
	TeamName      string
	ErrorText     string
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// IsInline reports whether this comment is anchored to a file/selection in the diff.
func (c PRComment) IsInline() bool {
	return c.FilePath != ""
}

// AnchorLabel returns a concise human-readable range badge such as "L12–15", "old L8", or "Row 3".
func (c PRComment) AnchorLabel() string {
	switch c.AnchorKind {
	case "file":
		return "File"
	case "row":
		if c.LineEnd > c.LineStart && c.LineStart > 0 {
			return fmt.Sprintf("Rows %d–%d", c.LineStart, c.LineEnd)
		}
		if c.LineStart > 0 {
			return fmt.Sprintf("Row %d", c.LineStart)
		}
		return "Table"
	case "line":
		prefix := "L"
		if strings.HasPrefix(c.Side, "old") {
			prefix = "old L"
		}
		if c.LineEnd > c.LineStart && c.LineStart > 0 {
			return fmt.Sprintf("%s%d–%d", prefix, c.LineStart, c.LineEnd)
		}
		if c.LineStart > 0 {
			return fmt.Sprintf("%s%d", prefix, c.LineStart)
		}
		return "File"
	default:
		return ""
	}
}

type SharedDiff struct {
	ShortID   string
	BlobKey   string
	Title     string
	CreatedBy string
	ExpiresAt *time.Time
	CreatedAt time.Time
}
