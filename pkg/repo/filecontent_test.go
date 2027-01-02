package repo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

// filePutCountingStore counts PutIfAbsent calls for file-content record keys
// while delegating everything else to the underlying store. It lets tests
// assert unchanged content is neither re-encoded nor rewritten on commits.
type filePutCountingStore struct {
	store.Store
	mu   sync.Mutex
	keys []string
}

func (s *filePutCountingStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if strings.HasPrefix(key, manifest.FileContentKeyPrefix) {
		s.mu.Lock()
		s.keys = append(s.keys, key)
		s.mu.Unlock()
	}
	return s.Store.PutIfAbsent(ctx, key, r)
}

func (s *filePutCountingStore) reset() {
	s.mu.Lock()
	s.keys = nil
	s.mu.Unlock()
}

func (s *filePutCountingStore) written() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.keys...)
}

func headEntriesByPath(t *testing.T, r *Repo) map[string]manifest.Entry {
	t.Helper()
	ctx := context.Background()
	commit, err := r.HeadCommit(ctx)
	if err != nil {
		t.Fatalf("head commit: %v", err)
	}
	m, err := manifest.LoadSealed(ctx, r.Content, commit.Manifest, r.Cipher)
	if err != nil {
		t.Fatalf("load head manifest: %v", err)
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		t.Fatalf("head entries: %v", err)
	}
	out := make(map[string]manifest.Entry, len(entries))
	for _, e := range entries {
		out[e.Path] = e
	}
	return out
}

func TestCommitWritesFileContentRecordsAndSkipsUnchanged(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	counter := &filePutCountingStore{Store: r.Content.local}
	r.Content.local = counter

	writeFile(t, dir, "a.txt", []byte("alpha content\n"))
	writeFile(t, dir, "b.txt", []byte("beta content\n"))
	mustCommit(t, r, "first")

	entries := headEntriesByPath(t, r)
	hashA := entries["a.txt"].FileHash
	hashB1 := entries["b.txt"].FileHash
	if got := counter.written(); len(got) != 2 {
		t.Fatalf("first commit wrote %v, want 2 file-content records", got)
	}
	for _, e := range entries {
		fc, err := manifest.ReadFileContentSealed(ctx, r.Content, e.FileHash, nil)
		if err != nil {
			t.Fatalf("read record for %s: %v", e.Path, err)
		}
		if len(fc.Chunks) == 0 || strings.Join(fc.Chunks, ",") != strings.Join(e.Chunks, ",") {
			t.Fatalf("record for %s chunks mismatch", e.Path)
		}
	}

	// Second commit changes only b.txt: only the new b content is written.
	counter.reset()
	writeFile(t, dir, "b.txt", []byte("beta content v2\n"))
	mustCommit(t, r, "second")
	entries = headEntriesByPath(t, r)
	hashB2 := entries["b.txt"].FileHash
	if hashB2 == hashB1 {
		t.Fatal("b.txt content hash did not change")
	}
	writes := counter.written()
	if len(writes) != 1 || writes[0] != manifest.FileContentKey(hashB2) {
		t.Fatalf("second commit writes = %v, want only %s", writes, manifest.FileContentKey(hashB2))
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, hashA, nil); err != nil {
		t.Fatalf("unchanged record a missing: %v", err)
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, hashB1, nil); err != nil {
		t.Fatalf("previous b record missing: %v", err)
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, hashB2, nil); err != nil {
		t.Fatalf("new b record missing: %v", err)
	}

	// Third commit deletes a.txt (no new content): zero record writes.
	counter.reset()
	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, r, "delete a")
	if writes := counter.written(); len(writes) != 0 {
		t.Fatalf("delete commit writes = %v, want zero file-content writes", writes)
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, hashA, nil); err != nil {
		t.Fatalf("record a disappeared after delete commit: %v", err)
	}
	// Records are packed history metadata, never loose files/ objects.
	if fi, err := os.Stat(filepath.Join(dir, ".furl", "local-store", "files")); err == nil && fi.IsDir() {
		if ents, rerr := os.ReadDir(filepath.Join(dir, ".furl", "local-store", "files")); rerr == nil && len(ents) > 0 {
			t.Fatalf("file-content records leaked to loose local-store/files/: %v", ents)
		}
	}
}

