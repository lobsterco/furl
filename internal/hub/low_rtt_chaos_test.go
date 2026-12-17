package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/chunk"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

type hubCounters struct {
	mu            sync.Mutex
	gets          map[string]int
	getRanges     map[string]int
	lists         map[string]int
	puts          map[string]int
	inflight      map[string]int
	maxInflight   map[string]int
	snapshotDelay time.Duration
}

func newHubCounters() *hubCounters {
	c := &hubCounters{}
	c.reset()
	return c
}

func (c *hubCounters) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gets = map[string]int{}
	c.getRanges = map[string]int{}
	c.lists = map[string]int{}
	c.puts = map[string]int{}
	c.inflight = map[string]int{}
	c.maxInflight = map[string]int{}
	c.snapshotDelay = 0
}

func (c *hubCounters) setSnapshotDelay(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshotDelay = d
}

func (c *hubCounters) get(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets[prefix]
}

func (c *hubCounters) list(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lists[prefix]
}

func (c *hubCounters) totalPuts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, n := range c.puts {
		total += n
	}
	return total
}

func (c *hubCounters) maxInflightFor(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxInflight[prefix]
}

func hubCountPrefix(key string) string {
	if i := strings.IndexByte(key, '/'); i >= 0 {
		return key[:i+1]
	}
	return key
}

// hubCountingStore counts physical store operations per key prefix and tracks
// peak concurrent GETs. It implements SubStorer so Hub sub-stores stay counted.
type hubCountingStore struct {
	base   store.Store
	counts *hubCounters
}

func newHubCountingStore(base store.Store) *hubCountingStore {
	return &hubCountingStore{base: base, counts: newHubCounters()}
}

func (s *hubCountingStore) Unwrap() store.Store { return s.base }

func (s *hubCountingStore) Sub(prefix string) (store.Store, error) {
	sub, err := store.SubStore(s.base, prefix)
	if err != nil {
		return nil, err
	}
	return &hubCountingStore{base: sub, counts: s.counts}, nil
}

func (s *hubCountingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	p := hubCountPrefix(key)
	s.counts.mu.Lock()
	s.counts.gets[p]++
	s.counts.inflight[p]++
	if s.counts.inflight[p] > s.counts.maxInflight[p] {
		s.counts.maxInflight[p] = s.counts.inflight[p]
	}
	delay := time.Duration(0)
	if p == "snapshots/" {
		delay = s.counts.snapshotDelay
	}
	s.counts.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
	}
	rc, etag, err := s.base.Get(ctx, key)
	s.counts.mu.Lock()
	s.counts.inflight[p]--
	s.counts.mu.Unlock()
	return rc, etag, err
}

func (s *hubCountingStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	p := hubCountPrefix(key)
	s.counts.mu.Lock()
	s.counts.getRanges[p]++
	s.counts.mu.Unlock()
	return s.base.GetRange(ctx, key, off, length)
}

func (s *hubCountingStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	p := hubCountPrefix(key)
	s.counts.mu.Lock()
	s.counts.puts[p]++
	s.counts.mu.Unlock()
	return s.base.PutIfAbsent(ctx, key, r)
}

func (s *hubCountingStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	return s.base.CompareAndSwap(ctx, key, expectedETag, r)
}

func (s *hubCountingStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	s.counts.mu.Lock()
	s.counts.lists[prefix]++
	s.counts.mu.Unlock()
	return s.base.List(ctx, prefix)
}

func (s *hubCountingStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	return s.base.ListAfter(ctx, prefix, startAfter)
}

func (s *hubCountingStore) Delete(ctx context.Context, key string) error {
	return s.base.Delete(ctx, key)
}

type seedRTTRepoOptions struct {
	writeSidecars   bool
	legacySnapshots bool
}

type seededRTTRepo struct {
	rp             *db.Repo
	owner          *db.User
	sub            store.Store
	manifestHash   string
	tipHash        string
	snapHashes     []string
	entries        []manifest.Entry
	targetPath     string
	targetContent  string
	targetChunk    string
	targetLeafHash string
	locByChunk     map[string]chunk.Location
	packs          []chunk.PackInfo
}

