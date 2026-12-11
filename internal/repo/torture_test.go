package repo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/view"
	"github.com/lobsterco/furl/internal/workspace"
)

// TestTortureFileDirAndSymlinkSwaps tests switching and bringing across
// file <-> directory and file <-> symlink type transitions.
func TestTortureFileDirAndSymlinkSwaps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Snapshot 1: `item` is a regular file, `link` is a regular file.
	writeFile(t, dir, "item", []byte("regular-file\n"))
	writeFile(t, dir, "link", []byte("not-a-link\n"))
	s1 := mustSnap(t, r, "s1 file")

	// Snapshot 2: `item` becomes a directory containing `item/nested/child.txt`,
	// and `link` becomes a symlink.
	if err := os.Remove(filepath.Join(dir, "item")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "item/nested/child.txt", []byte("inside-dir\n"))
	if err := os.Remove(filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("item/nested/child.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	s2 := mustSnap(t, r, "s2 dir and symlink")

	// Switch back to s1 (dir -> file, symlink -> file).
	if err := r.Switch(ctx, s1, view.FullSpec()); err != nil {
		t.Fatalf("switch s2 -> s1 (dir->file, symlink->file): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "item"))
	if err != nil || string(got) != "regular-file\n" {
		t.Fatalf("item after switch to s1 = %q err=%v", got, err)
	}
	fi, err := os.Lstat(filepath.Join(dir, "link"))
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("link should be regular file in s1: %v %v", fi, err)
	}

	// Switch forward to s2 (file -> dir, file -> symlink).
	if err := r.Switch(ctx, s2, view.FullSpec()); err != nil {
		t.Fatalf("switch s1 -> s2 (file->dir, file->symlink): %v", err)
	}
	got, err = os.ReadFile(filepath.Join(dir, "item/nested/child.txt"))
	if err != nil || string(got) != "inside-dir\n" {
		t.Fatalf("item/nested/child.txt after switch to s2 = %q err=%v", got, err)
	}
	target, err := os.Readlink(filepath.Join(dir, "link"))
	if err != nil || target != "item/nested/child.txt" {
		t.Fatalf("link target in s2 = %q err=%v", target, err)
	}
}

// TestTortureNastyPathsAndBoundaries tests Unicode, spaces, quotes, deep
// nesting, 0-byte, 1-byte, exact FastCDC boundary sizes, dangling symlinks,
// read-only files, and 100 identical duplicate files.
func TestTortureNastyPathsAndBoundaries(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, remote, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	files := map[string][]byte{
		"empty.bin":                         {},
		"one.bin":                           {0x42},
		"exact-min-1.bin":                   bytes.Repeat([]byte("a"), 16383),
		"exact-min.bin":                     bytes.Repeat([]byte("b"), 16384),
		"exact-min+1.bin":                   bytes.Repeat([]byte("c"), 16385),
		"exact-avg.bin":                     bytes.Repeat([]byte{0}, 262144),
		"exact-max.bin":                     bytes.Repeat([]byte{0xff}, 1048576),
		"exact-max+1.bin":                   bytes.Repeat([]byte{0x7f}, 1048577),
		"spaces and 'quotes'/file name.txt": []byte("quoted\n"),
		"café/日本語/🚀.txt":                    []byte("unicode payload\n"),
		"a/b/c/d/e/f/g/h/i/j/k/l/deep.txt":  []byte("deep\n"),
		".hidden/.dotfile":                  []byte("hidden\n"),
		"dots/.../file..name":               []byte("dots\n"),
	}
	for p, data := range files {
		writeFile(t, dir, p, data)
	}
	// 100 identical copies of a file (heavy dedup).
	dup := bytes.Repeat([]byte("dedup-me-"), 3000)
	for i := 0; i < 100; i++ {
		writeFile(t, dir, fmt.Sprintf("dups/copy_%03d.bin", i), dup)
	}
	// Dangling symlink (target does not exist).
	if err := os.Symlink("/nonexistent/target/path", filepath.Join(dir, "dangling.lnk")); err != nil {
		t.Fatal(err)
	}
	// Read-only file.
	roPath := filepath.Join(dir, "readonly.txt")
	if err := os.WriteFile(roPath, []byte("ro-v1\n"), 0o444); err != nil {
		t.Fatal(err)
	}

	mustSnap(t, r, "nasty edge cases")
	if err := r.Push(ctx); err != nil {
		t.Fatalf("push nasty repo: %v", err)
	}

	// Clone into a fresh directory and verify every single file byte-for-byte.
	cloneDir := t.TempDir()
	cloned, err := Clone(ctx, remote, cloneDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("clone nasty repo: %v", err)
	}
	defer cloned.Close()

	for p, want := range files {
		got, err := os.ReadFile(filepath.Join(cloneDir, filepath.FromSlash(p)))
		if err != nil {
			t.Fatalf("missing %q in clone: %v", p, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("bytes mismatch on %q (got %d, want %d)", p, len(got), len(want))
		}
	}
	for i := 0; i < 100; i++ {
		got, err := os.ReadFile(filepath.Join(cloneDir, fmt.Sprintf("dups/copy_%03d.bin", i)))
		if err != nil || !bytes.Equal(got, dup) {
			t.Fatalf("dup copy_%03d mismatch", i)
		}
	}
	target, err := os.Readlink(filepath.Join(cloneDir, "dangling.lnk"))
	if err != nil || target != "/nonexistent/target/path" {
		t.Fatalf("dangling symlink = %q err=%v", target, err)
	}
	gotRO, err := os.ReadFile(filepath.Join(cloneDir, "readonly.txt"))
	if err != nil || string(gotRO) != "ro-v1\n" {
		t.Fatalf("readonly file = %q err=%v", gotRO, err)
	}
}

// TestTortureCorruptionAndStateDBRecovery verifies that:
//  1. Corrupting a pack or manifest always fails loudly (never silent bad bytes).
//  2. Wiping .furl/state.db and .furl/cache/ recovers cleanly, including
//     re-discovering sibling checkouts in .furl/work/.
func TestTortureCorruptionAndStateDBRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}

	payload := bytes.Repeat([]byte("integrity-check-"), 4000)
	writeFile(t, dir, "important.bin", payload)
	mustSnap(t, r, "base")

	forkDir, err := r.Fork(ctx, "exp-recover", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	// Wipe state.db + cache completely!
	_ = os.Remove(workspace.StatePath(dir))
	_ = os.Remove(workspace.StatePath(dir) + "-wal")
	_ = os.Remove(workspace.StatePath(dir) + "-shm")
	_ = os.RemoveAll(workspace.CacheDir(dir))

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after wiping state.db: %v", err)
	}
	defer reopened.Close()

	// Verify sibling checkout under .furl/work/ is re-discovered by `Branches`.
	branches, err := reopened.Branches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundFork := false
	for _, b := range branches {
		if b.Name == "exp-recover" {
			for _, d := range b.Dirs {
				if samePath(d, forkDir) {
					foundFork = true
				}
			}
		}
	}
	if !foundFork {
		t.Fatalf("sibling fork %s was lost from `furl branch` after wiping state.db: %+v", forkDir, branches)
	}

	// Corrupt the pack on disk and wipe the chunk cache so reads must hit the pack.
	_ = os.RemoveAll(workspace.CacheDir(dir))
	packDir := filepath.Join(workspace.LocalStoreDir(dir), "packs")
	packEntries, err := os.ReadDir(packDir)
	if err != nil || len(packEntries) == 0 {
		t.Fatalf("expected packs in %s: %v", packDir, err)
	}
	packPath := filepath.Join(packDir, packEntries[0].Name())
	rawPack, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatal(err)
	}
	// Flip a byte inside the first chunk payload (offset 12+).
	rawPack[14] ^= 0xff
	if err := os.WriteFile(packPath, rawPack, 0o644); err != nil {
		t.Fatal(err)
	}

	// Forking without reflinks (or diffing against an empty manifest) must detect corruption!
	corruptCheckDir := t.TempDir()
	// Materialize directly via writeBlob (no reflink) to force reading the corrupted pack.
	m, err := reopened.HeadManifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := reopened.Tree(ctx, "", "")
	if err != nil || len(entries) == 0 {
		t.Fatal(err)
	}
	_ = m
	err = reopened.writeBlob(ctx, filepath.Join(corruptCheckDir, "important.bin"), entries[0])
	if err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("expected ErrCorruptChunk on bit-flipped pack, got: %v", err)
	}
}
