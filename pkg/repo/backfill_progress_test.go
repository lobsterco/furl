package repo

import (
	"context"
	"testing"
)

func TestBackfillReportsProgress(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "file://"+t.TempDir(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	writeFile(t, dir, "a.txt", []byte("hello\n"))
	mustSnap(t, r, "one")
	writeFile(t, dir, "b.txt", []byte("world\n"))
	mustSnap(t, r, "two")

	var phases, labels []string
	done := map[string]bool{}
	pctx := WithProgress(ctx, func(ev ProgressEvent) {
		if ev.Phase != "backfill" {
			return
		}
		phases = append(phases, ev.Phase)
		labels = append(labels, ev.Label)
		if ev.Done {
			done[ev.Label] = true
		}
	})
	rep, err := r.Backfill(pctx, BackfillOptions{AllSnapshots: true, Objects: []string{"dirs"}})
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Snapshots < 2 {
		t.Fatalf("snapshots = %d, want >= 2", rep.Snapshots)
	}
	if len(phases) == 0 {
		t.Fatal("Backfill emitted no progress events")
	}
	for _, label := range []string{"snapshots", "manifests"} {
		if !done[label] {
			t.Fatalf("progress for %q never completed: labels=%v", label, labels)
		}
	}
}
