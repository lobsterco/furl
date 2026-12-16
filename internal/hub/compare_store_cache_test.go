package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
	"golang.org/x/crypto/ssh"
)

type compareCacheSpyStore struct {
	base store.Store
	mu   sync.Mutex
	gets map[string]int
	puts map[string]int
}

func newCompareCacheSpyStore(base store.Store) *compareCacheSpyStore {
	return &compareCacheSpyStore{base: base, gets: map[string]int{}, puts: map[string]int{}}
}

func (s *compareCacheSpyStore) Unwrap() store.Store { return s.base }

func (s *compareCacheSpyStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.mu.Lock()
	s.gets[key]++
	s.mu.Unlock()
	return s.base.Get(ctx, key)
}

func (s *compareCacheSpyStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	s.gets[key]++
	s.mu.Unlock()
	return s.base.GetRange(ctx, key, off, length)
}

func (s *compareCacheSpyStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	s.mu.Lock()
	s.puts[key]++
	s.mu.Unlock()
	return s.base.PutIfAbsent(ctx, key, r)
}

func (s *compareCacheSpyStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	s.mu.Lock()
	s.puts[key]++
	s.mu.Unlock()
	return s.base.CompareAndSwap(ctx, key, expectedETag, r)
}

func (s *compareCacheSpyStore) Delete(ctx context.Context, key string) error {
	return s.base.Delete(ctx, key)
}

func (s *compareCacheSpyStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	return s.base.List(ctx, prefix)
}

func (s *compareCacheSpyStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	return s.base.ListAfter(ctx, prefix, startAfter)
}

func (s *compareCacheSpyStore) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets = map[string]int{}
	s.puts = map[string]int{}
}

func (s *compareCacheSpyStore) getCount(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[key]
}