func seedRTTRepo(t *testing.T, ctx context.Context, pg *db.Store, managed store.Store, opts seedRTTRepoOptions) *seededRTTRepo {
	t.Helper()
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "owner",
		Email:         "owner@example.com",
		EmailVerified: true,
		PasswordHash:  "pw",
		DisplayName:   "Owner",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID:       owner.ID,
		Name:          "lowrtt",
		Visibility:    "public",
		StorageMode:   "managed",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	sub, err := store.SubStore(managed, rp.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore: %v", err)
	}

	type fileSpec struct{ path, content string }
	specs := []fileSpec{
		{".furl/views/dev.view", "full\n"},
		{"README.md", "# Low RTT\nHello from dir index!\n"},
	}
	for pi := 1; pi <= 42; pi++ {
		for fi := 0; fi < 100; fi++ {
			p := fmt.Sprintf("pkg%02d/file%05d.txt", pi, fi)
			c := fmt.Sprintf("content for %s (pkg=%02d idx=%05d)\n", p, pi, fi)
			specs = append(specs, fileSpec{path: p, content: c})
		}
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].path < specs[j].path })

	pw, err := chunk.NewPackWriter(sub)
	if err != nil {
		t.Fatalf("NewPackWriter: %v", err)
	}
	entries := make([]manifest.Entry, 0, len(specs))
	contentByPath := make(map[string]string, len(specs))
	for i, sp := range specs {
		h := chunk.HashBytes([]byte(sp.content))
		hx := chunk.Hex(h)
		if err := pw.Add(h, []byte(sp.content)); err != nil {
			t.Fatalf("PackWriter.Add(%s): %v", sp.path, err)
		}
		entries = append(entries, manifest.Entry{
			Path:     sp.path,
			Kind:     "file",
			Mode:     0o644,
			Size:     int64(len(sp.content)),
			FileHash: hx,
			Chunks:   []string{hx},
		})
		contentByPath[sp.path] = sp.content
		if (i+1)%1000 == 0 {
			if err := pw.Flush(ctx); err != nil {
				t.Fatalf("PackWriter.Flush: %v", err)
			}
		}
	}
	if err := pw.Flush(ctx); err != nil {
		t.Fatalf("PackWriter.Flush(final): %v", err)
	}
	packs := pw.Packs()
	if len(packs) < 2 {
		t.Fatalf("seed produced %d pack(s), want multi-pack", len(packs))
	}
	locByChunk := make(map[string]chunk.Location)
	indexEntries := make([]chunk.IndexEntry, 0)
	for _, p := range packs {
		for _, e := range p.Entries {
			locByChunk[e.Hash] = chunk.Location{
				PackHash:    p.PackHash,
				Offset:      e.Offset,
				StoredLen:   e.StoredLen,
				RawLen:      e.RawLen,
				Compression: e.Compression,
			}
			indexEntries = append(indexEntries, chunk.IndexEntry{
				ChunkHash:   e.Hash,
				PackHash:    p.PackHash,
				Offset:      e.Offset,
				StoredLen:   e.StoredLen,
				RawLen:      e.RawLen,
				Compression: e.Compression,
			})
		}
	}
	if _, err := chunk.WriteCompactedIndexWithCipher(ctx, sub, indexEntries, nil); err != nil {
		t.Fatalf("WriteCompactedIndexWithCipher: %v", err)
	}

	built, err := manifest.Build(entries)
	if err != nil {
		t.Fatalf("manifest.Build: %v", err)
	}
	if len(built.Leaves) < 2 {
		t.Fatalf("manifest.Build produced %d leaf(ves) for %d entries, want multi-leaf", len(built.Leaves), len(entries))
	}
	manifestHash, err := manifest.PersistAll(ctx, sub, built)
	if err != nil {
		t.Fatalf("manifest.PersistAll: %v", err)
	}

	lookup := func(h string) (chunk.Location, bool) {
		loc, ok := locByChunk[h]
		return loc, ok
	}
	if opts.writeSidecars {
		idx := manifest.BuildDirIndex(manifestHash, entries)
		idx.SetReadmeLeafFromPages(built.Root.Pages)
		if err := manifest.WriteDirIndex(ctx, sub, idx); err != nil {
			t.Fatalf("WriteDirIndex: %v", err)
		}
		for _, leaf := range built.Leaves {
			if locs := manifest.BuildLeafChunkLocs(leaf.Hash, leaf.Manifest.Entries, lookup); locs != nil {
				if err := manifest.WriteLeafChunkLocs(ctx, sub, locs); err != nil {
					t.Fatalf("WriteLeafChunkLocs(%s): %v", leaf.Hash[:8], err)
				}
			}
		}
	}

	const commits = 30
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	snapHashes := make([]string, 0, commits)
	var tipSnap manifest.Snapshot
	for i := 0; i < commits; i++ {
		anc := make([]string, 0)
		for j := i - 1; j >= 0 && len(anc) < manifest.MaxSnapshotAncestors; j-- {
			anc = append(anc, snapHashes[j])
		}
		snap := manifest.Snapshot{
			Version:     1,
			Manifest:    manifestHash,
			CreatedAt:   baseTime.Add(time.Duration(i) * time.Minute),
			Author:      "owner <owner@example.com>",
			AuthorName:  "owner",
			AuthorEmail: "owner@example.com",
			Message:     fmt.Sprintf("commit %02d: low rtt payload", i),
			Meta:        map[string]string{"seq": strconv.Itoa(i)},
		}
		if i > 0 {
			snap.Parents = []string{snapHashes[i-1]}
		}
		if !opts.legacySnapshots && len(anc) > 0 {
			snap.Ancestors = append([]string(nil), anc...)
		}
		h, err := manifest.WriteSnapshot(ctx, sub, snap)
		if err != nil {
			t.Fatalf("WriteSnapshot(%d): %v", i, err)
		}
		if opts.writeSidecars && len(anc) > 0 {
			if err := manifest.WriteAncestors(ctx, sub, &manifest.AncestorList{
				Version:   manifest.AncestorListVersion,
				Snapshot:  h,
				Ancestors: anc,
			}); err != nil {
				t.Fatalf("WriteAncestors(%d): %v", i, err)
			}
		}
		snapHashes = append(snapHashes, h)
		if i == commits-1 {
			tipSnap = snap
		}
	}
	tipHash := snapHashes[len(snapHashes)-1]
	if _, err := manifest.WriteRef(ctx, sub, "main", manifest.RefForSnapshot(tipHash, &tipSnap, baseTime.Add(time.Hour), "owner"), ""); err != nil {
		t.Fatalf("WriteRef(main): %v", err)
	}

	targetPath := "pkg01/file00000.txt"
	targetContent, ok := contentByPath[targetPath]
	if !ok {
		t.Fatalf("target path %q missing from seed", targetPath)
	}
	var targetEntry *manifest.Entry
	for i := range entries {
		if entries[i].Path == targetPath {
			targetEntry = &entries[i]
			break
		}
	}
	if targetEntry == nil || len(targetEntry.Chunks) == 0 {
		t.Fatalf("target entry %q missing chunks", targetPath)
	}
	targetLeaf := ""
	for _, page := range built.Root.Pages {
		if targetPath >= page.FirstPath && targetPath <= page.LastPath {
			targetLeaf = page.Hash
			break
		}
	}
	if targetLeaf == "" {
		t.Fatalf("could not resolve target leaf for %q", targetPath)
	}

	return &seededRTTRepo{
		rp:             rp,
		owner:          owner,
		sub:            sub,
		manifestHash:   manifestHash,
		tipHash:        tipHash,
		snapHashes:     snapHashes,
		entries:        entries,
		targetPath:     targetPath,
		targetContent:  targetContent,
		targetChunk:    targetEntry.Chunks[0],
		targetLeafHash: targetLeaf,
		locByChunk:     locByChunk,
		packs:          packs,
	}
}

