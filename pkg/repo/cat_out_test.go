package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatToFilePreservesModeSymlinkAndAtomicFailure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "bin/run.sh", []byte("#!/bin/sh\necho v1\n"))
	if err := os.Chmod(filepath.Join(dir, "bin/run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "notes.txt", []byte("v1\n"))
	if err := os.Symlink("notes.txt", filepath.Join(dir, "latest")); err != nil {
		t.Fatal(err)
	}
	commit1 := mustCommit(t, r, "v1")

	writeFile(t, dir, "notes.txt", []byte("v2\n"))
	mustCommit(t, r, "v2")

	outDir := t.TempDir()

	// Regular file from an older commit, preserving executable mode and
	// creating missing parent directories.
	outScript := filepath.Join(outDir, "nested", "run.sh")
	if err := r.CatToFile(ctx, commit1, "bin/run.sh", outScript); err != nil {
		t.Fatalf("CatToFile script: %v", err)
	}
	if got, _ := os.ReadFile(outScript); string(got) != "#!/bin/sh\necho v1\n" {
		t.Fatalf("script content = %q", got)
	}
	fi, err := os.Stat(outScript)
	if err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("script mode not preserved: %v err=%v", fi.Mode(), err)
	}

	// Overwriting an existing file is atomic and leaves no temp files behind.
	outNotes := filepath.Join(outDir, "notes.txt")
	if err := os.WriteFile(outNotes, []byte(strings.Repeat("old", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.CatToFile(ctx, "HEAD", "notes.txt", outNotes); err != nil {
		t.Fatalf("CatToFile notes: %v", err)
	}
	if got, _ := os.ReadFile(outNotes); string(got) != "v2\n" {
		t.Fatalf("notes content = %q", got)
	}
	if fi, err := os.Stat(outNotes); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("overwritten file mode = %v err=%v, want 0644", fi.Mode(), err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".furl-cat-") {
			t.Fatalf("leftover temp file %q", e.Name())
		}
	}

	// Symlink target is preserved, replacing an existing regular file.
	outLink := filepath.Join(outDir, "latest")
	if err := os.WriteFile(outLink, []byte("regular"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.CatToFile(ctx, commit1, "latest", outLink); err != nil {
		t.Fatalf("CatToFile symlink: %v", err)
	}
	target, err := os.Readlink(outLink)
	if err != nil || target != "notes.txt" {
		t.Fatalf("symlink target = %q err=%v", target, err)
	}
	entries, err = os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".furl-cat-") {
			t.Fatalf("leftover temp file after symlink output %q", e.Name())
		}
	}

	// A failed read must not truncate or replace the existing output file.
	precious := filepath.Join(outDir, "precious.txt")
	if err := os.WriteFile(precious, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.CatToFile(ctx, "HEAD", "does-not-exist.txt", precious); err == nil {
		t.Fatal("expected missing-path error")
	}
	if got, _ := os.ReadFile(precious); string(got) != "precious" {
		t.Fatalf("failed CatToFile clobbered output: %q", got)
	}

	// A directory target is refused before writing.
	if err := r.CatToFile(ctx, "HEAD", "notes.txt", outDir); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("expected directory target error, got %v", err)
	}
}
