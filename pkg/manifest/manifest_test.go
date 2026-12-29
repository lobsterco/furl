package manifest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func mkEntries(n int) []Entry {
	out := make([]Entry, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Entry{
			Path:     fmt.Sprintf("src/pkg%03d/file%05d.go", i%97, i),
			Kind:     "file",
			Mode:     0o644,
			Size:     int64(100 + i),
			FileHash: fmt.Sprintf("%064x", i+1),
		})
	}
	return out
}

type countingStore struct {
	store.Store
	mu   sync.Mutex
	gets map[string]int
}

func (c *countingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	c.mu.Lock()
	if c.gets == nil {
		c.gets = map[string]int{}
	}
	c.gets[key]++
	c.mu.Unlock()
	return c.Store.Get(ctx, key)
}

func (c *countingStore) reset() {
	c.mu.Lock()
	c.gets = map[string]int{}
	c.mu.Unlock()
}

func (c *countingStore) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.gets {
		n += v
	}
	return n
}

func TestBuildInlineFastPath(t *testing.T) {
	b, err := Build(mkEntries(500))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Leaves) != 0 {
		t.Fatalf("want 0 leaf objects for a 500-file repo, got %d", len(b.Leaves))
	}
	if len(b.Root.Entries) != 500 {
		t.Fatalf("want inlined entries, got %d", len(b.Root.Entries))
	}
	if b.Root.TotalFiles != 500 {
		t.Fatalf("total files = %d", b.Root.TotalFiles)
	}
}

func TestBuildProllyStability(t *testing.T) {
	entries := mkEntries(10000)
	first, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Leaves) < 3 {
		t.Fatalf("expected a multi-leaf tree, got %d leaves", len(first.Leaves))
	}

	// Insert one new file near the front.
	updated := append([]Entry{{Path: "src/aaa_new_file.go", Kind: "file", Mode: 0o644, Size: 12, FileHash: "beef"}}, entries...)
	second, err := Build(updated)
	if err != nil {
		t.Fatal(err)
	}

	unchanged := 0
	firstHashes := map[string]struct{}{}
	for _, l := range first.Leaves {
		firstHashes[l.Hash] = struct{}{}
	}
	for _, l := range second.Leaves {
		if _, ok := firstHashes[l.Hash]; ok {
			unchanged++
		}
	}
	changed := len(second.Leaves) - unchanged
	if changed > 2 {
		t.Fatalf("inserting one file changed %d leaves (want <= 2)", changed)
	}
	if len(second.Leaves) > len(first.Leaves)+1 {
		t.Fatalf("inserting one path-boundary file grew leaves from %d to %d (want <= +1)", len(first.Leaves), len(second.Leaves))
	}
	if unchanged < len(first.Leaves)-2 {
		t.Fatalf("only %d of %d leaves stayed stable (want at least %d)", unchanged, len(first.Leaves), len(first.Leaves)-2)
	}
}

func TestDiffSkipsIdenticalLeaves(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: lf}

	entries := mkEntries(10000)
	a, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	aHash, err := PersistAll(ctx, cs, a)
	if err != nil {
		t.Fatal(err)
	}

	// Modify exactly one file's content hash.
	mod := make([]Entry, len(entries))
	copy(mod, entries)
	mod[5000].FileHash = "deadbeef"
	b, err := Build(mod)
	if err != nil {
		t.Fatal(err)
	}
	bHash, err := PersistAll(ctx, cs, b)
	if err != nil {
		t.Fatal(err)
	}

	cs.reset()
	rootA, err := Load(ctx, cs, aHash)
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := Load(ctx, cs, bHash)
	if err != nil {
		t.Fatal(err)
	}
	cs.reset()
	changes, err := DiffManifests(ctx, cs, rootA, rootB, aHash, bHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Kind != ChangeModified {
		t.Fatalf("want exactly 1 modified change, got %+v", changes)
	}
	// Only the changed internal path pages (A+B) and the changed leaf (A+B) may
	// be fetched; unchanged subtrees are skipped by hash at every level.
	if cs.total() > 4 {
		t.Fatalf("diff fetched %d pages; identical leaves/subtrees must be skipped (%v)", cs.total(), cs.gets)
	}
}