func (s *compareCacheSpyStore) getKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.gets))
	for k := range s.gets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (s *compareCacheSpyStore) putKeysMatching(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.puts {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

type compareCacheFixture struct {
	srv      *Server
	pg       *db.Store
	rp       *db.Repo
	managed  *compareCacheSpyStore
	repo     *compareCacheSpyStore
	baseSnap string
	headSnap string
}

func newCompareCacheFixture(t *testing.T, storageMode string) *compareCacheFixture {
	t.Helper()
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	u, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:       "alice",
		Email:        "alice@example.com",
		PasswordHash: "pw",
		DisplayName:  "Alice",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID:     u.ID,
		Name:        "compare-cache",
		Visibility:  "public",
		StorageMode: storageMode,
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	managedFS, err := store.NewLocalFS(filepath.Join(t.TempDir(), "managed"))
	if err != nil {
		t.Fatalf("NewLocalFS(managed): %v", err)
	}
	repoFS, err := store.NewLocalFS(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatalf("NewLocalFS(repo): %v", err)
	}
	managed := newCompareCacheSpyStore(managedFS)
	repo := newCompareCacheSpyStore(repoFS)
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: managed,
		SecretKey:    []byte("compare-cache-test-secret-32by!!"),
		InviteOnly:   true,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	baseSnap := writeCompareTestCommit(t, ctx, repo, "base commit", nil, map[string]string{
		"app.txt": "line one\nline two\n",
	})
	if _, err := manifest.WriteRef(ctx, repo, "main", manifest.Ref{Snapshot: baseSnap, UpdatedAt: time.Now().UTC()}, ""); err != nil {
		t.Fatalf("WriteRef(main): %v", err)
	}
	headSnap := writeCompareTestCommit(t, ctx, repo, "feature commit", []string{baseSnap}, map[string]string{
		"app.txt": "line one\nfurl line\n",
		"new.txt": "brand new file\n",
	})
	if _, err := manifest.WriteRef(ctx, repo, "feat", manifest.Ref{Snapshot: headSnap, UpdatedAt: time.Now().UTC()}, ""); err != nil {
		t.Fatalf("WriteRef(feat): %v", err)
	}
	return &compareCacheFixture{
		srv:      srv,
		pg:       pg,
		rp:       rp,
		managed:  managed,
		repo:     repo,
		baseSnap: baseSnap,
		headSnap: headSnap,
	}
}

func writeCompareTestCommit(t *testing.T, ctx context.Context, st store.Store, message string, parents []string, files map[string]string) string {
	t.Helper()
	pw, err := chunk.NewPackWriter(st)
	if err != nil {
		t.Fatalf("NewPackWriter: %v", err)
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	entries := make([]manifest.Entry, 0, len(paths))
	for _, p := range paths {
		data := []byte(files[p])
		var hashes []string
		fileHash, size, err := chunk.ChunkReader(bytes.NewReader(data), chunk.Options{}, func(h [32]byte, raw []byte) error {
			hashes = append(hashes, chunk.Hex(h))
			return pw.Add(h, raw)
		})
		if err != nil {
			t.Fatalf("ChunkReader(%s): %v", p, err)
		}
		entries = append(entries, manifest.Entry{
			Path:     p,
			Kind:     "file",
			Mode:     0o644,
			Size:     size,
			FileHash: chunk.Hex(fileHash),
			Chunks:   hashes,
		})
	}
	if err := pw.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if packs := pw.Packs(); len(packs) > 0 {
		if _, err := chunk.WriteIndex(ctx, st, packs); err != nil {
			t.Fatalf("WriteIndex: %v", err)
		}
	}
	built, err := manifest.Build(entries)
	if err != nil {
		t.Fatalf("manifest.Build: %v", err)
	}
	manifestHash, err := manifest.PersistAll(ctx, st, built)
	if err != nil {
		t.Fatalf("manifest.PersistAll: %v", err)
	}
	snap := manifest.Snapshot{
		Version:     manifest.Version,
		Parents:     parents,
		Manifest:    manifestHash,
		CreatedAt:   time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC),
		Author:      "Alice <alice@example.com>",
		AuthorName:  "Alice",
		AuthorEmail: "alice@example.com",
		Message:     message,
	}
	hash, err := manifest.WriteSnapshot(ctx, st, snap)
	if err != nil {
		t.Fatalf("WriteSnapshot: %v", err)
	}
	return hash
}

func TestCompareStoreCacheRoundTripFidelity(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	res := &CompareResult{
		Encrypted:     false,
		BaseRef:       "main",
		HeadRef:       "feat",
		BaseSnapshot:  "aaaa1111",
		HeadSnapshot:  "bbbb2222",
		LCASnapshot:   "cccc3333",
		TotalChanged:  3,
		DiffTruncated: true,
		MergeStatus:   "clean-3way",
		ConflictPaths: []string{"conflict.txt"},
		MetricDeltas: []MetricDelta{
			{Key: "epoch", Old: "1", New: "2", Kind: "changed"},
			{Key: "lr", Old: "", New: "0.001", Kind: "added"},
		},
		Changes: []manifest.FileChange{{
			Path: "app.txt",
			Kind: manifest.ChangeModified,
			Old: &manifest.Entry{
				Path:     "app.txt",
				Kind:     "file",
				Mode:     0o644,
				Size:     12,
				FileHash: "oldfilehash",
				Chunks:   []string{"chunk1", "chunk2"},
			},
			New: &manifest.Entry{
				Path:     "app.txt",
				Kind:     "file",
				Mode:     0o644,
				Size:     14,
				FileHash: "newfilehash",
				Chunks:   []string{"chunk3"},
			},
		}},
		Commits: []BrowseCommit{{
			Hash:             "bbbb2222",
			ShortHash:        "bbbb2222",
			Parents:          []string{"aaaa1111"},
			Message:          "feat: update app",
			Author:           "Alice <alice@example.com>",
			CreatedAt:        now,
			Signed:           true,
			SignedUnverified: true,
			Tags:             []string{"v1.0.0"},
			Meta:             map[string]string{"epoch": "2"},
			Statuses: []db.CommitStatus{{
				ID:           "cst_1",
				RepoID:       "rep_1",
				SnapshotHash: "bbbb2222",
				Context:      "ci/test",
				State:        "success",
				Description:  "all green",
				TargetURL:    "https://ci.example.test/run/1",
				CreatorID:    "usr_1",
				CreatedAt:    now,
				UpdatedAt:    now,
			}},
		}},
		Files: []WebDiffFile{{
			Path:                "app.txt",
			Slug:                diffFileSlug("app.txt"),
			Status:              "modified",
			Adapter:             "text",
			Summary:             "1 change",
			OldSize:             12,
			NewSize:             14,
			Truncated:           true,
			RawLineCommentCount: 2,
			InlineComments: map[string][]db.PRComment{
				"line:new:1": {{ID: "c1", FilePath: "app.txt", Body: "looks good"}},
			},
			Sections: []WebDiffSection{{
				Kind:   "text",
				Title:  "app.txt",
				SecKey: "s0",
				Hunks: []diff.TextHunk{{
					OldStart: 1,
					OldLines: 2,
					NewStart: 1,
					NewLines: 2,
					Lines:    []string{" line one", "-line two", "+furl line"},
				}},
				TextHunks: []WebDiffHunk{{
					OldStart: 1,
					OldLines: 2,
					NewStart: 1,
					NewLines: 2,
					Lines: []WebDiffLine{
						{OldNum: 1, NewNum: 1, Side: "new", SecKey: "s0", LineNum: 1, Class: "diff-ctx", Text: " line one", AnchorKey: "line:new:1", AnchorID: "diff-x-R1"},
						{OldNum: 2, NewNum: 0, Side: "old", SecKey: "s0", LineNum: 2, Class: "diff-del", Text: "-line two", AnchorKey: "line:old:2", AnchorID: "diff-x-L2"},
					},
				}},
				Items: []diff.KVItem{{Op: "~", Key: "k", OldValue: "1", Value: "2"}},
				KVRows: []WebDiffKVRow{{
					RowNum:    1,
					Item:      diff.KVItem{Op: "~", Key: "k", OldValue: "1", Value: "2"},
					RowClass:  "diff-row-mod",
					AnchorKey: "row:1",
					AnchorID:  "diff-x-row-1",
					Quote:     "k",
				}},
				Columns:     []string{"name", "value"},
				Rows:        [][]string{{"+", "a", "1"}},
				TableRows:   []WebDiffRow{{RowNum: 1, Cells: []string{"+", "a", "1"}, RowClass: "diff-row-add", AnchorKey: "row:1", AnchorID: "diff-x-row-1", Quote: "a"}},
				Truncated:   true,
				OldImgURL:   template.URL("/taylor/demo/raw/main/old.png"),
				NewImgURL:   template.URL("data:image/png;base64,AAAA"),
				DiffImgData: template.URL("data:image/png;base64,BBBB"),
				DiffPct:     "12.5%",
				OldAudioURL: template.URL("/taylor/demo/raw/main/old.wav"),
				NewAudioURL: template.URL("data:audio/wav;base64,CCCC"),
				Body:        "## body <b>ok</b>",
			}},
			RawTextHunks: []WebDiffHunk{{
				OldStart: 1,
				OldLines: 1,
				NewStart: 1,
				NewLines: 1,
				Lines:    []WebDiffLine{{Text: "-old", Class: "diff-del"}},
			}},
		}},
	}
	env := compareStoreCacheEnvelope{
		Version:       compareStoreCacheVersion,
		RepoID:        "rep_abc123",
		OwnerHandle:   "alice",
		RepoName:      "demo",
		BaseSnapshot:  res.BaseSnapshot,
		HeadSnapshot:  res.HeadSnapshot,
		SignersDigest: "deadbeef",
		Result:        res,
	}
	encoded, err := encodeCompareStoreCacheEnvelope(env)
	if err != nil {
		t.Fatalf("encodeCompareStoreCacheEnvelope: %v", err)
	}
	if len(encoded) > maxCompareStoreCacheBytes {
		t.Fatalf("encoded payload = %d bytes, want <= %d", len(encoded), maxCompareStoreCacheBytes)
	}
	decoded, err := decodeCompareStoreCacheEnvelope(encoded)
	if err != nil {
		t.Fatalf("decodeCompareStoreCacheEnvelope: %v", err)
	}
	if decoded.Version != env.Version || decoded.RepoID != env.RepoID || decoded.OwnerHandle != env.OwnerHandle || decoded.RepoName != env.RepoName || decoded.SignersDigest != env.SignersDigest {
		t.Fatalf("envelope metadata mismatch: got %+v", decoded)
	}
	got := decoded.Result
	if got.TotalChanged != res.TotalChanged || got.LCASnapshot != res.LCASnapshot || got.MergeStatus != res.MergeStatus {
		t.Fatalf("CompareResult scalar mismatch: got %+v", got)
	}
	if len(got.Files) != 1 || len(got.Files[0].Sections) != 1 || len(got.Files[0].Sections[0].TextHunks) != 1 || len(got.Files[0].Sections[0].TextHunks[0].Lines) != 2 {
		t.Fatalf("CompareResult files/hunks/lines did not round-trip: %+v", got.Files)
	}
	if len(got.Commits) != 1 || got.Commits[0].Hash != res.Commits[0].Hash || len(got.Commits[0].Statuses) != 1 {
		t.Fatalf("CompareResult commits did not round-trip: %+v", got.Commits)
	}
	if len(got.MetricDeltas) != 2 || got.MetricDeltas[0] != res.MetricDeltas[0] || got.MetricDeltas[1] != res.MetricDeltas[1] {
		t.Fatalf("CompareResult metric deltas did not round-trip: %+v", got.MetricDeltas)
	}
	if !reflect.DeepEqual(got, res) {
		t.Fatalf("CompareResult round-trip mismatch:\n got=%#v\nwant=%#v", got, res)
	}
}

func TestCompareStoreCacheColdStartHitHydratesFreshStatusesAndTags(t *testing.T) {
	f := newCompareCacheFixture(t, "managed")
	ctx := context.Background()

	first, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(first): %v", err)
	}
	if len(first.Files) != 2 || first.TotalChanged != 2 || first.degraded {
		t.Fatalf("unexpected first compare result: files=%d total=%d degraded=%v", len(first.Files), first.TotalChanged, first.degraded)
	}
	key, ok := compareStoreCacheKey(f.rp.ID, f.baseSnap, f.headSnap)
	if !ok {
		t.Fatalf("compareStoreCacheKey returned !ok for valid IDs")
	}
	if got := f.managed.getCount(key); got == 0 {
		t.Fatalf("expected persistent cache write/read at %q, got count 0", key)
	}
	rc, _, err := f.managed.base.Get(ctx, key)
	if err != nil {
		t.Fatalf("persistent compare cache object %q missing: %v", key, err)
	}
	_ = rc.Close()

	// Add fresh mutable metadata AFTER the first compute.
	if _, err := f.pg.UpsertCommitStatus(ctx, db.CommitStatus{
		RepoID:       f.rp.ID,
		SnapshotHash: f.headSnap,
		Context:      "ci/deploy",
		State:        "success",
		Description:  "deployed",
	}); err != nil {
		t.Fatalf("UpsertCommitStatus: %v", err)
	}
	if _, err := manifest.WriteTag(ctx, f.repo, "v1.0.0", manifest.Ref{Snapshot: f.headSnap, UpdatedAt: time.Now().UTC()}, ""); err != nil {
		t.Fatalf("WriteTag: %v", err)
	}

	// Simulate a cold process: clear both in-memory caches.
	f.srv.compareCache.Clear()
	f.srv.metaCache.Delete(f.rp.ID)
	f.repo.resetCounts()
	f.managed.resetCounts()

	second, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(second): %v", err)
	}
	if f.managed.getCount(key) != 1 {
		t.Fatalf("persistent cache reads = %d, want 1", f.managed.getCount(key))
	}
	// Metadata reads (config.json, refs/) are fine, but snapshots/manifests/
	// indexes/packs must not be read on a persistent cache hit.
	for _, k := range f.repo.getKeys() {
		if strings.HasPrefix(k, "snapshots/") || strings.HasPrefix(k, "manifests/") || strings.HasPrefix(k, "indexes/") || strings.HasPrefix(k, "packs/") || strings.HasPrefix(k, "chunks/") {
			t.Fatalf("persistent cache hit unexpectedly read repository object %q (all keys: %v)", k, f.repo.getKeys())
		}
	}
	if len(second.Files) != 2 || second.TotalChanged != 2 {
		t.Fatalf("unexpected second compare result: files=%d total=%d", len(second.Files), second.TotalChanged)
	}
	if second.BaseRef != "main" || second.HeadRef != "feat" {
		t.Fatalf("second refs = %q..%q, want main..feat", second.BaseRef, second.HeadRef)
	}
	var headCommit *BrowseCommit
	for i := range second.Commits {
		if second.Commits[i].Hash == f.headSnap {
			headCommit = &second.Commits[i]
			break
		}
	}
	if headCommit == nil {
		t.Fatalf("head commit %s missing from cached result commits: %+v", f.headSnap, second.Commits)
	}
	hasStatus := false
	for _, st := range headCommit.Statuses {
		if st.Context == "ci/deploy" && st.State == "success" {
			hasStatus = true
		}
	}
	if !hasStatus {
		t.Fatalf("fresh commit status not hydrated: %+v", headCommit.Statuses)
	}
	hasTag := false
	for _, tag := range headCommit.Tags {
		if tag == "v1.0.0" {
			hasTag = true
		}
	}
	if !hasTag {
		t.Fatalf("fresh tag not hydrated: %+v", headCommit.Tags)
	}
	// The in-memory compareLRU must have been warmed by the persistent hit.
	cacheKey := f.rp.ID + ":" + f.rp.OwnerHandle + "/" + f.rp.Name + ":" + f.baseSnap + ":" + f.headSnap
	if _, ok := f.srv.compareCache.Get(cacheKey, "main", "feat"); !ok {
		t.Fatalf("persistent cache hit did not warm compareCache for key %q", cacheKey)
	}
}

