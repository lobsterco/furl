package gitbridge

import (
	"context"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
)

func TestImportWritesUniqueFileContentRecordsAcrossCommitsAndBranches(t *testing.T) {
	ctx := context.Background()
	gitDir := t.TempDir()
	gitExec(t, gitDir, nil, "init", "-b", "main")
	writeTestFile(t, gitDir, "shared.txt", []byte("shared-content\n"), 0o644)
	writeTestFile(t, gitDir, "main-only.txt", []byte("main-v1\n"), 0o644)
	gitExec(t, gitDir, nil, "add", "-A")
	gitExec(t, gitDir, nil, "commit", "-m", "base")

	gitExec(t, gitDir, nil, "checkout", "-b", "feat")
	writeTestFile(t, gitDir, "feat-copy.txt", []byte("shared-content\n"), 0o644)
	writeTestFile(t, gitDir, "feat-only.txt", []byte("feat\n"), 0o644)
	gitExec(t, gitDir, nil, "add", "-A")
	gitExec(t, gitDir, nil, "commit", "-m", "feat")

	gitExec(t, gitDir, nil, "checkout", "main")
	writeTestFile(t, gitDir, "main-only.txt", []byte("main-v2\n"), 0o644)
	gitExec(t, gitDir, nil, "add", "-A")
	gitExec(t, gitDir, nil, "commit", "-m", "main v2")

	furlDir := t.TempDir()
	r, err := repo.Init(furlDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	rep, err := Import(ctx, r, ImportOptions{
		GitDir:         gitDir,
		SkipSubmodules: true,
		Materialize:    false,
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if rep.CommitsImported != 3 {
		t.Fatalf("commits imported = %d, want 3", rep.CommitsImported)
	}

	// Unique non-empty file contents across every commit/branch: shared,
	// main-v1, main-v2, feat = 4 (feat-copy reuses shared content).
	const wantRecords = 4
	infos, err := r.Local.List(ctx, manifest.FileContentKeyPrefix)
	if err != nil {
		t.Fatalf("list file records: %v", err)
	}
	if len(infos) != wantRecords {
		t.Fatalf("file-content records = %d (%v), want %d", len(infos), infos, wantRecords)
	}
	for _, info := range infos {
		if len(info.Key) <= len(manifest.FileContentKeyPrefix)+len(".flc") ||
			info.Key[:len(manifest.FileContentKeyPrefix)] != manifest.FileContentKeyPrefix ||
			info.Key[len(info.Key)-len(".flc"):] != ".flc" {
			t.Fatalf("unexpected record key %q", info.Key)
		}
		h := info.Key[len(manifest.FileContentKeyPrefix) : len(info.Key)-4]
		fc, rerr := manifest.ReadFileContentSealed(ctx, r.Content, h, nil)
		if rerr != nil {
			t.Fatalf("read record %s: %v", h, rerr)
		}
		if len(fc.Chunks) == 0 {
			t.Fatalf("record %s has no chunks", h)
		}
	}
	chk, err := r.Check(ctx, repo.CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("check after import: rep=%+v err=%v", chk, err)
	}

	// Incremental import of one new commit writes exactly its new content.
	writeTestFile(t, gitDir, "new.txt", []byte("brand-new\n"), 0o644)
	gitExec(t, gitDir, nil, "add", "new.txt")
	gitExec(t, gitDir, nil, "commit", "-m", "new file")
	rep2, err := Import(ctx, r, ImportOptions{
		GitDir:         gitDir,
		SkipSubmodules: true,
		Materialize:    false,
		Incremental:    true,
	})
	if err != nil {
		t.Fatalf("incremental Import: %v", err)
	}
	if rep2.CommitsImported != 1 {
		t.Fatalf("incremental commits imported = %d, want 1", rep2.CommitsImported)
	}
	infos2, err := r.Local.List(ctx, manifest.FileContentKeyPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos2) != wantRecords+1 {
		t.Fatalf("file-content records after incremental import = %d, want %d", len(infos2), wantRecords+1)
	}
	chk, err = r.Check(ctx, repo.CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("check after incremental import: rep=%+v err=%v", chk, err)
	}
}