func TestDiffReportsAddDeleteModify(t *testing.T) {
	ctx := context.Background()
	lf, _ := store.NewLocalFS(t.TempDir())

	before := []Entry{
		{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 1, FileHash: "aa"},
		{Path: "b.txt", Kind: "file", Mode: 0o644, Size: 2, FileHash: "bb"},
		{Path: "c.txt", Kind: "file", Mode: 0o644, Size: 3, FileHash: "cc"},
	}
	after := []Entry{
		{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 1, FileHash: "aa"},
		{Path: "b.txt", Kind: "file", Mode: 0o644, Size: 9, FileHash: "b2"},
		{Path: "d.txt", Kind: "file", Mode: 0o644, Size: 4, FileHash: "dd"},
	}
	ba, _ := Build(before)
	bb, _ := Build(after)
	ha, _ := PersistAll(ctx, lf, ba)
	hb, _ := PersistAll(ctx, lf, bb)
	ra, _ := Load(ctx, lf, ha)
	rb, _ := Load(ctx, lf, hb)

	changes, err := DiffManifests(ctx, lf, ra, rb, ha, hb)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ChangeKind{}
	for _, c := range changes {
		got[c.Path] = c.Kind
	}
	want := map[string]ChangeKind{"b.txt": ChangeModified, "c.txt": ChangeDeleted, "d.txt": ChangeAdded}
	if len(got) != len(want) {
		t.Fatalf("changes = %v, want %v", got, want)
	}
	for p, k := range want {
		if got[p] != k {
			t.Fatalf("path %s = %q, want %q", p, got[p], k)
		}
	}
}

func TestWalkPrefixPrunes(t *testing.T) {
	ctx := context.Background()
	lf, _ := store.NewLocalFS(t.TempDir())
	b, err := Build(mkEntries(6000))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := PersistAll(ctx, lf, b)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := Load(ctx, lf, hash)
	got, err := WalkPrefix(ctx, lf, root, "src/pkg001/")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("expected entries under src/pkg001/")
	}
	for _, e := range got {
		if len(e.Path) < len("src/pkg001/") || e.Path[:len("src/pkg001/")] != "src/pkg001/" {
			t.Fatalf("prefix prune leaked path %q", e.Path)
		}
	}
}

func TestBuildCanonical(t *testing.T) {
	entries := mkEntries(300)
	shuffled := make([]Entry, len(entries))
	copy(shuffled, entries)
	for i := len(shuffled) - 1; i > 0; i-- {
		j := (i * 7) % (i + 1)
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	}
	a, _ := Build(entries)
	b, _ := Build(shuffled)
	if a.RootHash != b.RootHash {
		t.Fatalf("canonical hash mismatch: %s vs %s", a.RootHash, b.RootHash)
	}
	out, err := Encode(a.Root)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < manifestHeaderSize || string(out[:8]) != manifestFormatMagic {
		t.Fatalf("unexpected binary encoding header: %q", out[:min(len(out), 16)])
	}
	round, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	if round.Kind != KindRoot || len(round.Pages) != len(a.Root.Pages) || len(round.Entries) != len(a.Root.Entries) {
		t.Fatalf("round-trip mismatch: %+v", round)
	}
	if len(round.Pages) > 0 && round.Pages[0].FirstPath != a.Root.Pages[0].FirstPath {
		t.Fatalf("round-trip page mismatch: %+v", round.Pages[0])
	}
	if len(round.Entries) > 0 && round.Entries[0].Path != a.Root.Entries[0].Path {
		t.Fatalf("round-trip entry mismatch: %+v", round.Entries[0])
	}
}