type lowRTTHub struct {
	srv    *Server
	pg     *db.Store
	ts     *httptest.Server
	client *http.Client
	counts *hubCounters
	seed   *seededRTTRepo
}

func newLowRTTHub(t *testing.T, opts seedRTTRepoOptions) *lowRTTHub {
	t.Helper()
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobFS, err := store.NewLocalFS(filepath.Join(t.TempDir(), "managed-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	counting := newHubCountingStore(blobFS)
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: counting,
		SecretKey:    []byte("low-rtt-chaos-test-secret-32byte!"),
		InviteOnly:   true,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	seed := seedRTTRepo(t, ctx, pg, blobFS, opts)
	return &lowRTTHub{
		srv:    srv,
		pg:     pg,
		ts:     ts,
		client: ts.Client(),
		counts: counting.counts,
		seed:   seed,
	}
}

func resetHubReadCaches(srv *Server) {
	srv.objCache = newByteLRU(hubObjCacheMaxBytes, hubObjCacheMaxItems)
	srv.metaCache = newRepoMetaLRU(hubMetaCacheMaxItems)
}

func hubGET(client *http.Client, url string) (int, []byte, error) {
	resp, err := client.Get(url)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		return resp.StatusCode, b, rerr
	}
	return resp.StatusCode, b, nil
}

func mustHubGET(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	status, body, err := hubGET(client, url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return status, string(body)
}

func deleteStorePrefix(t *testing.T, ctx context.Context, st store.Store, prefix string) int {
	t.Helper()
	infos, err := st.List(ctx, prefix)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("List(%s): %v", prefix, err)
	}
	for _, info := range infos {
		if derr := st.Delete(ctx, info.Key); derr != nil && !errors.Is(derr, store.ErrNotFound) {
			t.Fatalf("Delete(%s): %v", info.Key, derr)
		}
	}
	return len(infos)
}

func corruptStorePrefix(t *testing.T, ctx context.Context, st store.Store, prefix string) int {
	t.Helper()
	infos, err := st.List(ctx, prefix)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("List(%s): %v", prefix, err)
	}
	for i, info := range infos {
		if derr := st.Delete(ctx, info.Key); derr != nil && !errors.Is(derr, store.ErrNotFound) {
			t.Fatalf("Delete(%s): %v", info.Key, derr)
		}
		payload := []byte("corrupt-not-a-zstd-frame")
		if i%2 == 1 {
			payload = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x01}
		}
		if _, perr := st.PutIfAbsent(ctx, info.Key, bytes.NewReader(payload)); perr != nil {
			t.Fatalf("PutIfAbsent(%s): %v", info.Key, perr)
		}
	}
	return len(infos)
}

func storeHasKey(t *testing.T, ctx context.Context, st store.Store, key string) bool {
	t.Helper()
	rc, _, err := st.Get(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		t.Fatalf("Get(%s): %v", key, err)
	}
	_ = rc.Close()
	return true
}

