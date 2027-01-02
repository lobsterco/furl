package repo

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/manifest"
)

func makeCommitChain(t *testing.T, r *Repo, commits int) []string {
	t.Helper()
	ctx := context.Background()
	baseCommit, err := manifest.ReadCommitSealed(ctx, r.Content, r.Info.Head, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	hashes := []string{r.Info.Head}
	prev := r.Info.Head
	prevCommit := baseCommit
	now := time.Now().UTC()
	for i := 1; i < commits; i++ {
		commit := manifest.Commit{
			Version:   1,
			Parents:   []string{prev},
			Manifest:  baseCommit.Manifest,
			CreatedAt: now.Add(time.Duration(i) * time.Second),
			Author:    "Test <t@example.com>",
			Message:   fmt.Sprintf("commit %03d", i),
			Ancestors: manifest.BuildAncestors(prev, prevCommit),
		}
		h, werr := manifest.WriteCommitSealed(ctx, r.Content, commit, r.Cipher)
		if werr != nil {
			t.Fatal(werr)
		}
		hashes = append(hashes, h)
		prev = h
		sc := commit
		prevCommit = &sc
	}
	r.Info.Head = prev
	if err := r.setLocalRef(ctx, "main", prev); err != nil {
		t.Fatal(err)
	}
	return hashes
}

func TestCommitLogChunksPaginationAndBackfillIdempotent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const commits = 120
	hashes := makeCommitChain(t, r, commits)

	rep, err := r.Backfill(ctx, BackfillOptions{Objects: []string{"logs"}})
	if err != nil {
		t.Fatalf("Backfill logs: %v", err)
	}
	if len(rep.Errors) != 0 || rep.LogsWritten != 3 || rep.LogsPresent != 0 {
		t.Fatalf("logs backfill report = %+v", rep)
	}
	var got []string
	anchor := hashes[len(hashes)-1]
	pages := 0
	for anchor != "" {
		pages++
		chunk, rerr := manifest.ReadCommitLogChunkSealed(ctx, r.Local, anchor, nil)
		if rerr != nil {
			t.Fatalf("ReadCommitLogChunkSealed(%s): %v", anchor, rerr)
		}
		if len(chunk.Entries) > manifest.CommitLogPageSize {
			t.Fatalf("page has %d entries > %d", len(chunk.Entries), manifest.CommitLogPageSize)
		}
		for _, e := range chunk.Entries {
			got = append(got, e.Hash)
		}
		anchor = chunk.Next
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3", pages)
	}
	if len(got) != commits {
		t.Fatalf("reconstructed %d commits, want %d", len(got), commits)
	}
	for i, h := range got {
		want := hashes[len(hashes)-1-i]
		if h != want {
			t.Fatalf("entry[%d] = %s, want %s", i, h, want)
		}
	}
	rep2, err := r.Backfill(ctx, BackfillOptions{Objects: []string{"logs"}})
	if err != nil {
		t.Fatalf("second logs backfill: %v", err)
	}
	if len(rep2.Errors) != 0 || rep2.LogsWritten != 0 || rep2.LogsPresent != 3 {
		t.Fatalf("idempotent logs backfill report = %+v", rep2)
	}
	// Building a single chunk from the tip yields the newest 50 commits.
	chunk, err := BuildCommitLogChunk(ctx, r.Local, hashes[len(hashes)-1], nil)
	if err != nil || len(chunk.Entries) != manifest.CommitLogPageSize || chunk.Next == "" {
		t.Fatalf("BuildCommitLogChunk = len %d next %q err=%v", len(chunk.Entries), chunk.Next, err)
	}
}

func TestBuildCommitLogChunkLegacyFallback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	base, err := manifest.ReadCommitSealed(ctx, r.Content, r.Info.Head, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	var hashes []string
	prev := r.Info.Head
	hashes = append(hashes, prev)
	for i := 1; i < 5; i++ {
		commit := manifest.Commit{Version: 1, Parents: []string{prev}, Manifest: base.Manifest, Author: "Legacy <l@example.com>", Message: fmt.Sprintf("legacy %d", i)}
		h, werr := manifest.WriteCommitSealed(ctx, r.Content, commit, r.Cipher)
		if werr != nil {
			t.Fatal(werr)
		}
		hashes = append(hashes, h)
		prev = h
	}
	tip := hashes[len(hashes)-1]
	// No embedded Ancestors and no sidecar -> sequential fallback.
	chunk, err := BuildCommitLogChunk(ctx, r.Content, tip, r.Cipher)
	if err != nil || len(chunk.Entries) != len(hashes) || chunk.Next != "" {
		t.Fatalf("legacy build = entries %d next %q err=%v", len(chunk.Entries), chunk.Next, err)
	}
	for i, e := range chunk.Entries {
		if e.Hash != hashes[len(hashes)-1-i] {
			t.Fatalf("legacy entry %d = %s, want %s", i, e.Hash, hashes[len(hashes)-1-i])
		}
	}
}