func TestBuildRejectsDuplicates(t *testing.T) {
	_, err := Build([]Entry{
		{Path: "a", Kind: "file", Mode: 0o644, FileHash: "aa"},
		{Path: "a", Kind: "file", Mode: 0o644, FileHash: "bb"},
	})
	if err == nil {
		t.Fatal("expected duplicate-path error")
	}
}

func TestIgnoreRules(t *testing.T) {
	ig, err := ParseIgnore(`
# comment
*.log
!keep.log
tmp/
src/**/*.tmp
`)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"app.log":            true,
		"keep.log":           false,
		"tmp/a.txt":          true,
		"src/deep/x.tmp":     true,
		"src/x.go":           false,
		".furl/state.db":     true,
		".furl/views/a.view": false,
		".furl/diff.toml":    false,
		".git/config":        true,
	}
	keys := make([]string, 0, len(cases))
	for k := range cases {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, p := range keys {
		if got := ig.Match(p); got != cases[p] {
			t.Fatalf("Match(%q) = %v, want %v", p, got, cases[p])
		}
	}

	// Regression: .furl must never be pruned during directory walks or
	// .furl/views/*.view and .furl/diff.toml are silently dropped from snapshots.
	noNeg, err := ParseIgnore("*.log\n")
	if err != nil {
		t.Fatal(err)
	}
	if noNeg.MayPrune(".furl") {
		t.Fatal("MayPrune(.furl) must be false so .furl/views/** can be walked")
	}
	if !noNeg.MayPrune(".furl/cache") {
		t.Fatal("MayPrune(.furl/cache) must remain true")
	}
}