func TestHubColdZeroCacheRTTBudgets(t *testing.T) {
	env := newLowRTTHub(t, seedRTTRepoOptions{writeSidecars: true, legacySnapshots: false})
	baseURL := env.ts.URL + "/owner/lowrtt"
	client := env.client

	// 1. Cold repo root uses dirs/ only: 0 manifests/ GETs.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, body := mustHubGET(t, client, baseURL)
	if status != http.StatusOK {
		t.Fatalf("GET root = %d, want 200", status)
	}
	if !strings.Contains(body, "Hello from dir index!") {
		t.Fatalf("root page missing README preview from dir index")
	}
	if got := env.counts.get("manifests/"); got != 0 {
		t.Fatalf("cold root made %d manifests/ GETs, want 0 (dirs/ hit)", got)
	}
	if got := env.counts.get("dirs/"); got != 1 {
		t.Fatalf("cold root made %d dirs/ GETs, want 1", got)
	}
	if got := env.counts.list("indexes/"); got != 0 {
		t.Fatalf("cold root made %d List(indexes/) calls, want 0 (README uses locs/ via ReadmeLeafHash)", got)
	}
	if got := env.counts.get("indexes/"); got != 0 {
		t.Fatalf("cold root made %d indexes/ GETs, want 0 (README uses locs/ via ReadmeLeafHash)", got)
	}

	// 2. Cold subfolder browse uses dirs/ only: 0 manifests/ GETs.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, body = mustHubGET(t, client, baseURL+"/tree/main/pkg01")
	if status != http.StatusOK {
		t.Fatalf("GET /tree/main/pkg01 = %d, want 200", status)
	}
	if !strings.Contains(body, "file00000.txt") {
		t.Fatalf("folder page missing file00000.txt from dir index")
	}
	if got := env.counts.get("manifests/"); got != 0 {
		t.Fatalf("cold /tree made %d manifests/ GETs, want 0 (dirs/ hit)", got)
	}
	if got := env.counts.get("dirs/"); got != 1 {
		t.Fatalf("cold /tree made %d dirs/ GETs, want 1", got)
	}

	// 3. Cold blob page uses locs/: 0 List("indexes/") and 0 indexes/ GETs.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, body = mustHubGET(t, client, baseURL+"/blob/main/"+env.seed.targetPath)
	if status != http.StatusOK {
		t.Fatalf("GET /blob = %d, want 200", status)
	}
	if !strings.Contains(body, "content for pkg01/file00000.txt") {
		t.Fatalf("blob page missing exact file content")
	}
	if got := env.counts.get("indexes/"); got != 0 {
		t.Fatalf("cold /blob made %d indexes/ GETs, want 0 (locs/ hit)", got)
	}
	if got := env.counts.list("indexes/"); got != 0 {
		t.Fatalf("cold /blob made %d List(indexes/) calls, want 0 (locs/ hit)", got)
	}
	if got := env.counts.get("locs/"); got != 1 {
		t.Fatalf("cold /blob made %d locs/ GETs, want 1", got)
	}

	// 4. Cold raw download uses locs/: 0 indexes/ List/GETs and exact bytes.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, body = mustHubGET(t, client, baseURL+"/raw/main/"+env.seed.targetPath)
	if status != http.StatusOK {
		t.Fatalf("GET /raw = %d, want 200", status)
	}
	if body != env.seed.targetContent {
		t.Fatalf("raw content = %q, want %q", body, env.seed.targetContent)
	}
	if got := env.counts.get("indexes/"); got != 0 {
		t.Fatalf("cold /raw made %d indexes/ GETs, want 0 (locs/ hit)", got)
	}
	if got := env.counts.list("indexes/"); got != 0 {
		t.Fatalf("cold /raw made %d List(indexes/) calls, want 0 (locs/ hit)", got)
	}

	// 5. Cold commits page loads all 30 commits with parallel ancestor fetches.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	env.counts.setSnapshotDelay(3 * time.Millisecond)
	status, body = mustHubGET(t, client, baseURL+"/commits/main")
	env.counts.setSnapshotDelay(0)
	if status != http.StatusOK {
		t.Fatalf("GET /commits/main = %d, want 200", status)
	}
	for _, want := range []string{"commit 29:", "commit 15:", "commit 00:"} {
		if !strings.Contains(body, want) {
			t.Fatalf("commits page missing %q", want)
		}
	}
	if got := env.counts.get("snapshots/"); got != 30 {
		t.Fatalf("cold /commits made %d snapshots/ GETs, want 30", got)
	}
	if got := env.counts.maxInflightFor("snapshots/"); got < 2 {
		t.Fatalf("cold /commits max in-flight snapshots/ GETs = %d, want >= 2 (parallel fetch)", got)
	}
}