func TestCompareStoreCacheRenameInvalidatesCachedEntry(t *testing.T) {
	f := newCompareCacheFixture(t, "managed")
	ctx := context.Background()

	first, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(first): %v", err)
	}
	if len(first.Files) == 0 {
		t.Fatal("expected diff files")
	}
	key, ok := compareStoreCacheKey(f.rp.ID, f.baseSnap, f.headSnap)
	if !ok {
		t.Fatal("compareStoreCacheKey failed")
	}
	// Poison the cached result for the OLD repo name so we can prove the renamed
	// repo ignores it.
	env := compareStoreCacheEnvelope{
		Version:      compareStoreCacheVersion,
		RepoID:       f.rp.ID,
		OwnerHandle:  f.rp.OwnerHandle,
		RepoName:     f.rp.Name,
		BaseSnapshot: f.baseSnap,
		HeadSnapshot: f.headSnap,
		Result:       cloneCompareForRequest(first, "main", "feat"),
	}
	env.Result.Files[0].Summary = "STALE-OLD-REPO-NAME"
	payload, err := encodeCompareStoreCacheEnvelope(env)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := f.managed.base.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := f.managed.base.PutIfAbsent(ctx, key, bytes.NewReader(payload)); err != nil {
		t.Fatalf("PutIfAbsent: %v", err)
	}

	f.srv.compareCache.Clear()
	renamed := *f.rp
	renamed.Name = "renamed-cache"
	f.repo.resetCounts()

	res, err := f.srv.computeCompareCached(ctx, f.repo, &renamed, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(renamed): %v", err)
	}
	if len(res.Files) == 0 || res.Files[0].Summary == "STALE-OLD-REPO-NAME" {
		t.Fatalf("renamed repo used stale cached CompareResult: %+v", res.Files)
	}
	recomputed := false
	for _, k := range f.repo.getKeys() {
		if k != "config.json" {
			recomputed = true
			break
		}
	}
	if !recomputed {
		t.Fatal("renamed repo did not recompute the comparison (no repository object reads)")
	}

	// Verify the renamed envelope was persisted and is now served on cold start.
	rc, _, err := f.managed.base.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get refreshed cache: %v", err)
	}
	refreshed, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll refreshed cache: %v", err)
	}
	newEnv, err := decodeCompareStoreCacheEnvelope(refreshed)
	if err != nil {
		t.Fatalf("decode refreshed cache: %v", err)
	}
	if newEnv.RepoName != "renamed-cache" {
		t.Fatalf("refreshed cache RepoName = %q, want renamed-cache", newEnv.RepoName)
	}

	f.srv.compareCache.Clear()
	f.repo.resetCounts()
	cached, err := f.srv.computeCompareCached(ctx, f.repo, &renamed, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(renamed cold): %v", err)
	}
	if len(cached.Files) == 0 || cached.Files[0].Summary == "STALE-OLD-REPO-NAME" {
		t.Fatalf("cold renamed read returned stale result: %+v", cached.Files)
	}
	for _, k := range f.repo.getKeys() {
		if k != "config.json" {
			t.Fatalf("cold renamed persistent hit unexpectedly read %q", k)
		}
	}
}

