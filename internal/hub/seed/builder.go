package seed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/chunk"
	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

// FileTree is an in-memory map of POSIX slash paths to raw file bytes.
type FileTree map[string][]byte

// Clone returns a shallow copy of the tree map so branch edits do not mutate
// base snapshots.
func (t FileTree) Clone() FileTree {
	out := make(FileTree, len(t))
	for k, v := range t {
		out[k] = v
	}
	return out
}

// Set writes or overwrites a path in the tree.
func (t FileTree) Set(path string, data []byte) FileTree {
	t[strings.TrimPrefix(path, "/")] = data
	return t
}

// SetString writes a UTF-8 string file to the tree.
func (t FileTree) SetString(path, text string) FileTree {
	return t.Set(path, []byte(text))
}

// Delete removes a single path from the tree.
func (t FileTree) Delete(path string) FileTree {
	delete(t, strings.TrimPrefix(path, "/"))
	return t
}

// DeletePrefix removes all files under dirPrefix (e.g. "legacy/").
func (t FileTree) DeletePrefix(dirPrefix string) FileTree {
	p := strings.TrimPrefix(dirPrefix, "/")
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	for k := range t {
		if strings.HasPrefix(k, p) {
			delete(t, k)
		}
	}
	return t
}

// EnsureUser finds an existing user by handle or creates a verified dev user
// with DefaultDevPassword.
func (e *Env) EnsureUser(ctx context.Context, handle, email, displayName string, isAdmin bool) (*db.User, SeededUser, error) {
	if existing, err := e.DB.GetUserByHandle(ctx, handle); err == nil {
		return existing, SeededUser{
			Handle:      existing.Handle,
			Email:       existing.Email,
			DisplayName: existing.DisplayName,
			Password:    "(existing account)",
			Created:     false,
			IsAdmin:     existing.IsAdmin,
		}, nil
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, SeededUser{}, fmt.Errorf("lookup user %q: %w", handle, err)
	}

	pwHash, err := hub.HashPassword(DefaultDevPassword)
	if err != nil {
		return nil, SeededUser{}, err
	}
	u, err := e.DB.CreateUser(ctx, db.CreateUserParams{
		Handle:        handle,
		Email:         email,
		EmailVerified: true,
		DisplayName:   displayName,
		PasswordHash:  pwHash,
		IsAdmin:       isAdmin,
	})
	if err != nil {
		return nil, SeededUser{}, fmt.Errorf("create user %q: %w", handle, err)
	}
	return u, SeededUser{
		Handle:      u.Handle,
		Email:       u.Email,
		DisplayName: u.DisplayName,
		Password:    DefaultDevPassword,
		Created:     true,
		IsAdmin:     u.IsAdmin,
	}, nil
}

// Team holds the standard ensemble of demo users shared across seeds so you
// can sign in as any persona to test reviews, roles, and @mentions.
type Team struct {
	Owner *db.User // primary dev admin (default "taylor")
	Alice *db.User // staff ML / maintainer
	Bob   *db.User // systems / storage engineer
	Carol *db.User // reviewer / read-only analyst
	CIBot *db.User // automated CI reporter
	Users []SeededUser
}

// EnsureTeam creates (or reuses) the 5 standard local dev personas.
func (e *Env) EnsureTeam(ctx context.Context) (*Team, error) {
	ownerDisplay := e.PrimaryAdminHandle
	if ownerDisplay == "taylor" {
		ownerDisplay = "Taylor Sather"
	}
	specs := []struct {
		handle      string
		email       string
		displayName string
		isAdmin     bool
	}{
		{e.PrimaryAdminHandle, e.PrimaryAdminHandle + "@furl.dev", ownerDisplay, true},
		{"alice", "alice@example.com", "Alice Chen", false},
		{"bob", "bob@example.com", "Bob Kowalski", false},
		{"carol", "carol@example.com", "Carol Okafor", false},
		{"ci-bot", "ci-bot@example.com", "furl CI Bot", false},
	}
	t := &Team{}
	for i, sp := range specs {
		u, su, err := e.EnsureUser(ctx, sp.handle, sp.email, sp.displayName, sp.isAdmin)
		if err != nil {
			return nil, err
		}
		t.Users = append(t.Users, su)
		switch i {
		case 0:
			t.Owner = u
		case 1:
			t.Alice = u
		case 2:
			t.Bob = u
		case 3:
			t.Carol = u
		case 4:
			t.CIBot = u
		}
	}
	return t, nil
}