func TestHubSelfHealingBackfillOnLegacyRepo(t *testing.T) {
	env := newLowRTTHub(t, seedRTTRepoOptions{writeSidecars: true, legacySnapshots: true})
	ctx := context.Background()
	baseURL := env.ts.URL + "/owner/lowrtt"
	client := env.client

	if n := deleteStorePrefix(t, ctx, env.seed.sub, "dirs/"); n == 0 {
		t.Fatal("expected seeded dirs/ sidecars to delete")
	}
	if n := deleteStorePrefix(t, ctx, env.seed.sub, "locs/"); n == 0 {
		t.Fatal("expected seeded locs/ sidecars to delete")
	}
	if n := deleteStorePrefix(t, ctx, env.seed.sub, "ancestors/"); n == 0 {
		t.Fatal("expected seeded ancestors/ sidecars to delete")
	}

	// All legacy endpoints fall back cleanly with 200 OK.
	for _, suffix := range []string{"", "/tree/main/pkg01", "/blob/main/" + env.seed.targetPath, "/commits/main"} {
		resetHubReadCaches(env.srv)
		status, body := mustHubGET(t, client, baseURL+suffix)
		if status != http.StatusOK {
			t.Fatalf("legacy GET %s = %d, want 200", suffix, status)
		}
		if strings.HasPrefix(suffix, "/blob/") && !strings.Contains(body, "content for pkg01/file00000.txt") {
			t.Fatalf("legacy /blob response missing file content")
		}
	}

	env.srv.WaitBackfills()

	if !storeHasKey(t, ctx, env.seed.sub, manifest.DirIndexKey(env.seed.manifestHash)) {
		t.Fatal("dirs/ sidecar was not self-healed")
	}
	if !storeHasKey(t, ctx, env.seed.sub, manifest.ChunkLocsKey(env.seed.targetLeafHash)) {
		t.Fatal("locs/ sidecar for target leaf was not self-healed")
	}
	if !storeHasKey(t, ctx, env.seed.sub, manifest.AncestorsKey(env.seed.tipHash)) {
		t.Fatal("ancestors/ sidecar for tip was not self-healed")
	}

	// Second hit to /tree uses the healed dirs/ sidecar: 0 manifests/ GETs.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, _ := mustHubGET(t, client, baseURL+"/tree/main/pkg01")
	if status != http.StatusOK {
		t.Fatalf("second /tree = %d, want 200", status)
	}
	if got := env.counts.get("manifests/"); got != 0 {
		t.Fatalf("second /tree made %d manifests/ GETs, want 0", got)
	}

	// Second hit to /blob uses the healed locs/ sidecar: 0 indexes/ List/GETs.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, body := mustHubGET(t, client, baseURL+"/blob/main/"+env.seed.targetPath)
	if status != http.StatusOK {
		t.Fatalf("second /blob = %d, want 200", status)
	}
	if !strings.Contains(body, "content for pkg01/file00000.txt") {
		t.Fatalf("second /blob response missing file content")
	}
	if got := env.counts.get("indexes/"); got != 0 {
		t.Fatalf("second /blob made %d indexes/ GETs, want 0", got)
	}
	if got := env.counts.list("indexes/"); got != 0 {
		t.Fatalf("second /blob made %d List(indexes/) calls, want 0", got)
	}

	// Second hit to /commits uses the healed ancestors/ sidecar with parallel fetches.
	resetHubReadCaches(env.srv)
	env.counts.reset()
	env.counts.setSnapshotDelay(3 * time.Millisecond)
	status, body = mustHubGET(t, client, baseURL+"/commits/main")
	env.counts.setSnapshotDelay(0)
	if status != http.StatusOK {
		t.Fatalf("second /commits = %d, want 200", status)
	}
	if !strings.Contains(body, "commit 00:") {
		t.Fatalf("second /commits missing oldest commit")
	}
	if got := env.counts.get("ancestors/"); got == 0 {
		t.Fatalf("second /commits did not read healed ancestors/ sidecar")
	}
	if got := env.counts.get("snapshots/"); got != 30 {
		t.Fatalf("second /commits made %d snapshots/ GETs, want 30", got)
	}
	if got := env.counts.maxInflightFor("snapshots/"); got < 2 {
		t.Fatalf("second /commits max in-flight snapshots/ GETs = %d, want >= 2", got)
	}
}