func TestCompareStoreCacheBYOBSWritesOnlyManagedStore(t *testing.T) {
	f := newCompareCacheFixture(t, "byobs")
	ctx := context.Background()
	if _, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", ""); err != nil {
		t.Fatalf("computeCompareCached(byobs): %v", err)
	}
	key, ok := compareStoreCacheKey(f.rp.ID, f.baseSnap, f.headSnap)
	if !ok {
		t.Fatal("compareStoreCacheKey failed")
	}
	rc, _, err := f.managed.base.Get(ctx, key)
	if err != nil {
		t.Fatalf("managed store missing cache object %q: %v", key, err)
	}
	_ = rc.Close()

	objs, err := f.repo.base.List(ctx, "hub-cache/")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("List repo hub-cache/: %v", err)
	}
	if len(objs) != 0 {
		t.Fatalf("BYOBS repo store received hub cache objects: %+v", objs)
	}
	if puts := f.repo.putKeysMatching("hub-cache/"); len(puts) != 0 {
		t.Fatalf("BYOBS repo store received hub cache writes: %v", puts)
	}
}

func TestCompareStoreCacheCorruptAndOversizedEntriesFailGracefully(t *testing.T) {
	f := newCompareCacheFixture(t, "managed")
	ctx := context.Background()
	key, ok := compareStoreCacheKey(f.rp.ID, f.baseSnap, f.headSnap)
	if !ok {
		t.Fatal("compareStoreCacheKey failed")
	}
	oversizedDecompressed := func() []byte {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			t.Fatalf("zstd.NewWriter: %v", err)
		}
		defer enc.Close()
		return enc.EncodeAll(bytes.Repeat([]byte(" "), maxCompareStoreDecompressedBytes+1), nil)
	}
	cases := []struct {
		name string
		data []byte
	}{
		{name: "corrupt", data: []byte("not a zstd frame")},
		{name: "oversized-compressed", data: bytes.Repeat([]byte("A"), maxCompareStoreCacheBytes+1)},
		{name: "oversized-decompressed", data: oversizedDecompressed()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := f.managed.base.Delete(ctx, key); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, err := f.managed.base.PutIfAbsent(ctx, key, bytes.NewReader(tc.data)); err != nil {
				t.Fatalf("PutIfAbsent: %v", err)
			}
			f.srv.compareCache.Clear()
			f.srv.metaCache.Delete(f.rp.ID)
			res, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", "")
			if err != nil {
				t.Fatalf("computeCompareCached after %s cache object: %v", tc.name, err)
			}
			if len(res.Files) != 2 || res.TotalChanged != 2 {
				t.Fatalf("recomputed result after %s = files:%d total:%d, want files:2 total:2", tc.name, len(res.Files), res.TotalChanged)
			}
		})
	}
	// Sanity: JSON decoding of a valid envelope remains strict.
	if _, err := decodeCompareStoreCacheEnvelope([]byte("garbage")); err == nil {
		t.Fatal("decodeCompareStoreCacheEnvelope accepted invalid payload")
	}
	var env compareStoreCacheEnvelope
	_ = json.Unmarshal([]byte(`{"version":"v1","result":null}`), &env)
	if env.Result != nil {
		t.Fatal("expected nil result from empty JSON result")
	}
}

