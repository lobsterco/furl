package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// Snapshot is an immutable commit record.
type Snapshot struct {
	Version     int                   `json:"version"`
	Parents     []string              `json:"parents"`
	Manifest    string                `json:"manifest"`
	CreatedAt   time.Time             `json:"created_at"`
	Author      string                `json:"author"`
	AuthorName  string                `json:"author_name,omitempty"`
	AuthorEmail string                `json:"author_email,omitempty"`
	Message     string                `json:"message"`
	Meta        map[string]string     `json:"meta,omitempty"`
	Signature   *furlcrypto.Signature `json:"signature,omitempty"`
	Ancestors   []string              `json:"ancestors,omitempty"`
}

// DisplayAuthor formats the snapshot's author as "Name <email>", falling back
// to whichever fields are populated (including legacy single-string Author).
func (s Snapshot) DisplayAuthor() string {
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

// SigningPayload returns the canonical JSON bytes of the snapshot excluding
// its Signature field so the signature covers every semantic field.
func (s Snapshot) SigningPayload() ([]byte, error) {
	unsigned := s
	unsigned.Signature = nil
	return json.Marshal(unsigned)
}

// Sign attaches an OpenSSH SSHSIG signature to the snapshot.
func (s *Snapshot) Sign(signingKeySpec string) error {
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

// Verify checks the snapshot's embedded SSHSIG signature against allowed signers.
func (s Snapshot) Verify(allowed []furlcrypto.AllowedSigner) furlcrypto.VerifyResult {
	if s.Signature == nil {
		return furlcrypto.VerifyResult{Signed: false, Reason: "unsigned snapshot"}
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
	Snapshot  string    `json:"snapshot"`
	Manifest  string    `json:"manifest,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

// RefForSnapshot builds a Ref that caches the snapshot's manifest hash.
func RefForSnapshot(snapHash string, snap *Snapshot, updatedAt time.Time, updatedBy string) Ref {
	ref := Ref{Snapshot: snapHash, UpdatedAt: updatedAt, UpdatedBy: updatedBy}
	if snap != nil {
		ref.Manifest = snap.Manifest
	}
	return ref
}

// MaxSnapshotAncestors caps the first-parent ancestor hint stored on snapshots.
const MaxSnapshotAncestors = 49

// BuildAncestors returns the first-parent ancestor hint for a snapshot whose
// first parent is parentHash with snapshot parent.
func BuildAncestors(parentHash string, parent *Snapshot) []string {
	if parentHash == "" {
		return nil
	}
	out := make([]string, 0, MaxSnapshotAncestors)
	seen := map[string]struct{}{parentHash: {}}
	out = append(out, parentHash)
	if parent != nil {
		for _, a := range parent.Ancestors {
			if a == "" {
				continue
			}
			if _, dup := seen[a]; dup {
				continue
			}
			seen[a] = struct{}{}
			out = append(out, a)
			if len(out) >= MaxSnapshotAncestors {
				break
			}
		}
	}
	if len(out) > MaxSnapshotAncestors {
		out = out[:MaxSnapshotAncestors]
	}
	return out
}

// EncodeSnapshot renders canonical snapshot JSON.
func EncodeSnapshot(s Snapshot) ([]byte, error) { return json.Marshal(s) }

// WriteSnapshot stores an unencrypted snapshot and returns its hash.
func WriteSnapshot(ctx context.Context, st store.Store, s Snapshot) (string, error) {
	return WriteSnapshotSealed(ctx, st, s, nil)
}

// WriteSnapshotSealed stores and optionally encrypts a snapshot.
func WriteSnapshotSealed(ctx context.Context, st store.Store, s Snapshot, cipher *furlcrypto.Cipher) (string, error) {
	plain, err := EncodeSnapshot(s)
	if err != nil {
		return "", err
	}
	hash := chunk.Hex(cipher.ChunkID(plain))
	wire := plain
	if cipher != nil {
		wire, err = cipher.Seal(furlcrypto.DomainMeta, "snapshot:"+hash, plain)
		if err != nil {
			return "", err
		}
	}
	key := "snapshots/" + hash + ".json"
	if _, err := st.PutIfAbsent(ctx, key, bytes.NewReader(wire)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return "", err
	}
	return hash, nil
}

// ReadSnapshot loads an unencrypted snapshot by hash.
func ReadSnapshot(ctx context.Context, st store.Store, hash string) (*Snapshot, error) {
	return ReadSnapshotSealed(ctx, st, hash, nil)
}

// ReadSnapshotSealed loads and optionally decrypts a snapshot by hash.
func ReadSnapshotSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (*Snapshot, error) {
	rc, _, err := st.Get(ctx, "snapshots/"+hash+".json")
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	wire, err := readAll(rc)
	if err != nil {
		return nil, err
	}
	plain, err := cipher.Open(furlcrypto.DomainMeta, "snapshot:"+hash, wire)
	if err != nil {
		return nil, fmt.Errorf("manifest: decrypt snapshot %s: %w", hash, err)
	}
	var s Snapshot
	if err := json.Unmarshal(plain, &s); err != nil {
		return nil, fmt.Errorf("manifest: decode snapshot %s: %w", hash, err)
	}
	return &s, nil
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

// ReadTag loads a tag ref and its ETag.
func ReadTag(ctx context.Context, st store.Store, tag string) (*Ref, string, error) {
	if err := store.ValidateRefName(tag); err != nil {
		return nil, "", err
	}
	rc, etag, err := st.Get(ctx, refKey("tags", tag))
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	var r Ref
	if err := json.NewDecoder(rc).Decode(&r); err != nil {
		return nil, "", fmt.Errorf("manifest: decode tag %s: %w", tag, err)
	}
	return &r, etag, nil
}

// WriteTag atomically updates a tag ref. An empty expectedETag creates the tag
// only if absent.
func WriteTag(ctx context.Context, st store.Store, tag string, r Ref, expectedETag string) (string, error) {
	if err := store.ValidateRefName(tag); err != nil {
		return "", err
	}
	plain, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if expectedETag == "" {
		return st.PutIfAbsent(ctx, refKey("tags", tag), bytes.NewReader(plain))
	}
	return st.CompareAndSwap(ctx, refKey("tags", tag), expectedETag, bytes.NewReader(plain))
}

// ListTagNames returns the sorted names of every tag ref in the store from a
// single List call, without fetching any ref bodies.
func ListTagNames(ctx context.Context, st store.Store) ([]string, error) {
	infos, err := st.List(ctx, "refs/tags/")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.Key[len("refs/tags/"):])
	}
	sort.Strings(names)
	return names, nil
}

// ListTags returns every tag ref in the store, fetching ref bodies
// concurrently from the object-store keys returned by a single List call.
func ListTags(ctx context.Context, st store.Store) (map[string]Ref, error) {
	infos, err := st.List(ctx, "refs/tags/")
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
		name := info.Key[len("refs/tags/"):]
		g.Go(func() error {
			ref, _, err := ReadTag(gctx, st, name)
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

// IsAncestorSealed walks snapshot parents, decrypting with cipher when non-nil.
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
		snap, err := ReadSnapshotSealed(ctx, st, cur, cipher)
		if err != nil {
			return false, err
		}
		for _, a := range snap.Ancestors {
			if a == ancestor {
				return true, nil
			}
		}
		for _, p := range snap.Parents {
			if p == ancestor {
				return true, nil
			}
			queue = append(queue, p)
		}
	}
	return false, nil
}

// FindLCA returns the lowest common ancestor of snapshots a and b.
func FindLCA(ctx context.Context, st store.Store, a, b string) (string, error) {
	return FindLCASealed(ctx, st, a, b, nil)
}

// FindLCASealed finds the LCA, decrypting snapshots with cipher when non-nil.
//
// On criss-cross merges there can be multiple maximal common ancestors with the
// same distance score; we deterministically break ties by snapshot hash so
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
		snap, err := ReadSnapshotSealed(ctx, st, hash, cipher)
		if err != nil {
			return nil, err
		}
		ps := append([]string(nil), snap.Parents...)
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
