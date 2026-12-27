package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
)

func TestTagPackRoundTripAndCAS(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	refZero := Ref{Snapshot: "snap-zero", Manifest: "man-zero"}
	refEpoch := Ref{Snapshot: "snap-epoch", Manifest: "man-epoch", UpdatedAt: time.Unix(0, 0).UTC(), UpdatedBy: "epoch"}
	etag, err := WriteTag(ctx, lf, "zero", refZero, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := PutTag(ctx, lf, "epoch", refEpoch, false); err != nil {
		t.Fatal(err)
	}
	if got, _, err := ReadTag(ctx, lf, "zero"); err != nil || got.Snapshot != "snap-zero" || !got.UpdatedAt.IsZero() {
		t.Fatalf("ReadTag zero = %+v err=%v", got, err)
	}
	if got, _, err := ReadTag(ctx, lf, "epoch"); err != nil || !got.UpdatedAt.Equal(refEpoch.UpdatedAt) || got.UpdatedBy != "epoch" {
		t.Fatalf("ReadTag epoch = %+v err=%v", got, err)
	}
	if _, _, err := ReadTag(ctx, lf, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ReadTag missing err = %v, want ErrNotFound", err)
	}
	if err := PutTag(ctx, lf, "zero", Ref{Snapshot: "dup"}, false); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("duplicate PutTag err = %v, want ErrAlreadyExists", err)
	}
	if err := DeleteTag(ctx, lf, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DeleteTag missing err = %v, want ErrNotFound", err)
	}

	// The pack is the only object under refs/ for tags.
	infos, err := lf.List(ctx, "refs/")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Key != TagPackKey {
		t.Fatalf("refs objects = %+v, want only %s", infos, TagPackKey)
	}

	// ReadTag's ETag is the pack ETag and gates WriteTag CAS.
	_, currentETag, err := ReadTag(ctx, lf, "zero")
	if err != nil {
		t.Fatal(err)
	}
	if currentETag == "" || currentETag == etag {
		t.Fatalf("pack etag after second write = %q, want non-empty and changed from %q", currentETag, etag)
	}
	if _, err := WriteTag(ctx, lf, "zero", Ref{Snapshot: "stale"}, "stale-etag"); !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("stale WriteTag err = %v, want ErrPreconditionFailed", err)
	}
	newETag, err := WriteTag(ctx, lf, "zero", Ref{Snapshot: "snap-updated"}, currentETag)
	if err != nil || newETag == "" || newETag == currentETag {
		t.Fatalf("CAS WriteTag etag=%q err=%v", newETag, err)
	}
	tags, err := ListTags(ctx, lf)
	if err != nil {
		t.Fatal(err)
	}
	if tags["zero"].Snapshot != "snap-updated" || tags["epoch"].Snapshot != "snap-epoch" {
		t.Fatalf("tags after update = %+v", tags)
	}
}

func TestTagPackIgnoresLooseRefs(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loose := Ref{Snapshot: "loose-snap", Manifest: "loose-man", UpdatedAt: time.Unix(42, 0).UTC(), UpdatedBy: "old"}
	raw, err := json.Marshal(loose)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lf.PutIfAbsent(ctx, "refs/tags/old", bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadTag(ctx, lf, "old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("loose-only tag should not be visible: %v", err)
	}
	tags, err := ListTags(ctx, lf)
	if err != nil || len(tags) != 0 {
		t.Fatalf("ListTags with loose-only tag = %+v err=%v", tags, err)
	}
	newRef := Ref{Snapshot: "new-snap", UpdatedAt: time.Unix(43, 0).UTC()}
	if err := PutTag(ctx, lf, "new", newRef, false); err != nil {
		t.Fatal(err)
	}
	tags, err = ListTags(ctx, lf)
	if err != nil || len(tags) != 1 || tags["new"].Snapshot != newRef.Snapshot {
		t.Fatalf("ListTags after write = %+v err=%v", tags, err)
	}
	if _, _, err := lf.Get(ctx, "refs/tags/new"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("new tag unexpectedly written loose: %v", err)
	}
}

func TestTagPackRejectsUnsupportedVersion(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(tagPackWire{Version: TagPackVersion + 1, Tags: map[string]tagWire{}})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := compress(plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lf.PutIfAbsent(ctx, TagPackKey, bytes.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	if _, err := ListTags(ctx, lf); err == nil || !strings.Contains(err.Error(), "unsupported version") {
		t.Fatalf("ListTags unsupported pack err = %v", err)
	}
}

func TestTagPackConcurrentCASWriters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const writers = 64
	var wg sync.WaitGroup
	errCh := make(chan error, writers*2)
	for i := 0; i < writers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("t-%03d", i)
			ref := Ref{Snapshot: fmt.Sprintf("snap-%03d", i), UpdatedAt: time.Unix(int64(i), 0).UTC()}
			if err := PutTag(ctx, lf, name, ref, false); err != nil {
				errCh <- fmt.Errorf("PutTag(%s): %w", name, err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	tags, err := ListTags(ctx, lf)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != writers {
		t.Fatalf("tags = %d, want %d", len(tags), writers)
	}
	for i := 0; i < writers; i++ {
		name := fmt.Sprintf("t-%03d", i)
		if tags[name].Snapshot != fmt.Sprintf("snap-%03d", i) {
			t.Fatalf("tag %s = %+v", name, tags[name])
		}
	}

	// Create-only is atomic across concurrent writers for the same tag name.
	const racers = 32
	start := make(chan struct{})
	var wins atomic.Int32
	raceErrs := make(chan error, racers)
	for i := 0; i < racers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := PutTag(ctx, lf, "same", Ref{Snapshot: fmt.Sprintf("winner-%d", i)}, false)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, store.ErrAlreadyExists):
			default:
				raceErrs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(raceErrs)
	for err := range raceErrs {
		t.Fatalf("concurrent duplicate PutTag: %v", err)
	}
	if wins.Load() != 1 {
		t.Fatalf("same-tag create wins = %d, want 1", wins.Load())
	}
}

func TestCopyMissingTagsPreservesDestinationAndPacks(t *testing.T) {
	ctx := context.Background()
	src, _ := store.NewLocalFS(t.TempDir())
	dst, _ := store.NewLocalFS(t.TempDir())
	for _, tc := range []struct {
		name string
		ref  Ref
	}{
		{"v1", Ref{Snapshot: "src-v1"}},
		{"v2", Ref{Snapshot: "src-v2"}},
	} {
		if err := PutTag(ctx, src, tc.name, tc.ref, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := PutTag(ctx, dst, "v1", Ref{Snapshot: "dst-v1"}, false); err != nil {
		t.Fatal(err)
	}
	if err := CopyMissingTags(ctx, src, dst); err != nil {
		t.Fatal(err)
	}
	tags, err := ListTags(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 || tags["v1"].Snapshot != "dst-v1" || tags["v2"].Snapshot != "src-v2" {
		t.Fatalf("destination tags after copy = %+v", tags)
	}
	infos, err := dst.List(ctx, "refs/tags/")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 0 {
		t.Fatalf("destination wrote loose tag objects: %+v", infos)
	}
}