func TestHubCorruptSidecarsAndDeletedPackRecovery(t *testing.T) {
	env := newLowRTTHub(t, seedRTTRepoOptions{writeSidecars: true, legacySnapshots: true})
	ctx := context.Background()
	baseURL := env.ts.URL + "/owner/lowrtt"
	client := env.client

	for _, prefix := range []string{"dirs/", "locs/", "ancestors/"} {
		if n := corruptStorePrefix(t, ctx, env.seed.sub, prefix); n == 0 {
			t.Fatalf("expected seeded %s objects to corrupt", prefix)
		}
	}

	for _, suffix := range []string{"", "/blob/main/" + env.seed.targetPath, "/raw/main/" + env.seed.targetPath, "/commits/main"} {
		resetHubReadCaches(env.srv)
		status, body := mustHubGET(t, client, baseURL+suffix)
		if status != http.StatusOK {
			t.Fatalf("corrupt-sidecar GET %s = %d, want 200", suffix, status)
		}
		if strings.HasPrefix(suffix, "/raw/") && body != env.seed.targetContent {
			t.Fatalf("corrupt-sidecar /raw content = %q, want %q", body, env.seed.targetContent)
		}
	}
	env.srv.WaitBackfills()

	// Deleted-pack recovery: restore a valid locs/ sidecar pointing at an old
	// pack, move the chunk to a newer pack + indexes/, then delete the old pack.
	targetLoc, ok := env.seed.locByChunk[env.seed.targetChunk]
	if !ok {
		t.Fatalf("missing seed location for target chunk %s", env.seed.targetChunk)
	}
	oldPack := targetLoc.PackHash
	leafM, err := manifest.Load(ctx, env.seed.sub, env.seed.targetLeafHash)
	if err != nil {
		t.Fatalf("manifest.Load(target leaf): %v", err)
	}
	restored := manifest.BuildLeafChunkLocs(env.seed.targetLeafHash, leafM.Entries, func(h string) (chunk.Location, bool) {
		loc, found := env.seed.locByChunk[h]
		return loc, found
	})
	if restored == nil {
		t.Fatal("BuildLeafChunkLocs returned nil for target leaf")
	}
	if err := env.seed.sub.Delete(ctx, manifest.ChunkLocsKey(env.seed.targetLeafHash)); err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Delete(locs sidecar): %v", err)
	}
	if err := manifest.WriteLeafChunkLocs(ctx, env.seed.sub, restored); err != nil {
		t.Fatalf("WriteLeafChunkLocs(restored): %v", err)
	}

	hashArr, err := chunk.ParseHex(env.seed.targetChunk)
	if err != nil {
		t.Fatalf("ParseHex(target chunk): %v", err)
	}
	rewriter, err := chunk.NewPackWriter(env.seed.sub)
	if err != nil {
		t.Fatalf("NewPackWriter(rewriter): %v", err)
	}
	if err := rewriter.Add(hashArr, []byte(env.seed.targetContent)); err != nil {
		t.Fatalf("rewriter.Add: %v", err)
	}
	if err := rewriter.Flush(ctx); err != nil {
		t.Fatalf("rewriter.Flush: %v", err)
	}
	newPacks := rewriter.Packs()
	if len(newPacks) != 1 {
		t.Fatalf("replacement pack count = %d, want 1", len(newPacks))
	}
	newPack := newPacks[0]
	if newPack.PackHash == oldPack {
		t.Fatalf("replacement pack hash unexpectedly equals old pack")
	}
	newEntry := newPack.Entries[0]

	deleteStorePrefix(t, ctx, env.seed.sub, "indexes/")
	if _, err := chunk.WriteCompactedIndexWithCipher(ctx, env.seed.sub, []chunk.IndexEntry{{
		ChunkHash:   newEntry.Hash,
		PackHash:    newPack.PackHash,
		Offset:      newEntry.Offset,
		StoredLen:   newEntry.StoredLen,
		RawLen:      newEntry.RawLen,
		Compression: newEntry.Compression,
	}}, nil); err != nil {
		t.Fatalf("WriteCompactedIndexWithCipher(replacement): %v", err)
	}
	if err := env.seed.sub.Delete(ctx, "packs/"+oldPack+".pack"); err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Delete(old pack): %v", err)
	}

	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, body := mustHubGET(t, client, baseURL+"/blob/main/"+env.seed.targetPath)
	if status != http.StatusOK {
		t.Fatalf("deleted-pack /blob = %d, want 200", status)
	}
	if !strings.Contains(body, "content for pkg01/file00000.txt") {
		t.Fatalf("deleted-pack /blob missing file content")
	}

	resetHubReadCaches(env.srv)
	env.counts.reset()
	status, body = mustHubGET(t, client, baseURL+"/raw/main/"+env.seed.targetPath)
	if status != http.StatusOK {
		t.Fatalf("deleted-pack /raw = %d, want 200", status)
	}
	if body != env.seed.targetContent {
		t.Fatalf("deleted-pack /raw content = %q, want %q", body, env.seed.targetContent)
	}
	if got := env.counts.get("indexes/"); got == 0 {
		t.Fatalf("deleted-pack /raw did not fall back through indexes/")
	}
	env.srv.WaitBackfills()
}