// DeleteStorePrefix removes all objects stored under prefix in managedStore.
func DeleteStorePrefix(ctx context.Context, st store.Store, prefix string) error {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return fmt.Errorf("seed: refusing to delete empty storage prefix")
	}
	sub, err := store.SubStore(st, prefix)
	if err != nil {
		return err
	}
	objs, err := sub.List(ctx, "")
	if err != nil {
		return err
	}
	for _, o := range objs {
		if derr := sub.Delete(ctx, o.Key); derr != nil && !errors.Is(derr, store.ErrNotFound) {
			return derr
		}
	}
	return nil
}

// RepoBuilder constructs a real furl repository directly inside Hub's managed
// blob store and Postgres control plane.
type RepoBuilder struct {
	Env      *Env
	Repo     *db.Repo
	Store    store.Store
	Branches map[string]string // branch -> latest snapshot hash
	PRs      []SeededPR

	totalLogical  int64
	totalPhysical int64
	clockCursor   time.Time
}

// RecreateRepo deletes any pre-existing repository owned by owner with the
// given name (along with its managed blob prefix) and creates a clean repo
// initialized with a canonical furl `config.json`.
func (e *Env) RecreateRepo(ctx context.Context, owner *db.User, name, description, visibility string) (*RepoBuilder, error) {
	if existing, err := e.DB.GetRepoByOwnerName(ctx, owner.Handle, name); err == nil {
		if existing.StorageMode == "managed" && existing.StoragePrefix != "" {
			if derr := DeleteStorePrefix(ctx, e.ManagedStore, existing.StoragePrefix); derr != nil {
				return nil, fmt.Errorf("clean blob prefix %q: %w", existing.StoragePrefix, derr)
			}
		}
		if derr := e.DB.DeleteRepo(ctx, existing.ID); derr != nil {
			return nil, fmt.Errorf("delete existing repo %s/%s: %w", owner.Handle, name, derr)
		}
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, fmt.Errorf("lookup repo %s/%s: %w", owner.Handle, name, err)
	}

	if visibility == "" {
		visibility = "public"
	}
	rp, err := e.DB.CreateRepo(ctx, db.Repo{
		OwnerID:       owner.ID,
		Name:          name,
		Description:   description,
		Visibility:    visibility,
		StorageMode:   "managed",
		DefaultBranch: "main",
	})
	if err != nil {
		return nil, fmt.Errorf("create repo %s/%s: %w", owner.Handle, name, err)
	}
	sub, err := store.SubStore(e.ManagedStore, rp.StoragePrefix)
	if err != nil {
		return nil, fmt.Errorf("substore %q: %w", rp.StoragePrefix, err)
	}

	// Write canonical format v1 config.json matching internal/repo/repo.go.
	cfg := map[string]any{
		"format_version": 1,
		"hash":           "blake3",
		"chunker": map[string]any{
			"algorithm": "fastcdc",
			"min_bytes": chunk.DefaultMinBytes,
			"avg_bytes": chunk.DefaultAvgBytes,
			"max_bytes": chunk.DefaultMaxBytes,
		},
		"compression": "zstd",
		"encryption":  nil,
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	cfgBytes = append(cfgBytes, '\n')
	if _, err := sub.PutIfAbsent(ctx, "config.json", bytes.NewReader(cfgBytes)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return nil, fmt.Errorf("write config.json: %w", err)
	}

	return &RepoBuilder{
		Env:         e,
		Repo:        rp,
		Store:       sub,
		Branches:    map[string]string{},
		clockCursor: e.Now.Add(-48 * time.Hour),
	}, nil
}

// CommitOptions customizes a seeded commit snapshot.
type CommitOptions struct {
	CreatedAt      time.Time
	Meta           map[string]string
	SigningKeyPath string // optional OpenSSH private key path for real SSHSIG signing
}

// Commit writes all files in tree into real FastCDC zstd packs + index +
// Prolly manifest + snapshot in the repo's blob store, advances branch (if
// non-empty), and returns the snapshot hash.
func (rb *RepoBuilder) Commit(ctx context.Context, branch string, author *db.User, message string, parents []string, tree FileTree, opts ...CommitOptions) (string, error) {
	var opt CommitOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	pw, err := chunk.NewPackWriter(rb.Store)
	if err != nil {
		return "", fmt.Errorf("pack writer: %w", err)
	}

	paths := make([]string, 0, len(tree))
	for p := range tree {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	entries := make([]manifest.Entry, 0, len(paths))
	var snapLogical int64
	for _, p := range paths {
		data := tree[p]
		var chunkHashes []string
		fileHash, sz, err := chunk.ChunkReader(bytes.NewReader(data), chunk.Options{}, func(h [32]byte, raw []byte) error {
			chunkHashes = append(chunkHashes, chunk.Hex(h))
			return pw.Add(h, raw)
		})
		if err != nil {
			return "", fmt.Errorf("chunk %s: %w", p, err)
		}
		mode := uint32(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		entries = append(entries, manifest.Entry{
			Path:     p,
			Kind:     "file",
			Mode:     mode,
			Size:     sz,
			FileHash: chunk.Hex(fileHash),
			Chunks:   chunkHashes,
		})
		snapLogical += sz
	}

	if err := pw.Flush(ctx); err != nil {
		return "", fmt.Errorf("flush packs: %w", err)
	}
	packs := pw.Packs()
	if len(packs) > 0 {
		if _, err := chunk.WriteIndex(ctx, rb.Store, packs); err != nil {
			return "", fmt.Errorf("write index: %w", err)
		}
		for _, pk := range packs {
			rb.totalPhysical += pk.PackSize
		}
	}
	if snapLogical > rb.totalLogical {
		rb.totalLogical = snapLogical
	}

	built, err := manifest.Build(entries)
	if err != nil {
		return "", fmt.Errorf("build manifest: %w", err)
	}
	manifestHash, err := manifest.PersistAll(ctx, rb.Store, built)
	if err != nil {
		return "", fmt.Errorf("persist manifest: %w", err)
	}

	ts := opt.CreatedAt
	if ts.IsZero() {
		rb.clockCursor = rb.clockCursor.Add(45 * time.Minute)
		ts = rb.clockCursor
	}
	if parents == nil {
		parents = []string{}
	}
	authorName := author.DisplayName
	if authorName == "" {
		authorName = author.Handle
	}
	snap := manifest.Snapshot{
		Version:     manifest.Version,
		Parents:     parents,
		Manifest:    manifestHash,
		CreatedAt:   ts.UTC(),
		Author:      fmt.Sprintf("%s <%s>", authorName, author.Email),
		AuthorName:  authorName,
		AuthorEmail: author.Email,
		Message:     message,
		Meta:        opt.Meta,
	}
	if opt.SigningKeyPath != "" {
		if err := snap.Sign(opt.SigningKeyPath); err != nil {
			return "", fmt.Errorf("sign snapshot: %w", err)
		}
	}

	snapHash, err := manifest.WriteSnapshot(ctx, rb.Store, snap)
	if err != nil {
		return "", fmt.Errorf("write snapshot: %w", err)
	}

	if branch != "" {
		if err := rb.SetBranch(ctx, branch, snapHash, author); err != nil {
			return "", err
		}
	}
	_ = rb.Env.DB.TouchRepoPush(ctx, rb.Repo.ID)
	_ = rb.Env.DB.UpdateRepoStats(ctx, rb.Repo.ID, rb.totalLogical, rb.totalPhysical)
	return snapHash, nil
}

// SetBranch creates or updates refs/branches/<branch> to point at snapHash.
func (rb *RepoBuilder) SetBranch(ctx context.Context, branch, snapHash string, author *db.User) error {
	expected := ""
	if _, etag, err := manifest.ReadRef(ctx, rb.Store, branch); err == nil {
		expected = etag
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	updatedBy := "seed"
	if author != nil {
		updatedBy = author.Handle
	}
	ref := manifest.Ref{
		Snapshot:  snapHash,
		UpdatedAt: rb.clockCursor.UTC(),
		UpdatedBy: updatedBy,
	}
	if _, err := manifest.WriteRef(ctx, rb.Store, branch, ref, expected); err != nil {
		return fmt.Errorf("write ref %q: %w", branch, err)
	}
	rb.Branches[branch] = snapHash
	return nil
}

// AddCollaborator grants role ("read", "write", "admin") on this repo.
func (rb *RepoBuilder) AddCollaborator(ctx context.Context, user *db.User, role string) error {
	return rb.Env.DB.UpsertCollaborator(ctx, rb.Repo.ID, user.ID, role)
}

// ProtectBranch registers a branch protection rule in Postgres.
func (rb *RepoBuilder) ProtectBranch(ctx context.Context, pattern string, requirePR, allowForcePush, requireSigned bool) error {
	_, err := rb.Env.DB.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:         rb.Repo.ID,
		Pattern:        pattern,
		RequirePR:      requirePR,
		AllowForcePush: allowForcePush,
		RequireSigned:  requireSigned,
	})
	return err
}

// SetStatus records a CI commit status check on snapHash.
func (rb *RepoBuilder) SetStatus(ctx context.Context, snapHash, ciContext, state, description, targetURL string, creator *db.User) error {
	creatorID := ""
	if creator != nil {
		creatorID = creator.ID
	}
	_, err := rb.Env.DB.UpsertCommitStatus(ctx, db.CommitStatus{
		RepoID:       rb.Repo.ID,
		SnapshotHash: snapHash,
		Context:      ciContext,
		State:        state,
		Description:  description,
		TargetURL:    targetURL,
		CreatorID:    creatorID,
	})
	return err
}

// OpenPR creates an open pull request between two seeded branches.
func (rb *RepoBuilder) OpenPR(ctx context.Context, author *db.User, title, body, headBranch, baseBranch, summaryNote string) (*db.PullRequest, error) {
	headSnap, ok := rb.Branches[headBranch]
	if !ok {
		return nil, fmt.Errorf("seed: head branch %q not found in %s/%s", headBranch, rb.Repo.OwnerHandle, rb.Repo.Name)
	}
	baseSnap, ok := rb.Branches[baseBranch]
	if !ok {
		return nil, fmt.Errorf("seed: base branch %q not found in %s/%s", baseBranch, rb.Repo.OwnerHandle, rb.Repo.Name)
	}
	pr, err := rb.Env.DB.CreatePullRequest(ctx, db.PullRequest{
		RepoID:       rb.Repo.ID,
		Title:        title,
		Body:         body,
		AuthorID:     author.ID,
		HeadBranch:   headBranch,
		BaseBranch:   baseBranch,
		HeadSnapshot: headSnap,
		BaseSnapshot: baseSnap,
	})
	if err != nil {
		return nil, fmt.Errorf("create PR %q: %w", title, err)
	}
	rb.PRs = append(rb.PRs, SeededPR{
		Owner:   rb.Repo.OwnerHandle,
		Repo:    rb.Repo.Name,
		Number:  pr.Number,
		Title:   pr.Title,
		State:   pr.State,
		Head:    headBranch,
		Base:    baseBranch,
		Summary: summaryNote,
	})
	return pr, nil
}

// MarkPRMerged records a PR as merged in Postgres and updates the summary state.
func (rb *RepoBuilder) MarkPRMerged(ctx context.Context, pr *db.PullRequest, mergedSnap string, merger *db.User) error {
	if err := rb.Env.DB.MarkPullRequestMerged(ctx, pr.ID, pr.HeadSnapshot, pr.BaseSnapshot, mergedSnap, merger.ID); err != nil {
		return err
	}
	for i := range rb.PRs {
		if rb.PRs[i].Number == pr.Number {
			rb.PRs[i].State = "merged"
		}
	}
	return nil
}

// ClosePR marks an open PR as closed.
func (rb *RepoBuilder) ClosePR(ctx context.Context, pr *db.PullRequest) error {
	if err := rb.Env.DB.SetPullRequestState(ctx, pr.ID, "open", "closed"); err != nil {
		return err
	}
	for i := range rb.PRs {
		if rb.PRs[i].Number == pr.Number {
			rb.PRs[i].State = "closed"
		}
	}
	return nil
}

// Comment adds a threaded PR comment (supporting Markdown, @mentions, and #N refs).
func (rb *RepoBuilder) Comment(ctx context.Context, pr *db.PullRequest, author *db.User, body string) error {
	_, err := rb.Env.DB.CreatePRComment(ctx, pr.ID, author.ID, body)
	return err
}

// Star stars the repository as user.
func (rb *RepoBuilder) Star(ctx context.Context, user *db.User) error {
	_, _, err := rb.Env.DB.ToggleStar(ctx, user.ID, rb.Repo.ID)
	return err
}

// Summary converts the builder state into a printable SeededRepo summary.
func (rb *RepoBuilder) Summary() SeededRepo {
	branches := make([]string, 0, len(rb.Branches))
	for b := range rb.Branches {
		branches = append(branches, b)
	}
	sort.Strings(branches)
	return SeededRepo{
		Owner:       rb.Repo.OwnerHandle,
		Name:        rb.Repo.Name,
		Description: rb.Repo.Description,
		Visibility:  rb.Repo.Visibility,
		Branches:    branches,
		PRs:         rb.PRs,
	}
}
