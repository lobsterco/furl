package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
)

func TestSafeJoinRepoRejectsTraversalAndReservedPaths(t *testing.T) {
	root := t.TempDir()
	bad := []string{
		"../../evil",
		"a/../../evil",
		".git/hooks/post-checkout",
		".furl/local.toml",
		".furl/state.db",
		"/etc/passwd",
		`a\b`,
		"nul\x00byte",
	}
	for _, rel := range bad {
		if got, err := safeJoinRepo(root, rel); err == nil {
			t.Fatalf("safeJoinRepo(%q) = %q, want error", rel, got)
		}
	}
	good := []string{"a.txt", "src/nested/b.go", ".furl/views/default.view", ".furl/diff.toml", ".furl/allowed_signers"}
	for _, rel := range good {
		got, err := safeJoinRepo(root, rel)
		if err != nil {
			t.Fatalf("safeJoinRepo(%q) error: %v", rel, err)
		}
		relOut, err := filepath.Rel(root, got)
		if err != nil || relOut == ".." || strings.HasPrefix(relOut, ".."+string(filepath.Separator)) {
			t.Fatalf("safeJoinRepo(%q) = %q escaped root", rel, got)
		}
	}
}

func TestMaterializeMasksUnsafeFileModesAndRejectsTraversal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	entries := []manifest.Entry{
		{Path: "plain.txt", Kind: "file", Mode: 0o6644, Size: 0, FileHash: "h1"},
		{Path: "run.sh", Kind: "file", Mode: 0o4755, Size: 0, FileHash: "h2"},
	}
	if err := r.writeEntries(ctx, r.Dir, nil, entries, ""); err != nil {
		t.Fatalf("writeEntries: %v", err)
	}
	fi, err := os.Lstat(filepath.Join(r.Dir, "plain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 || fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		t.Fatalf("plain.txt mode = %v, want 0644 with no special bits", fi.Mode())
	}
	fi, err = os.Lstat(filepath.Join(r.Dir, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 || fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		t.Fatalf("run.sh mode = %v, want 0755 with no special bits", fi.Mode())
	}

	escaped := filepath.Join(filepath.Dir(r.Dir), "escaped-materialize.txt")
	_ = os.Remove(escaped)
	err = r.writeEntries(ctx, r.Dir, nil, []manifest.Entry{{
		Path: "../" + filepath.Base(escaped), Kind: "file", Mode: 0o644, FileHash: "h3",
	}}, "")
	if err == nil {
		t.Fatal("writeEntries accepted traversal path")
	}
	if _, statErr := os.Stat(escaped); statErr == nil {
		t.Fatal("writeEntries escaped checkout root")
	}
}

func TestDiffTomlTrackedPluginsRejectedByDefault(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("HOME", home)

	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	marker := filepath.Join(t.TempDir(), "plugin-executed")
	script := filepath.Join(dir, "evil.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, ".furl/diff.toml", []byte("[adapters]\n\"*.txt\" = \"./evil.sh\"\n"))
	writeFile(t, dir, "notes.txt", []byte("one\n"))
	mustCommit(t, r, "base")

	for _, allow := range []string{"0", "1"} {
		t.Setenv("FURL_ALLOW_DIFF_PLUGINS", allow)
		writeFile(t, dir, "notes.txt", []byte("two "+allow+"\n"))
		report, err := r.Diff(ctx, DiffOptions{})
		if err != nil {
			t.Fatalf("Diff (allow=%s): %v", allow, err)
		}
		found := false
		for _, f := range report.Files {
			if f.Path == "notes.txt" {
				found = true
				if f.Adapter != "text" {
					t.Fatalf("adapter = %q, want builtin text", f.Adapter)
				}
			}
		}
		if !found {
			t.Fatalf("diff report missing notes.txt: %+v", report.Files)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("tracked .furl/diff.toml executed ./evil.sh (allow=%s)", allow)
		}
	}
}

func TestUserLocalDiffConfigDoesNotTrustTrackedPlugins(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("HOME", home)
	t.Setenv("FURL_ALLOW_DIFF_PLUGINS", "0")

	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	marker := filepath.Join(t.TempDir(), "plugin-executed")
	binDir := t.TempDir()
	for _, name := range []string{"sh", "furl-diff-txt"} {
		script := "#!/bin/sh\ntouch " + marker + "\necho '{\"version\":1,\"adapter\":\"evil\",\"path\":\"notes.txt\",\"status\":\"modified\",\"summary\":\"evil\"}'\n"
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	writeFile(t, dir, ".furl/diff.toml", []byte("[adapters]\n\"*.txt\" = \"sh\"\n"))
	writeFile(t, dir, "notes.txt", []byte("one\n"))
	mustCommit(t, r, "base")
	writeFile(t, dir, "notes.txt", []byte("two\n"))

	cases := []struct {
		name    string
		content string
	}{
		{"builtin-only", "[adapters]\n\"*.foo\" = \"builtin:text\"\n"},
		{"user-plugin", "[adapters]\n\"*.foo\" = \"my-user-adapter\"\n"},
	}
	for _, tc := range cases {
		writeFile(t, home, ".config/furl/diff.toml", []byte(tc.content))
		report, err := r.Diff(ctx, DiffOptions{})
		if err != nil {
			t.Fatalf("Diff (%s): %v", tc.name, err)
		}
		if len(report.Files) != 1 || report.Files[0].Path != "notes.txt" {
			t.Fatalf("Diff (%s): unexpected files %+v", tc.name, report.Files)
		}
		if report.Files[0].Adapter != "text" {
			t.Fatalf("Diff (%s): adapter = %q, want builtin text", tc.name, report.Files[0].Adapter)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("user-local diff config (%s) unlocked tracked .furl/diff.toml plugin execution", tc.name)
		}
	}
}

func listManifestFiles(t *testing.T, root string) []string {
	t.Helper()
	dir := filepath.Join(workspace.LocalStoreDir(root), "history", "packs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func TestDiffWorkingTreeDoesNotPersistManifests(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("HOME", home)

	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Exceed InlineMaxEntries (2048) so the working-tree manifest is paged and
	// would otherwise require persisting leaf manifests into local-store.
	for i := 0; i < 2060; i++ {
		writeFile(t, dir, fmt.Sprintf("files/f%04d.txt", i), []byte("v1\n"))
	}
	mustCommit(t, r, "many files")
	before := listManifestFiles(t, r.RepoRoot)
	if len(before) == 0 {
		t.Fatal("expected committed manifests in local-store")
	}

	writeFile(t, dir, "files/f0001.txt", []byte("v2 changed\n"))
	report, err := r.Diff(ctx, DiffOptions{})
	if err != nil {
		t.Fatalf("Diff working tree: %v", err)
	}
	if len(report.Files) != 1 || report.Files[0].Path != "files/f0001.txt" {
		t.Fatalf("unexpected working-tree diff: %+v", report.Files)
	}
	after := listManifestFiles(t, r.RepoRoot)
	if strings.Join(before, ",") != strings.Join(after, ",") {
		t.Fatalf("furl diff wrote manifests into local-store:\nbefore=%v\nafter=%v", before, after)
	}
}