func TestHubConcurrentBackfillRaceAndBYOBSReadOnly(t *testing.T) {
	env := newLowRTTHub(t, seedRTTRepoOptions{writeSidecars: true, legacySnapshots: true})
	ctx := context.Background()
	baseURL := env.ts.URL + "/owner/lowrtt"
	for _, prefix := range []string{"dirs/", "locs/", "ancestors/"} {
		deleteStorePrefix(t, ctx, env.seed.sub, prefix)
	}
	resetHubReadCaches(env.srv)
	env.counts.reset()

	var wg sync.WaitGroup
	errCh := make(chan error, 128)
	targetURL := baseURL + "/raw/main/" + env.seed.targetPath
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var urls []string
			switch i % 4 {
			case 0:
				urls = []string{baseURL}
			case 1:
				urls = []string{baseURL + "/tree/main/pkg01"}
			case 2:
				urls = []string{baseURL + "/blob/main/" + env.seed.targetPath, targetURL}
			case 3:
				urls = []string{baseURL + "/commits/main"}
			}
			for _, url := range urls {
				status, body, err := hubGET(env.client, url)
				if err != nil {
					errCh <- fmt.Errorf("GET %s: %w", url, err)
					continue
				}
				if status != http.StatusOK {
					errCh <- fmt.Errorf("GET %s = %d, want 200", url, status)
					continue
				}
				if url == targetURL && string(body) != env.seed.targetContent {
					errCh <- fmt.Errorf("GET %s content mismatch", url)
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	env.srv.WaitBackfills()

	// BYOBS repositories are strictly read-only: missing sidecars fall back in
	// memory and must trigger 0 PutIfAbsent attempts.
	for _, prefix := range []string{"dirs/", "locs/", "ancestors/"} {
		deleteStorePrefix(t, ctx, env.seed.sub, prefix)
	}
	byobsCounted := newHubCountingStore(env.seed.sub)
	byobsRP := &db.Repo{ID: "rep_byobs_readonly", StorageMode: "byobs", DefaultBranch: "main"}
	meta, err := env.srv.getRepoMeta(ctx, byobsCounted, byobsRP)
	if err != nil {
		t.Fatalf("getRepoMeta(byobs): %v", err)
	}
	if _, err := env.srv.browseRepoTree(ctx, byobsCounted, byobsRP, "main", "pkg01", nil); err != nil {
		t.Fatalf("browseRepoTree(byobs): %v", err)
	}
	entry, _, manifestHash, leafHash, err := env.srv.findEntryAtRef(ctx, byobsCounted, byobsRP, meta, "main", env.seed.targetPath)
	if err != nil {
		t.Fatalf("findEntryAtRef(byobs): %v", err)
	}
	locKey := leafHash
	if locKey == "" {
		locKey = manifestHash
	}
	data, err := env.srv.readEntryBytesWithLocs(ctx, byobsCounted, byobsRP, locKey, *entry, 0)
	if err != nil {
		t.Fatalf("readEntryBytesWithLocs(byobs): %v", err)
	}
	if string(data) != env.seed.targetContent {
		t.Fatalf("byobs read content = %q, want %q", string(data), env.seed.targetContent)
	}
	if _, _, err := readRepoLog(ctx, env.srv, byobsCounted, nil, byobsRP, env.seed.tipHash, 10, nil); err != nil {
		t.Fatalf("readRepoLog(byobs): %v", err)
	}
	env.srv.WaitBackfills()
	if got := byobsCounted.counts.totalPuts(); got != 0 {
		t.Fatalf("BYOBS repo received %d PutIfAbsent call(s), want 0 (strictly read-only)", got)
	}
}

func TestHubPutRefRejectsMismatchedManifest(t *testing.T) {
	env := newLowRTTHub(t, seedRTTRepoOptions{writeSidecars: true})
	ctx := context.Background()

	plain, prefix, hash := NewAPIToken()
	if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      env.seed.owner.ID,
		Name:        "put-ref-chaos",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}

	refURL := env.ts.URL + "/api/v1/repos/owner/lowrtt/refs/branches/main"
	getRef := func() (string, string, manifest.Ref) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, refURL, nil)
		if err != nil {
			t.Fatalf("NewRequest GET ref: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+plain)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("GET ref: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			t.Fatalf("read GET ref body: %v", rerr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET ref = %d (%s), want 200", resp.StatusCode, body)
		}
		var ref manifest.Ref
		if err := json.Unmarshal(body, &ref); err != nil {
			t.Fatalf("decode ref: %v", err)
		}
		return resp.Header.Get("ETag"), string(body), ref
	}

	etag, beforeBody, beforeRef := getRef()
	if beforeRef.Snapshot != env.seed.tipHash {
		t.Fatalf("initial branch snapshot = %s, want %s", beforeRef.Snapshot, env.seed.tipHash)
	}

	badBody := fmt.Sprintf(`{"snapshot":%q,"manifest":%q}`, env.seed.tipHash, strings.Repeat("a", 64))
	putReq, err := http.NewRequest(http.MethodPut, refURL, strings.NewReader(badBody))
	if err != nil {
		t.Fatalf("NewRequest PUT ref: %v", err)
	}
	putReq.Header.Set("Authorization", "Bearer "+plain)
	putReq.Header.Set("Content-Type", "application/json")
	if etag != "" {
		putReq.Header.Set("If-Match", etag)
	}
	putResp, err := env.client.Do(putReq)
	if err != nil {
		t.Fatalf("PUT ref: %v", err)
	}
	putRespBody, _ := io.ReadAll(putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT mismatched-manifest ref = %d (%s), want 400", putResp.StatusCode, putRespBody)
	}
	if !strings.Contains(string(putRespBody), "ref manifest does not match snapshot manifest") {
		t.Fatalf("PUT mismatched-manifest error = %q, want manifest mismatch message", putRespBody)
	}

	afterETag, afterBody, afterRef := getRef()
	if afterRef.Snapshot != env.seed.tipHash {
		t.Fatalf("branch snapshot changed to %s after rejected PUT, want %s", afterRef.Snapshot, env.seed.tipHash)
	}
	if afterBody != beforeBody {
		t.Fatalf("branch ref body changed after rejected PUT:\nbefore=%s\nafter=%s", beforeBody, afterBody)
	}
	if afterETag != etag {
		t.Fatalf("branch ref ETag changed from %q to %q after rejected PUT", etag, afterETag)
	}
}

func TestHubAncestorsSidecarTamperingAndMissingHashFallback(t *testing.T) {
	env := newLowRTTHub(t, seedRTTRepoOptions{writeSidecars: true, legacySnapshots: true})
	ctx := context.Background()
	baseURL := env.ts.URL + "/owner/lowrtt"
	tip := env.seed.tipHash

	unrelated, err := manifest.WriteSnapshot(ctx, env.seed.sub, manifest.Snapshot{
		Version:   1,
		Manifest:  env.seed.manifestHash,
		CreatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		Author:    "Mallory <mallory@example.com>",
		Message:   "INJECTED unrelated commit",
	})
	if err != nil {
		t.Fatalf("WriteSnapshot(unrelated): %v", err)
	}

	writeSidecar := func(ancestors []string) {
		t.Helper()
		if derr := env.seed.sub.Delete(ctx, manifest.AncestorsKey(tip)); derr != nil && !errors.Is(derr, store.ErrNotFound) {
			t.Fatalf("Delete(ancestors sidecar): %v", derr)
		}
		if werr := manifest.WriteAncestors(ctx, env.seed.sub, &manifest.AncestorList{
			Version:   manifest.AncestorListVersion,
			Snapshot:  tip,
			Ancestors: ancestors,
		}); werr != nil {
			t.Fatalf("WriteAncestors: %v", werr)
		}
	}

	assertTrueChain := func(label string) {
		t.Helper()
		resetHubReadCaches(env.srv)
		status, body := mustHubGET(t, env.client, baseURL+"/commits/main")
		if status != http.StatusOK {
			t.Fatalf("%s: GET /commits/main = %d, want 200", label, status)
		}
		if strings.Contains(body, "INJECTED unrelated commit") {
			t.Fatalf("%s: commits page included injected unrelated commit", label)
		}
		prevPos := -1
		for i := len(env.seed.snapHashes) - 1; i >= 0; i-- {
			msg := fmt.Sprintf("commit %02d: low rtt payload", i)
			pos := strings.Index(body, msg)
			if pos < 0 {
				t.Fatalf("%s: commits page missing %q", label, msg)
			}
			if pos <= prevPos {
				t.Fatalf("%s: commits page out of true first-parent order at %q", label, msg)
			}
			prevPos = pos
		}
	}

	// (a) A valid-JSON sidecar pointing to unrelated valid commits breaks the
	// first-parent chain and must be rejected by chain verification.
	writeSidecar([]string{unrelated, env.seed.snapHashes[5], env.seed.snapHashes[6]})
	assertTrueChain("tampered sidecar")

	// (b) A sidecar containing a missing snapshot hash must tolerate the fetch
	// failure and fall back to the sequential true chain.
	writeSidecar([]string{strings.Repeat("d", 64), env.seed.snapHashes[28]})
	assertTrueChain("missing-hash sidecar")
}

func TestHubSignBatchAllowsSidecarPrefixes(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobFS, err := store.NewLocalFS(filepath.Join(t.TempDir(), "signbatch-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: blobFS,
		SecretKey:    []byte("sign-batch-sidecar-test-32byte!"),
		InviteOnly:   true,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "owner",
		Email:         "owner@example.com",
		EmailVerified: true,
		PasswordHash:  "pw",
		DisplayName:   "Owner",
		IsAdmin:       true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	plain, prefix, hash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      owner.ID,
		Name:        "sidecar-test",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	if _, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID:       owner.ID,
		Name:          "sidecars",
		Visibility:    "private",
		StorageMode:   "managed",
		DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}

	keys := []string{
		"dirs/1111111111111111111111111111111111111111111111111111111111111111.zst",
		"locs/2222222222222222222222222222222222222222222222222222222222222222.zst",
		"ancestors/3333333333333333333333333333333333333333333333333333333333333333.zst",
	}
	bodyBytes, err := json.Marshal(map[string]any{"op": "put", "keys": keys})
	if err != nil {
		t.Fatalf("marshal sign-batch: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos/owner/sidecars/objects/sign-batch", bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("NewRequest sign-batch: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+plain)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST sign-batch: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sign-batch sidecar keys = %d (%s), want 200", resp.StatusCode, respBody)
	}
	var out struct {
		URLs map[string]struct {
			URL     string            `json:"url"`
			Method  string            `json:"method"`
			Headers map[string]string `json:"headers"`
		} `json:"urls"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		t.Fatalf("decode sign-batch response: %v", err)
	}
	for _, key := range keys {
		pr, ok := out.URLs[key]
		if !ok {
			t.Fatalf("sign-batch response missing URL for %s: %+v", key, out.URLs)
		}
		if pr.Method != http.MethodPut || pr.Headers["If-None-Match"] != "*" {
			t.Fatalf("sign-batch URL for %s = %+v, want PUT If-None-Match *", key, pr)
		}
	}

	for _, key := range keys {
		b, _ := json.Marshal(map[string]string{"key": key})
		putReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos/owner/sidecars/objects/sign-put", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("NewRequest sign-put %s: %v", key, err)
		}
		putReq.Header.Set("Authorization", "Bearer "+plain)
		putReq.Header.Set("Content-Type", "application/json")
		putResp, err := ts.Client().Do(putReq)
		if err != nil {
			t.Fatalf("POST sign-put %s: %v", key, err)
		}
		putBody, _ := io.ReadAll(putResp.Body)
		_ = putResp.Body.Close()
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("sign-put %s = %d (%s), want 200", key, putResp.StatusCode, putBody)
		}
	}
}