func findCompareCommit(commits []BrowseCommit, hash string) *BrowseCommit {
	for i := range commits {
		if commits[i].Hash == hash {
			return &commits[i]
		}
	}
	return nil
}

func TestCompareStoreCacheSignersDigestInvalidatesCachedEntry(t *testing.T) {
	f := newCompareCacheFixture(t, "managed")
	ctx := context.Background()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh.NewSignerFromKey: %v", err)
	}

	headSnap, err := manifest.ReadSnapshot(ctx, f.repo, f.headSnap)
	if err != nil {
		t.Fatalf("ReadSnapshot(head): %v", err)
	}
	payload, err := headSnap.SigningPayload()
	if err != nil {
		t.Fatalf("SigningPayload: %v", err)
	}
	sig, err := furlcrypto.SignPayloadWithSigner(payload, signer)
	if err != nil {
		t.Fatalf("SignPayloadWithSigner: %v", err)
	}
	signedSnap := *headSnap
	signedSnap.Signature = sig
	signedHead, err := manifest.WriteSnapshot(ctx, f.repo, signedSnap)
	if err != nil {
		t.Fatalf("WriteSnapshot(signed): %v", err)
	}
	_, featETag, err := manifest.ReadRef(ctx, f.repo, "feat")
	if err != nil {
		t.Fatalf("ReadRef(feat): %v", err)
	}
	if _, err := manifest.WriteRef(ctx, f.repo, "feat", manifest.Ref{Snapshot: signedHead, UpdatedAt: time.Now().UTC()}, featETag); err != nil {
		t.Fatalf("WriteRef(feat): %v", err)
	}

	// 1. Before any signing key is registered the commit is valid-but-untrusted.
	first, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(first): %v", err)
	}
	firstHead := findCompareCommit(first.Commits, signedHead)
	if firstHead == nil {
		t.Fatalf("signed head %s missing from first compare commits: %+v", signedHead, first.Commits)
	}
	if firstHead.Signed || !firstHead.SignedUnverified {
		t.Fatalf("first head badge Signed=%v SignedUnverified=%v, want false/true", firstHead.Signed, firstHead.SignedUnverified)
	}
	key, ok := compareStoreCacheKey(f.rp.ID, f.baseSnap, signedHead)
	if !ok {
		t.Fatal("compareStoreCacheKey failed")
	}

	// 2. Register the owner's SSH key (changing the allowed signer set).
	_, canonical, fp, err := parseSSHPublicKey(pubLine)
	if err != nil {
		t.Fatalf("parseSSHPublicKey: %v", err)
	}
	if _, err := f.pg.CreateUserSSHKey(ctx, db.UserSSHKey{
		UserID:      f.rp.OwnerID,
		Title:       "owner signing key",
		PublicKey:   canonical,
		Fingerprint: fp,
	}); err != nil {
		t.Fatalf("CreateUserSSHKey: %v", err)
	}

	// Simulate a cold process: the persistent cache entry has a stale signer
	// digest and must be discarded and refreshed with the trusted badge.
	f.srv.compareCache.Clear()
	f.srv.metaCache.Delete(f.rp.ID)
	f.repo.resetCounts()
	f.managed.resetCounts()

	second, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(second): %v", err)
	}
	secondHead := findCompareCommit(second.Commits, signedHead)
	if secondHead == nil {
		t.Fatalf("signed head %s missing from second compare commits: %+v", signedHead, second.Commits)
	}
	if !secondHead.Signed || secondHead.SignedUnverified {
		t.Fatalf("second head badge Signed=%v SignedUnverified=%v, want true/false", secondHead.Signed, secondHead.SignedUnverified)
	}
	if f.managed.getCount(key) == 0 {
		t.Fatalf("expected a persistent cache read at %q", key)
	}
	recomputed := false
	for _, k := range f.repo.getKeys() {
		if strings.HasPrefix(k, "snapshots/") {
			recomputed = true
			break
		}
	}
	if !recomputed {
		t.Fatal("stale signer-digest cache entry was served instead of recomputing")
	}

	// 3. The refreshed entry is served on the next cold start with the new digest.
	rc, _, err := f.managed.base.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get refreshed cache: %v", err)
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll refreshed cache: %v", err)
	}
	newEnv, err := decodeCompareStoreCacheEnvelope(raw)
	if err != nil {
		t.Fatalf("decode refreshed cache: %v", err)
	}
	if want := compareStoreSignersDigest(ctx, f.pg, f.rp); newEnv.SignersDigest != want {
		t.Fatalf("refreshed SignersDigest = %q, want %q", newEnv.SignersDigest, want)
	}

	f.srv.compareCache.Clear()
	f.srv.metaCache.Delete(f.rp.ID)
	f.repo.resetCounts()
	f.managed.resetCounts()
	third, err := f.srv.computeCompareCached(ctx, f.repo, f.rp, "main", "feat", "", "")
	if err != nil {
		t.Fatalf("computeCompareCached(third): %v", err)
	}
	if f.managed.getCount(key) != 1 {
		t.Fatalf("refreshed persistent cache reads = %d, want 1", f.managed.getCount(key))
	}
	for _, k := range f.repo.getKeys() {
		if strings.HasPrefix(k, "snapshots/") || strings.HasPrefix(k, "manifests/") {
			t.Fatalf("refreshed persistent hit unexpectedly read repository object %q", k)
		}
	}
	thirdHead := findCompareCommit(third.Commits, signedHead)
	if thirdHead == nil || !thirdHead.Signed || thirdHead.SignedUnverified {
		t.Fatalf("third head badge wrong: %+v", thirdHead)
	}
}

