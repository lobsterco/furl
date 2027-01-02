package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// Commit is an immutable commit record.
type Commit struct {
	Version     int                   `json:"version"`
	Parents     []string              `json:"parents"`
	Manifest    string                `json:"manifest"`
	CreatedAt   time.Time             `json:"created_at"` // binary records store Unix seconds+nanos and decode UTC
	Author      string                `json:"author"`
	AuthorName  string                `json:"author_name,omitempty"`
	AuthorEmail string                `json:"author_email,omitempty"`
	Message     string                `json:"message"`
	Meta        map[string]string     `json:"meta,omitempty"`
	Signature   *furlcrypto.Signature `json:"signature,omitempty"`
}

// DisplayAuthor formats the commit's author as "Name <email>", falling back
// to whichever fields are populated (including legacy single-string Author).
func (s Commit) DisplayAuthor() string {
	switch {
	case s.AuthorName != "" && s.AuthorEmail != "":
		return fmt.Sprintf("%s <%s>", s.AuthorName, s.AuthorEmail)
	case s.AuthorName != "":
		return s.AuthorName
	case s.AuthorEmail != "":
		return s.AuthorEmail
	default:
		return s.Author
	}
}

// SigningPayload returns the canonical binary commit record bytes of the
// commit excluding its Signature field so the signature covers every semantic
// field. The stored record is encoded the same way (EncodeCommit).
func (s Commit) SigningPayload() ([]byte, error) {
	return encodeCommitRecord(s, false)
}

// Sign attaches an OpenSSH SSHSIG signature to the commit.
func (s *Commit) Sign(signingKeySpec string) error {
	payload, err := s.SigningPayload()
	if err != nil {
		return err
	}
	sig, err := furlcrypto.SignPayload(payload, signingKeySpec)
	if err != nil {
		return err
	}
	s.Signature = sig
	return nil
}

// Verify checks the commit's embedded SSHSIG signature against allowed signers.
func (s Commit) Verify(allowed []furlcrypto.AllowedSigner) furlcrypto.VerifyResult {
	if s.Signature == nil {
		return furlcrypto.VerifyResult{Signed: false, Reason: "unsigned commit"}
	}
	payload, err := s.SigningPayload()
	if err != nil {
		return furlcrypto.VerifyResult{Signed: true, Valid: false, Reason: err.Error()}
	}
	principal := s.AuthorEmail
	if principal == "" {
		principal = s.Author
	}
	return furlcrypto.VerifyPayload(payload, s.Signature, allowed, principal)
}