func TestPushCloneAndFetchCarryFileContentRecords(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	srcDir := t.TempDir()
	src, err := Init(srcDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "old.txt", []byte(strings.Repeat("old-content-", 500)))
	oldCommit := mustCommit(t, src, "old")
	oldEntries := headEntriesByPath(t, src)
	oldHash := oldEntries["old.txt"].FileHash
	writeFile(t, srcDir, "old.txt", []byte(strings.Repeat("new-content-", 500)))
	writeFile(t, srcDir, "extra.txt", []byte("extra\n"))
	mustCommit(t, src, "new")
	entries := headEntriesByPath(t, src)
	newHash := entries["old.txt"].FileHash
	extraHash := entries["extra.txt"].FileHash
	if err := src.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	// Remote history packs carry the records.
	rawRemote, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	remoteView := history.Wrap(rawRemote)
	for _, h := range []string{oldHash, newHash, extraHash} {
		if _, err := manifest.ReadFileContentSealed(ctx, remoteView, h, nil); err != nil {
			t.Fatalf("remote record %s: %v", h, err)
		}
	}

	// Clone copies records into local history storage and can resolve lean
	// entries (nil inline chunks) from them.
	cloneDir := t.TempDir()
	cloned, err := Clone(ctx, remoteURI, cloneDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cloned.Close()
	for _, h := range []string{newHash, extraHash} {
		if _, err := manifest.ReadFileContentSealed(ctx, cloned.Local, h, nil); err != nil {
			t.Fatalf("clone local record %s missing: %v", h, err)
		}
	}
	if _, _, err := cloned.Local.Get(ctx, manifest.FileContentKey(oldHash)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("historical record copied by default clone: err=%v", err)
	}
	clonedEntries := headEntriesByPath(t, cloned)
	lean := make([]manifest.Entry, 0, len(clonedEntries))
	wantChunks := map[string][]string{}
	for _, e := range clonedEntries {
		if manifest.EntryHasFileContent(e) {
			wantChunks[e.FileHash] = append([]string(nil), e.Chunks...)
			e.Chunks = nil
		}
		lean = append(lean, e)
	}
	if err := manifest.ResolveEntryChunksSealed(ctx, cloned.Local, lean, nil); err != nil {
		t.Fatalf("resolve clone entries: %v", err)
	}
	for _, e := range lean {
		if want, ok := wantChunks[e.FileHash]; ok && strings.Join(e.Chunks, ",") != strings.Join(want, ",") {
			t.Fatalf("resolved chunks mismatch for %s", e.Path)
		}
	}

	// Fetching an older commit's history brings its file-content record along.
	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	if _, _, err := bob.Local.Get(ctx, manifest.FileContentKey(oldHash)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old record unexpectedly local before fetch: %v", err)
	}
	if _, err := bob.FetchHistory(ctx, FetchHistoryOptions{Refs: []string{oldCommit}, Depth: 1}); err != nil {
		t.Fatalf("FetchHistory: %v", err)
	}
	if _, err := manifest.ReadFileContentSealed(ctx, bob.Local, oldHash, nil); err != nil {
		t.Fatalf("fetched old record missing: %v", err)
	}
}

func TestCleanPreservesLiveFileContentAndDeletesOrphans(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "keep.txt", []byte("keep me\n"))
	mustCommit(t, r, "main")
	keepHash := headEntriesByPath(t, r)["keep.txt"].FileHash

	forkDir, err := r.NewWorktree(ctx, "abandoned", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, "orphan.bin", bytes.Repeat([]byte("ORPHAN-"), 4000))
	mustCommit(t, fork, "abandoned")
	orphanHash := headEntriesByPath(t, fork)["orphan.bin"].FileHash
	_ = fork.Close()
	if _, err := r.Drop(ctx, "abandoned", true, false); err != nil {
		t.Fatalf("drop abandoned: %v", err)
	}
	if orphanHash == keepHash {
		t.Fatal("orphan and live content hashes collided")
	}
	for _, h := range []string{keepHash, orphanHash} {
		if _, err := manifest.ReadFileContentSealed(ctx, r.Content, h, nil); err != nil {
			t.Fatalf("record %s missing before clean: %v", h, err)
		}
	}

	rep, err := r.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if rep.DeletedObjects == 0 {
		t.Fatalf("clean deleted nothing: %+v", rep)
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, keepHash, nil); err != nil {
		t.Fatalf("live record was deleted by clean: %v", err)
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, orphanHash, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("orphan record survived clean: err=%v", err)
	}
	chk, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("check --deep after clean: rep=%+v err=%v", chk, err)
	}
}