func TestCompareStoreCacheOversizedEnvelopeSkippedBeforeCompression(t *testing.T) {
	f := newCompareCacheFixture(t, "managed")
	ctx := context.Background()

	res := &CompareResult{
		BaseRef:      "main",
		HeadRef:      "feat",
		BaseSnapshot: f.baseSnap,
		HeadSnapshot: f.headSnap,
		MergeStatus:  "clean-3way",
		TotalChanged: 1,
		Files: []WebDiffFile{{
			Path:     "big.txt",
			Sections: []WebDiffSection{{Kind: "text", Title: "big.txt", Body: strings.Repeat("A", maxCompareStoreDecompressedBytes+1)}},
		}},
	}
	env := compareStoreCacheEnvelope{
		Version:       compareStoreCacheVersion,
		RepoID:        f.rp.ID,
		OwnerHandle:   f.rp.OwnerHandle,
		RepoName:      f.rp.Name,
		BaseSnapshot:  f.baseSnap,
		HeadSnapshot:  f.headSnap,
		SignersDigest: compareStoreSignersDigest(ctx, f.pg, f.rp),
		Result:        res,
	}
	if _, err := encodeCompareStoreCacheEnvelope(env); !errors.Is(err, errCompareCacheTooLarge) {
		t.Fatalf("encodeCompareStoreCacheEnvelope oversized err = %v, want errCompareCacheTooLarge", err)
	}

	key, ok := compareStoreCacheKey(f.rp.ID, f.baseSnap, f.headSnap)
	if !ok {
		t.Fatal("compareStoreCacheKey failed")
	}
	f.srv.compareCache.Clear()
	f.srv.metaCache.Delete(f.rp.ID)
	f.managed.resetCounts()

	f.srv.putCompareStoreCache(ctx, f.rp, f.baseSnap, f.headSnap, res)

	if puts := f.managed.putKeysMatching(compareStoreCacheKeyPrefix); len(puts) != 0 {
		t.Fatalf("oversized compare cache envelope was written to store: %v", puts)
	}
	if rc, _, err := f.managed.base.Get(ctx, key); err == nil {
		_ = rc.Close()
		t.Fatalf("oversized compare cache envelope unexpectedly exists at %q", key)
	}
}

