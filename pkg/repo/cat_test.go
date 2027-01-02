package repo

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func TestCatReadsCommitContentsAndErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.txt", []byte("one\n"))
	writeFile(t, dir, "README.md", []byte("# readme\n"))
	commit1 := mustCommit(t, r, "first")
	if _, err := r.CreateTag(ctx, "v1", "HEAD", false); err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if _, err := r.NewWorktree(ctx, "old", commit1[:12], view.FullSpec()); err != nil {
		t.Fatalf("Fork old: %v", err)
	}

	writeFile(t, dir, "src/a.txt", []byte("two\n"))
	mustCommit(t, r, "second")

	var buf bytes.Buffer
	if err := r.Cat(ctx, "", "src/a.txt", &buf); err != nil {
		t.Fatalf("Cat HEAD: %v", err)
	}
	if buf.String() != "two\n" {
		t.Fatalf("Cat HEAD = %q, want %q", buf.String(), "two\n")
	}

	buf.Reset()
	if err := r.Cat(ctx, "v1", "src/a.txt", &buf); err != nil {
		t.Fatalf("Cat tag v1: %v", err)
	}
	if buf.String() != "one\n" {
		t.Fatalf("Cat v1 = %q, want %q", buf.String(), "one\n")
	}

	buf.Reset()
	if err := r.Cat(ctx, commit1[:12], "src/a.txt", &buf); err != nil {
		t.Fatalf("Cat short hash: %v", err)
	}
	if buf.String() != "one\n" {
		t.Fatalf("Cat short hash = %q, want %q", buf.String(), "one\n")
	}

	buf.Reset()
	if err := r.Cat(ctx, "old", "src/a.txt", &buf); err != nil {
		t.Fatalf("Cat branch old: %v", err)
	}
	if buf.String() != "one\n" {
		t.Fatalf("Cat branch old = %q, want %q", buf.String(), "one\n")
	}

	buf.Reset()
	if err := r.Cat(ctx, "HEAD", "missing.txt", &buf); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Cat missing err = %v, want ErrNotFound", err)
	}

	buf.Reset()
	if err := r.Cat(ctx, "HEAD", "src", &buf); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("Cat directory err = %v, want directory error", err)
	}

	if err := os.Symlink("src/a.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, r, "add symlink")
	buf.Reset()
	if err := r.Cat(ctx, "HEAD", "link.txt", &buf); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Cat symlink err = %v, want symlink error", err)
	}
}

func TestCatSparseRemoteFileDoesNotMaterialize(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "origin")

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("remote-payload!"), 10000)
	writeFile(t, aliceDir, "src/a.txt", []byte("local\n"))
	writeFile(t, aliceDir, "data/big.bin", payload)
	mustCommit(t, alice, "base")
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}
	_ = alice.Close()

	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.ViewSpec{Include: []string{"src/**"}}, "", false, false)
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	defer bob.Close()

	if _, err := os.Stat(filepath.Join(bobDir, "data/big.bin")); !os.IsNotExist(err) {
		t.Fatalf("data/big.bin should not be materialized in sparse clone (err=%v)", err)
	}
	var buf bytes.Buffer
	if err := bob.Cat(ctx, "HEAD", "data/big.bin", &buf); err != nil {
		t.Fatalf("Cat sparse remote file: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("Cat remote bytes mismatch: got %d bytes, want %d", buf.Len(), len(payload))
	}
	if _, err := os.Stat(filepath.Join(bobDir, "data/big.bin")); !os.IsNotExist(err) {
		t.Fatalf("Cat must not materialize data/big.bin (err=%v)", err)
	}
}

func TestLogFilterRefAndPath(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("a1\n"))
	writeFile(t, dir, "src/x.go", []byte("x1\n"))
	commit1 := mustCommit(t, r, "first")
	writeFile(t, dir, "b.txt", []byte("b1\n"))
	mustCommit(t, r, "second")
	writeFile(t, dir, "a.txt", []byte("a2\n"))
	mustCommit(t, r, "third")
	writeFile(t, dir, "src/x.go", []byte("x2\n"))
	mustCommit(t, r, "fourth")

	messages := func(entries []LogEntry) []string {
		var out []string
		for _, e := range entries {
			out = append(out, e.Message)
		}
		return out
	}

	all, err := r.LogWithFilter(ctx, LogOptions{})
	if err != nil {
		t.Fatalf("LogWithFilter all: %v", err)
	}
	if len(all) != 5 {
		t.Fatalf("all log len = %d, want 5 (%v)", len(all), messages(all))
	}

	fromCommit, err := r.LogWithFilter(ctx, LogOptions{Ref: commit1[:12]})
	if err != nil {
		t.Fatalf("LogWithFilter ref: %v", err)
	}
	if got := strings.Join(messages(fromCommit), ","); got != "first,initial commit" {
		t.Fatalf("ref filter messages = %q, want %q", got, "first,initial commit")
	}

	byPath, err := r.LogWithFilter(ctx, LogOptions{Path: "a.txt"})
	if err != nil {
		t.Fatalf("LogWithFilter path: %v", err)
	}
	if got := strings.Join(messages(byPath), ","); got != "third,first" {
		t.Fatalf("a.txt filter messages = %q, want %q", got, "third,first")
	}

	byDir, err := r.LogWithFilter(ctx, LogOptions{Path: "src/"})
	if err != nil {
		t.Fatalf("LogWithFilter dir: %v", err)
	}
	if got := strings.Join(messages(byDir), ","); got != "fourth,first" {
		t.Fatalf("src/ filter messages = %q, want %q", got, "fourth,first")
	}

	limited, err := r.LogWithFilter(ctx, LogOptions{Limit: 1, Path: "a.txt"})
	if err != nil {
		t.Fatalf("LogWithFilter limit: %v", err)
	}
	if got := strings.Join(messages(limited), ","); got != "third" {
		t.Fatalf("limited filter messages = %q, want %q", got, "third")
	}

	none, err := r.LogWithFilter(ctx, LogOptions{Path: "does-not-exist.txt"})
	if err != nil {
		t.Fatalf("LogWithFilter missing path: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("missing path log len = %d, want 0 (%v)", len(none), messages(none))
	}
}