// Ref is the mutable pointer stored under refs/.
type Ref struct {
	Commit    string    `json:"commit"`
	Manifest  string    `json:"manifest,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

// UnmarshalJSON decodes a ref JSON document and rejects the removed legacy
// "snapshot" field (the clean-start wire rename to "commit") so an old ref
// never decodes silently as an empty commit hash.
func (r *Ref) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if _, legacy := raw["snapshot"]; legacy {
		return fmt.Errorf("manifest: ref JSON uses removed \"snapshot\" field; expected \"commit\"")
	}
	if _, ok := raw["commit"]; !ok {
		return fmt.Errorf("manifest: ref JSON missing \"commit\" field")
	}
	type refWire struct {
		Commit    string    `json:"commit"`
		Manifest  string    `json:"manifest,omitempty"`
		UpdatedAt time.Time `json:"updated_at"`
		UpdatedBy string    `json:"updated_by,omitempty"`
	}
	var w refWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	r.Commit = w.Commit
	r.Manifest = w.Manifest
	r.UpdatedAt = w.UpdatedAt
	r.UpdatedBy = w.UpdatedBy
	return nil
}

// CommitKeyPrefix is the logical object-key prefix for commit records.
const CommitKeyPrefix = "commits/"

// CommitKey returns the logical metadata key for a commit hash. Commit keys are
// bare hashes (no ".json" suffix); legacy commits/<hash>.json objects are not
// recognized.
func CommitKey(hash string) string { return CommitKeyPrefix + hash }

// ParseCommitKey extracts the commit hash from a logical commit key. It
// rejects empty hashes, nested paths, and the removed ".json" suffix.
func ParseCommitKey(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, CommitKeyPrefix)
	if !ok || rest == "" || strings.Contains(rest, "/") || strings.HasSuffix(rest, ".json") {
		return "", false
	}
	return rest, true
}

// RefForCommit builds a Ref that caches the commit's manifest hash.
func RefForCommit(commitHash string, commit *Commit, updatedAt time.Time, updatedBy string) Ref {
	ref := Ref{Commit: commitHash, UpdatedAt: updatedAt, UpdatedBy: updatedBy}
	if commit != nil {
		ref.Manifest = commit.Manifest
	}
	return ref
}

// EncodeCommit renders the canonical binary commit record (magic FURLCMIT;
// see commit_codec.go). Its BLAKE3 hash (keyed when the repo has a cipher) is
// the commit hash.
func EncodeCommit(s Commit) ([]byte, error) { return encodeCommitRecord(s, true) }

// WriteCommit stores an unencrypted commit and returns its hash.
func WriteCommit(ctx context.Context, st store.Store, s Commit) (string, error) {
	return WriteCommitSealed(ctx, st, s, nil)
}

// WriteCommitSealed stores and optionally encrypts a commit.
func WriteCommitSealed(ctx context.Context, st store.Store, s Commit, cipher *furlcrypto.Cipher) (string, error) {
	plain, err := EncodeCommit(s)
	if err != nil {
		return "", err
	}
	hash := chunk.Hex(cipher.ChunkID(plain))
	key := CommitKey(hash)
	if err := putLogicalPlain(ctx, st, key, plain, store.CodecRaw, canonicalAAD(cipher, "commit:", hash), cipher); err != nil {
		return "", err
	}
	return hash, nil
}

// ReadCommit loads an unencrypted commit by hash.
func ReadCommit(ctx context.Context, st store.Store, hash string) (*Commit, error) {
	return ReadCommitSealed(ctx, st, hash, nil)
}

// ReadCommitSealed loads and optionally decrypts a commit by hash.
func ReadCommitSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (*Commit, error) {
	plain, err := readLogicalPlain(ctx, st, CommitKey(hash), store.CodecRaw, canonicalAAD(cipher, "commit:", hash), cipher)
	if err != nil {
		if errors.Is(err, furlcrypto.ErrCorruptCipher) {
			return nil, fmt.Errorf("manifest: decrypt commit %s: %w", hash, err)
		}
		return nil, err
	}
	// decodeCommitBinary returns zero-copy string views into plain. That is
	// safe here because plain is either freshly decompressed/opened or a cached
	// history member buffer that is immutable after insert; callers must not
	// mutate it. Public DecodeCommit clones its input instead.
	s, err := decodeCommitBinary(plain)
	if err != nil {
		return nil, fmt.Errorf("manifest: decode commit %s: %w", hash, err)
	}
	return s, nil
}

func refKey(kind, name string) string { return "refs/" + kind + "/" + name }

// ReadRef loads a branch ref and its ETag.
func ReadRef(ctx context.Context, st store.Store, branch string) (*Ref, string, error) {
	if err := store.ValidateRefName(branch); err != nil {
		return nil, "", err
	}
	rc, etag, err := st.Get(ctx, refKey("branches", branch))
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	var r Ref
	if err := json.NewDecoder(rc).Decode(&r); err != nil {
		return nil, "", fmt.Errorf("manifest: decode ref %s: %w", branch, err)
	}
	return &r, etag, nil
}

// WriteRef atomically updates a branch ref. An empty expectedETag creates the
// ref only if absent.
func WriteRef(ctx context.Context, st store.Store, branch string, r Ref, expectedETag string) (string, error) {
	if err := store.ValidateRefName(branch); err != nil {
		return "", err
	}
	plain, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if expectedETag == "" {
		return st.PutIfAbsent(ctx, refKey("branches", branch), bytes.NewReader(plain))
	}
	return st.CompareAndSwap(ctx, refKey("branches", branch), expectedETag, bytes.NewReader(plain))
}

// ListBranchNames returns the sorted names of every branch ref in the store
// from a single List call, without fetching any ref bodies.
func ListBranchNames(ctx context.Context, st store.Store) ([]string, error) {
	infos, err := st.List(ctx, "refs/branches/")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.Key[len("refs/branches/"):])
	}
	sort.Strings(names)
	return names, nil
}

// ListBranches returns every branch ref in the store, fetching ref bodies
// concurrently from the object-store keys returned by a single List call.
func ListBranches(ctx context.Context, st store.Store) (map[string]Ref, error) {
	infos, err := st.List(ctx, "refs/branches/")
	if err != nil {
		return nil, err
	}
	if pf := store.AsGetPrefetcher(st); pf != nil && len(infos) > 1 {
		keys := make([]string, len(infos))
		for i, info := range infos {
			keys[i] = info.Key
		}
		_ = pf.PrefetchGetURLs(ctx, keys)
	}
	out := make(map[string]Ref, len(infos))
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(128)
	for _, info := range infos {
		name := info.Key[len("refs/branches/"):]
		g.Go(func() error {
			ref, _, err := ReadRef(gctx, st, name)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				return err
			}
			mu.Lock()
			out[name] = *ref
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// IsAncestor reports whether ancestor is reachable from descendant.
func IsAncestor(ctx context.Context, st store.Store, ancestor, descendant string) (bool, error) {
	return IsAncestorSealed(ctx, st, ancestor, descendant, nil)
}

// IsAncestorSealed walks commit parents breadth-first, decrypting with cipher
// when non-nil. Parents are the only ancestry source: commits no longer embed
// ancestor hints (FURLCMIT v1), and the derived commit-graph accelerator is
// not implemented yet.
func IsAncestorSealed(ctx context.Context, st store.Store, ancestor, descendant string, cipher *furlcrypto.Cipher) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	seen := map[string]struct{}{}
	queue := []string{descendant}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if _, ok := seen[cur]; ok {
			continue
		}
		seen[cur] = struct{}{}
		commit, err := ReadCommitSealed(ctx, st, cur, cipher)
		if err != nil {
			return false, err
		}
		for _, p := range commit.Parents {
			if p == ancestor {
				return true, nil
			}
			queue = append(queue, p)
		}
	}
	return false, nil
}

// FindLCA returns the lowest common ancestor of commits a and b.
func FindLCA(ctx context.Context, st store.Store, a, b string) (string, error) {
	return FindLCASealed(ctx, st, a, b, nil)
}

// FindLCASealed finds the LCA, decrypting commits with cipher when non-nil.
//
// On criss-cross merges there can be multiple maximal common ancestors with the
// same distance score; we deterministically break ties by commit hash so
// FindLCA(a, b) == FindLCA(b, a) is always symmetric regardless of parent
// ordering.
func FindLCASealed(ctx context.Context, st store.Store, a, b string, cipher *furlcrypto.Cipher) (string, error) {
	if a == "" || b == "" {
		return "", nil
	}
	if a == b {
		return a, nil
	}

	parents := map[string][]string{}
	loadParents := func(hash string) ([]string, error) {
		if ps, ok := parents[hash]; ok {
			return ps, nil
		}
		commit, err := ReadCommitSealed(ctx, st, hash, cipher)
		if err != nil {
			return nil, err
		}
		ps := append([]string(nil), commit.Parents...)
		parents[hash] = ps
		return ps, nil
	}

	bfsDist := func(start string) (map[string]int, error) {
		dist := map[string]int{start: 0}
		queue := []string{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			ps, err := loadParents(cur)
			if err != nil {
				return nil, err
			}
			d := dist[cur] + 1
			for _, p := range ps {
				if _, ok := dist[p]; !ok {
					dist[p] = d
					queue = append(queue, p)
				}
			}
		}
		return dist, nil
	}

	distA, err := bfsDist(a)
	if err != nil {
		return "", err
	}
	distB, err := bfsDist(b)
	if err != nil {
		return "", err
	}

	// The set of common ancestors is downward-closed: every parent of a
	// common ancestor is also a common ancestor. A common ancestor v is
	// therefore non-maximal if and only if v is a direct parent of some common
	// ancestor u. Score only maximal common ancestors so a shallow branch
	// merge (e.g. main merged forward from a stack tip) never lets an older
	// ancestor win on raw distance.
	common := make(map[string]struct{}, len(distA))
	for cur := range distA {
		if _, ok := distB[cur]; ok {
			common[cur] = struct{}{}
		}
	}
	nonMaximal := map[string]struct{}{}
	for cur := range common {
		for _, p := range parents[cur] {
			if _, ok := common[p]; ok {
				nonMaximal[p] = struct{}{}
			}
		}
	}

	best := ""
	bestScore := -1
	for cur := range common {
		if _, skip := nonMaximal[cur]; skip {
			continue
		}
		score := distA[cur] + distB[cur]
		if best == "" || score < bestScore || (score == bestScore && cur < best) {
			best = cur
			bestScore = score
		}
	}
	return best, nil
}