func TestReindexIncludesFileContentRecords(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "doc.txt", []byte("reindex me\n"))
	mustCommit(t, r, "doc")
	e := headEntriesByPath(t, r)["doc.txt"]

	rep, err := r.Reindex(ctx, ReindexOptions{})
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if rep.Entries == 0 || rep.IndexBytes == 0 {
		t.Fatalf("reindex report = %+v", rep)
	}
	// The rebuilt v5 index resolves the packed file-content record from a fresh
	// wrapper (and from the reindexed store).
	raw, err := store.NewLocalFS(filepath.Join(dir, ".furl", "local-store"))
	if err != nil {
		t.Fatal(err)
	}
	fresh := history.Wrap(raw)
	for _, st := range []store.Store{fresh, r.Local, r.Content} {
		fc, err := manifest.ReadFileContentSealed(ctx, st, e.FileHash, nil)
		if err != nil {
			t.Fatalf("read record after reindex: %v", err)
		}
		if strings.Join(fc.Chunks, ",") != strings.Join(e.Chunks, ",") {
			t.Fatal("record chunks changed after reindex")
		}
	}
	chk, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("check after reindex: rep=%+v err=%v", chk, err)
	}
}

func TestEncryptedRepoFileContentRecordsAreSealed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	keyFile := filepath.Join(t.TempDir(), "age.txt")
	pub, err := furlcrypto.GenerateAgeKeyFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FURL_KEY_FILE", keyFile)
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	r, err := InitWithOptions(dir, InitOptions{Encrypt: true, Recipients: []string{pub}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "secret.bin", bytes.Repeat([]byte("secret-"), 1000))
	mustCommit(t, r, "secret")
	e := headEntriesByPath(t, r)["secret.bin"]

	fc, err := manifest.ReadFileContentSealed(ctx, r.Content, e.FileHash, r.Cipher)
	if err != nil {
		t.Fatalf("read encrypted record: %v", err)
	}
	if strings.Join(fc.Chunks, ",") != strings.Join(e.Chunks, ",") {
		t.Fatal("encrypted record chunks mismatch")
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, e.FileHash, nil); err == nil {
		t.Fatal("encrypted record readable without cipher")
	}
	// Pack bytes must not leak the canonical record magic.
	packs, err := os.ReadDir(filepath.Join(dir, ".furl", "local-store", "history", "packs"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("history packs: %v", err)
	}
	for _, p := range packs {
		data, rerr := os.ReadFile(filepath.Join(dir, ".furl", "local-store", "history", "packs", p.Name()))
		if rerr != nil {
			t.Fatal(rerr)
		}
		if bytes.Contains(data, []byte("FURLFLST")) {
			t.Fatalf("pack %s leaks file-content plaintext magic", p.Name())
		}
	}
	chk, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("encrypted check: rep=%+v err=%v", chk, err)
	}
}