func TestIgnoreTreeGitignoreFurlignoreAndPruning(t *testing.T) {
	gitRoot := t.TempDir()
	checkout := filepath.Join(gitRoot, "subproj")
	for _, d := range []string{
		filepath.Join(gitRoot, ".git", "info"),
		filepath.Join(checkout, "services", "api"),
		filepath.Join(checkout, "weights"),
		filepath.Join(checkout, "reef", "target"),
		filepath.Join(checkout, ".claude", "worktrees"),
		filepath.Join(checkout, ".furl"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Enclosing git repo ignores node_modules/, target/, .env*, !.env.example, and rooted /build/.
	_ = os.WriteFile(filepath.Join(gitRoot, ".gitignore"), []byte("node_modules/\ntarget/\n.env\n.env.*\n!.env.example\n/build/\n"), 0o644)
	// Checkout .gitignore ignores weights/ and .claude/worktrees/.
	_ = os.WriteFile(filepath.Join(checkout, ".gitignore"), []byte("weights/\n.claude/worktrees/\n"), 0o644)
	// Checkout .furlignore punches through weights/keep.pt while leaving weights/tmp.pt ignored!
	_ = os.WriteFile(filepath.Join(checkout, ".furlignore"), []byte("!weights/keep.pt\n"), 0o644)
	// Nested .gitignore inside services/api ignores generated/ and *.gen.go (scoped strictly there).
	_ = os.WriteFile(filepath.Join(checkout, "services", "api", ".gitignore"), []byte("generated/\n*.gen.go\n"), 0o644)

	ig, err := LoadIgnoreTree(IgnoreOptions{
		CheckoutDir:      checkout,
		RepoRoot:         checkout,
		RespectGitignore: true,
		GitRoot:          gitRoot,
		GitCommonDir:     filepath.Join(gitRoot, ".git"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unanchored target/ and node_modules/ match at any depth and STILL prune despite !.env.example!
	if !ig.Match("reef/target/debug/app") {
		t.Fatal("expected reef/target/debug/app to be ignored via enclosing .gitignore")
	}
	if !ig.MayPrune("reef/target") {
		t.Fatal("expected MayPrune(reef/target) = true despite unrelated !.env.example")
	}
	if !ig.MayPrune(".claude/worktrees") {
		t.Fatal("expected MayPrune(.claude/worktrees) = true")
	}
	// Rooted /build/ in enclosing gitRoot does NOT ignore subproj/build/!
	if ig.Match("build/out.txt") {
		t.Fatal("enclosing /build/ should not match subproj/build/out.txt")
	}
	// !.env.example still overrides .env.*
	if !ig.Match(".env.local") || ig.Match(".env.example") {
		t.Fatal(".env.* / !.env.example mismatch")
	}
	// .furlignore !weights/keep.pt keeps weights/ unpruned and tracks keep.pt while ignoring tmp.pt!
	if ig.MayPrune("weights") {
		t.Fatal("MayPrune(weights) must be false because .furlignore has !weights/keep.pt")
	}
	if ig.Match("weights/keep.pt") {
		t.Fatal("weights/keep.pt must be un-ignored by .furlignore")
	}
	if !ig.Match("weights/tmp.pt") {
		t.Fatal("weights/tmp.pt must remain ignored by .gitignore")
	}
	// Nested services/api/.gitignore applies under services/api, NOT outside it.
	if !ig.Match("services/api/schema.gen.go") || !ig.Match("services/api/generated/x.go") {
		t.Fatal("nested services/api/.gitignore should ignore schema.gen.go and generated/")
	}
	if ig.Match("other/schema.gen.go") {
		t.Fatal("nested services/api/.gitignore must not leak to other/")
	}
	// .furl/allowed_signers is tracked.
	if ig.Match(".furl/allowed_signers") {
		t.Fatal(".furl/allowed_signers must be tracked")
	}
	if !ig.Match(".furl/local.toml") {
		t.Fatal(".furl/local.toml must be ignored")
	}
}

func TestValidateEntryPathRejectsTraversalAndReservedPaths(t *testing.T) {
	bad := []string{
		"",
		"/abs/path",
		"trailing/",
		"a//b",
		"../../evil",
		"a/../../evil",
		"a/./b",
		`back\slash`,
		"nul\x00byte",
		".git",
		".git/hooks/post-checkout",
		".furl",
		".furl/local.toml",
		".furl/state.db",
		".furl/ignore",
		".furl/views",
		".furl/views/",
		".furl/views/../evil",
		".furl/views//evil",
	}
	for _, p := range bad {
		if err := ValidateEntryPath(p); err == nil {
			t.Fatalf("ValidateEntryPath(%q) = nil, want error", p)
		}
	}
	good := []string{
		"a.txt",
		"src/pkg/main.go",
		".gitignore",
		".furlignore",
		".furl/diff.toml",
		".furl/allowed_signers",
		".furl/views/default.view",
		".furl/views/nested/code.view",
	}
	for _, p := range good {
		if err := ValidateEntryPath(p); err != nil {
			t.Fatalf("ValidateEntryPath(%q) = %v, want nil", p, err)
		}
	}

	// Build must reject malicious entries as well.
	if _, err := Build([]Entry{{Path: "../../evil", Kind: "file", Mode: 0o644}}); err == nil {
		t.Fatal("Build accepted traversal entry path")
	}

	// Decode must reject a tampered manifest object loaded from a remote.
	raw, err := Encode(Manifest{
		Version: Version,
		Kind:    KindRoot,
		Entries: []Entry{{Path: "../../evil", Kind: "file", Mode: 0o644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(raw); err == nil {
		t.Fatal("Decode accepted traversal entry path")
	}
}

func TestNormalizedKindEquivalence(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	emptyKind := Entry{Path: "a.txt", Kind: "", Mode: 0o644, Size: 3, FileHash: "abc"}
	fileKind := Entry{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 3, FileHash: "abc"}
	symKind := Entry{Path: "a.txt", Kind: "symlink", Mode: 0o777, Size: 3, FileHash: "abc", LinkTarget: "b.txt"}

	if emptyKind.NormalizedKind() != "file" || fileKind.NormalizedKind() != "file" || symKind.NormalizedKind() != "symlink" {
		t.Fatalf("unexpected NormalizedKind values: %q %q %q", emptyKind.NormalizedKind(), fileKind.NormalizedKind(), symKind.NormalizedKind())
	}
	b1, err := Build([]Entry{emptyKind})
	if err != nil {
		t.Fatal(err)
	}
	h1, err := PersistAll(ctx, st, b1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := Build([]Entry{fileKind})
	if err != nil {
		t.Fatal(err)
	}
	h2, err := PersistAll(ctx, st, b2)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := DiffManifests(ctx, st, &b1.Root, &b2.Root, h1, h2)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("DiffManifests(Kind:\"\" vs Kind:\"file\") reported changes: %+v", changes)
	}
}

type putCountingStore struct {
	store.Store
	puts int
}

func (p *putCountingStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	p.puts++
	return p.Store.PutIfAbsent(ctx, key, r)
}

func TestBuildIncrementalMatchesFullAndReusesLeaves(t *testing.T) {
	ctx := context.Background()
	base := mkEntries(10000)

	check := func(name string, cipher *furlcrypto.Cipher) {
		t.Run(name, func(t *testing.T) {
			st, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cs := &putCountingStore{Store: st}
			written := map[string]struct{}{}

			b1, err := BuildIncrementalWithCipher(base, nil, cipher)
			if err != nil {
				t.Fatalf("b1: %v", err)
			}
			if len(b1.Leaves) < 5 {
				t.Fatalf("expected multi-leaf Prolly tree, got %d leaves", len(b1.Leaves))
			}
			h1, err := PersistAllSealedKnown(ctx, cs, b1, cipher, written)
			if err != nil {
				t.Fatalf("persist b1: %v", err)
			}
			if h1 != b1.RootHash {
				t.Fatalf("h1=%s != RootHash=%s", h1, b1.RootHash)
			}
			firstPuts := cs.puts
			wantPuts := len(b1.Leaves) + len(b1.Internal) + 1
			if firstPuts != wantPuts {
				t.Fatalf("first persist puts=%d, want %d (leaves=%d internal=%d root)", firstPuts, wantPuts, len(b1.Leaves), len(b1.Internal))
			}

			// Mutate 1 file, delete 1 file, add 1 file.
			next := make([]Entry, 0, len(base))
			next = append(next, base[:500]...)
			next = append(next, base[501:]...) // delete index 500
			next[2500].Size += 99
			next[2500].FileHash = fmt.Sprintf("%064x", 999999)
			next = append(next, Entry{
				Path:     "zzz/new-file.txt",
				Kind:     "file",
				Mode:     0o644,
				Size:     42,
				FileHash: fmt.Sprintf("%064x", 888888),
			})

			bInc, err := BuildIncrementalWithCipher(next, b1, cipher)
			if err != nil {
				t.Fatalf("bInc: %v", err)
			}
			bFull, err := BuildWithCipher(next, cipher)
			if err != nil {
				t.Fatalf("bFull: %v", err)
			}
			if bInc.RootHash != bFull.RootHash {
				t.Fatalf("incremental RootHash %s != full RootHash %s", bInc.RootHash, bFull.RootHash)
			}
			if len(bInc.Leaves) != len(bFull.Leaves) {
				t.Fatalf("leaf count mismatch: inc=%d full=%d", len(bInc.Leaves), len(bFull.Leaves))
			}
			for i := range bInc.Leaves {
				if bInc.Leaves[i].Hash != bFull.Leaves[i].Hash {
					t.Fatalf("leaf %d hash mismatch: inc=%s full=%s", i, bInc.Leaves[i].Hash, bFull.Leaves[i].Hash)
				}
			}

			cs.puts = 0
			h2, err := PersistAllSealedKnown(ctx, cs, bInc, cipher, written)
			if err != nil {
				t.Fatalf("persist bInc: %v", err)
			}
			if h2 != bFull.RootHash {
				t.Fatalf("h2=%s != bFull.RootHash=%s", h2, bFull.RootHash)
			}
			// Only the 3 touched leaves + 1 new root should be written (far fewer than all leaves).
			if cs.puts > 6 {
				t.Fatalf("expected PersistAllSealedKnown to skip unchanged leaves, got %d puts out of %d leaves", cs.puts, len(bInc.Leaves))
			}
		})
	}

	check("plain", nil)
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	cipher, err := furlcrypto.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	check("sealed", cipher)

	// Passing a prev built with a different cipher must not reuse incompatible leaf hashes.
	bPlain, err := BuildIncrementalWithCipher(base, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	bSealedFromPlain, err := BuildIncrementalWithCipher(base, bPlain, cipher)
	if err != nil {
		t.Fatal(err)
	}
	bSealedFresh, err := BuildWithCipher(base, cipher)
	if err != nil {
		t.Fatal(err)
	}
	if bSealedFromPlain.RootHash != bSealedFresh.RootHash {
		t.Fatalf("mismatched prev cipher produced wrong RootHash: got %s want %s", bSealedFromPlain.RootHash, bSealedFresh.RootHash)
	}

	// PersistAllSealedKnown must refuse mismatched cipher on multi-leaf Built,
	// and fall back to keyed WriteSealed on inline Built.
	stMismatch, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PersistAllSealedKnown(ctx, stMismatch, bPlain, cipher, nil); err == nil {
		t.Fatal("expected PersistAllSealedKnown to reject multi-leaf cipher mismatch")
	}
	bInlinePlain, err := Build(mkEntries(5))
	if err != nil {
		t.Fatal(err)
	}
	sealedHash, err := PersistAllSealed(ctx, stMismatch, bInlinePlain, cipher)
	if err != nil {
		t.Fatalf("PersistAllSealed inline with mismatched Built cipher: %v", err)
	}
	wantSealed, err := BuildWithCipher(mkEntries(5), cipher)
	if err != nil {
		t.Fatal(err)
	}
	if sealedHash != wantSealed.RootHash {
		t.Fatalf("inline PersistAllSealed hash=%s, want keyed %s", sealedHash, wantSealed.RootHash)
	}
}

func TestLoadBuiltSealedRoundTripsForIncrementalReuse(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := mkEntries(10000)
	b1, err := BuildIncrementalWithCipher(base, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	written := map[string]struct{}{}
	h1, err := PersistAllSealedKnown(ctx, st, b1, nil, written)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadBuiltSealed(ctx, st, h1, nil)
	if err != nil {
		t.Fatalf("LoadBuiltSealed: %v", err)
	}
	if loaded.RootHash != b1.RootHash || len(loaded.Leaves) != len(b1.Leaves) || len(loaded.Internal) != len(b1.Internal) {
		t.Fatalf("loaded built root/leaves mismatch: root=%s leaves=%d internal=%d want root=%s leaves=%d internal=%d",
			loaded.RootHash, len(loaded.Leaves), len(loaded.Internal), b1.RootHash, len(b1.Leaves), len(b1.Internal))
	}
	next := append([]Entry(nil), base...)
	next[5000].Size++
	next[5000].FileHash = fmt.Sprintf("%064x", 424242)
	bFromLoaded, err := BuildIncrementalWithCipher(next, loaded, nil)
	if err != nil {
		t.Fatal(err)
	}
	bFromOrig, err := BuildIncrementalWithCipher(next, b1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bFromLoaded.RootHash != bFromOrig.RootHash {
		t.Fatalf("incremental from loaded root=%s want %s", bFromLoaded.RootHash, bFromOrig.RootHash)
	}
	for i := range bFromOrig.Leaves {
		if bFromLoaded.Leaves[i].Hash != bFromOrig.Leaves[i].Hash {
			t.Fatalf("loaded incremental leaf %d hash mismatch", i)
		}
	}
}

func TestThreeLevelTreeShapeAndLookupDepth(t *testing.T) {
	ctx := context.Background()
	entries := mkEntries(12000)
	built, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Leaves) <= MaxRootChildren {
		t.Fatalf("test setup: want > %d leaves, got %d", MaxRootChildren, len(built.Leaves))
	}
	if len(built.Internal) == 0 {
		t.Fatal("expected internal pages for a tall manifest tree")
	}
	if len(built.Root.Pages) == 0 || built.Root.Pages[0].Kind != KindInternal {
		t.Fatalf("root should reference internal pages, got %+v", built.Root.Pages[:min(1, len(built.Root.Pages))])
	}
	if len(built.Root.Pages) > MaxRootChildren {
		t.Fatalf("root references %d children, want <= %d", len(built.Root.Pages), MaxRootChildren)
	}
	// Leaf page sizes are small and bounded by the entry/payload caps.
	for _, leaf := range built.Leaves {
		n := len(leaf.Manifest.Entries)
		if n == 0 || n > MaxLeafEntries {
			t.Fatalf("leaf entry count %d outside (0,%d]", n, MaxLeafEntries)
		}
	}
	// Internal pages only reference children and stay within the fanout cap.
	for _, page := range built.Internal {
		if page.Manifest.Kind != KindInternal || len(page.Manifest.Entries) != 0 {
			t.Fatalf("non-internal page in Internal: %+v", page.Manifest.Kind)
		}
		if len(page.Manifest.Pages) == 0 || len(page.Manifest.Pages) > MaxInternalChildren {
			t.Fatalf("internal page child count %d outside bounds", len(page.Manifest.Pages))
		}
	}

	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h, err := PersistAll(ctx, st, built)
	if err != nil {
		t.Fatal(err)
	}
	root, err := Load(ctx, st, h)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Entries(ctx, st, root)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, sortedCopy(entries)) {
		t.Fatalf("tree entries mismatch: got %d want %d", len(got), len(entries))
	}
	// Single-path lookup walks internal pages + one leaf.
	cs := &countingStore{Store: st}
	target := sortedCopy(entries)[len(entries)/2]
	cs.reset()
	e, leafHash, err := FindEntrySealed(ctx, cs, root, target.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e == nil || e.Path != target.Path || leafHash == "" {
		t.Fatalf("FindEntrySealed = %+v hash=%q", e, leafHash)
	}
	if cs.total() != maxTreeDepthBuilt(built) {
		t.Fatalf("lookup loaded %d objects, want %d (internal path + leaf): %v", cs.total(), maxTreeDepthBuilt(built), cs.gets)
	}
	// Prefix walk returns the same subset as a linear filter.
	prefix := "src/pkg001/"
	walked, err := WalkPrefixSealed(ctx, st, root, prefix, nil)
	if err != nil {
		t.Fatal(err)
	}
	var want []Entry
	for _, e := range sortedCopy(entries) {
		if strings.HasPrefix(e.Path, prefix) {
			want = append(want, e)
		}
	}
	if !reflect.DeepEqual(walked, want) {
		t.Fatalf("prefix walk got %d want %d", len(walked), len(want))
	}
	// Changing one file rewrites at most one leaf and the internal path to root.
	mod := append([]Entry(nil), entries...)
	mod[6000].FileHash = "deadbeef"
	next, err := BuildIncrementalWithCipher(mod, built, nil)
	if err != nil {
		t.Fatal(err)
	}
	reusedInternal := 0
	firstInternals := map[string]bool{}
	for _, p := range built.Internal {
		firstInternals[p.Hash] = true
	}
	for _, p := range next.Internal {
		if firstInternals[p.Hash] {
			reusedInternal++
		}
	}
	if reusedInternal == 0 {
		t.Fatal("expected unchanged internal pages to be reused")
	}
	if len(next.Leaves) != len(built.Leaves) {
		t.Fatalf("leaf count changed: %d -> %d", len(built.Leaves), len(next.Leaves))
	}
	reusedLeaves := 0
	firstLeaves := map[string]bool{}
	for _, l := range built.Leaves {
		firstLeaves[l.Hash] = true
	}
	for _, l := range next.Leaves {
		if firstLeaves[l.Hash] {
			reusedLeaves++
		}
	}
	if len(next.Leaves)-reusedLeaves > 2 {
		t.Fatalf("one-file change rewrote %d leaves", len(next.Leaves)-reusedLeaves)
	}
}