func TestCompareStoreCacheKeyRejectsUnsafeTokens(t *testing.T) {
	bad := []string{"", ".", "..", "../escape", "a/b", "a\\b", "a.b", "a b", strings.Repeat("a", compareStoreCacheMaxTokenLength+1)}
	for _, tok := range bad {
		if key, ok := compareStoreCacheKey(tok, "base", "head"); ok {
			t.Fatalf("compareStoreCacheKey(%q) = %q, want rejected", tok, key)
		}
		if key, ok := compareStoreCacheKey("repo", tok, "head"); ok {
			t.Fatalf("compareStoreCacheKey(base=%q) = %q, want rejected", tok, key)
		}
		if key, ok := compareStoreCacheKey("repo", "base", tok); ok {
			t.Fatalf("compareStoreCacheKey(head=%q) = %q, want rejected", tok, key)
		}
	}
	key, ok := compareStoreCacheKey("rep_ABC-123", "aabbCCdd0011", "eeffGGhh2233")
	if !ok {
		t.Fatal("compareStoreCacheKey rejected valid tokens")
	}
	if !strings.HasPrefix(key, compareStoreCacheKeyPrefix) || !strings.HasSuffix(key, ".json.zst") {
		t.Fatalf("compareStoreCacheKey returned unexpected key %q", key)
	}
}