func TestStackSyncRevivesAndPreservesFileContentRecords(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "base.txt", []byte("base\n"))
	mustCommit(t, r, "base")

	childDir, err := r.NewWorktree(ctx, "feat/child", "", view.FullSpec())
	if err != nil {
		t.Fatalf("fork child: %v", err)
	}
	child, err := Open(childDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, childDir, "child.txt", []byte("child\n"))
	childCommit := mustCommit(t, child, "child")
	_ = child.Close()

	writeFile(t, dir, "parent.txt", []byte("parent-only\n"))
	mustCommit(t, r, "parent advance")
	parentEntries := headEntriesByPath(t, r)
	parentHash := parentEntries["parent.txt"].FileHash

	// Simulate a missing incoming record: stack merge must write/revive it for
	// the content it introduces relative to the child entries.
	if err := r.Local.Delete(ctx, manifest.FileContentKey(parentHash)); err != nil {
		t.Fatalf("delete parent record: %v", err)
	}
	if _, err := manifest.ReadFileContentSealed(ctx, r.Content, parentHash, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("parent record still readable after delete: %v", err)
	}

	res, err := r.StackSync(ctx, StackSyncOptions{})
	if err != nil {
		t.Fatalf("StackSync: %v", err)
	}
	if len(res.Synced) != 1 || res.Synced[0].Branch != "feat/child" {
		t.Fatalf("synced = %+v", res.Synced)
	}
	mergedCommit, err := manifest.ReadCommitSealed(ctx, r.Content, res.Synced[0].To, nil)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := manifest.LoadSealed(ctx, r.Content, mergedCommit.Manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, merged, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Path] = true
		if manifest.EntryHasFileContent(e) {
			fc, ferr := manifest.ReadFileContentSealed(ctx, r.Content, e.FileHash, nil)
			if ferr != nil {
				t.Fatalf("merged record for %s missing: %v", e.Path, ferr)
			}
			if strings.Join(fc.Chunks, ",") != strings.Join(e.Chunks, ",") {
				t.Fatalf("merged record chunks mismatch for %s", e.Path)
			}
		}
	}
	for _, p := range []string{"base.txt", "child.txt", "parent.txt"} {
		if !seen[p] {
			t.Fatalf("merged manifest missing %s (entries=%v)", p, seen)
		}
	}
	_ = childCommit
	chk, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("check after stack sync: rep=%+v err=%v", chk, err)
	}
}

func TestCheckReportsMissingFileContentRecord(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "data.txt", []byte("verify me\n"))
	mustCommit(t, r, "data")
	e := headEntriesByPath(t, r)["data.txt"]
	if err := r.Local.Delete(ctx, manifest.FileContentKey(e.FileHash)); err != nil {
		t.Fatalf("delete record: %v", err)
	}
	rep, err := r.Check(ctx, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || len(rep.Errors) == 0 {
		t.Fatalf("check passed with missing file record: %+v", rep)
	}
	found := false
	for _, msg := range rep.Errors {
		if strings.Contains(msg, "file content") && strings.Contains(msg, e.FileHash) {
			found = true
		}
	}
	if !found {
		t.Fatalf("check errors = %v, want file content error for %s", rep.Errors, e.FileHash)
	}
}

type corruptFileContentStore struct {
	store.Store
	key string
}

func (s *corruptFileContentStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if key == s.key {
		// Valid-looking magic with an invalid/mismatched body.
		return io.NopCloser(strings.NewReader("FURLFLST\x01\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00")), "bogus", nil
	}
	return s.Store.Get(ctx, key)
}

func TestCheckReportsCorruptFileContentRecord(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "data.txt", []byte("corrupt me\n"))
	mustCommit(t, r, "data")
	e := headEntriesByPath(t, r)["data.txt"]
	orig := r.Content.local
	r.Content.local = &corruptFileContentStore{Store: orig, key: manifest.FileContentKey(e.FileHash)}
	defer func() { r.Content.local = orig }()

	rep, err := r.Check(ctx, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || len(rep.Errors) == 0 {
		t.Fatalf("check passed with corrupt file record: %+v", rep)
	}
	found := false
	for _, msg := range rep.Errors {
		if strings.Contains(msg, "file content") && strings.Contains(msg, e.FileHash) {
			found = true
		}
	}
	if !found {
		t.Fatalf("check errors = %v, want file content error for %s", rep.Errors, e.FileHash)
	}
}
