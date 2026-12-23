package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchBranchFilterAdvancesCursorPastSkippedEvents(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	base := time.Now().UTC().Add(-time.Minute)
	events := []Event{
		{Version: 1, ID: newEventID(base), Type: "push", Branch: "main", After: "a1", Message: "one", Timestamp: base},
		{Version: 1, ID: newEventID(base.Add(time.Second)), Type: "push", Branch: "exp/a", After: "a2", Message: "two", Timestamp: base.Add(time.Second)},
		{Version: 1, ID: newEventID(base.Add(2 * time.Second)), Type: "push", Branch: "main", After: "a3", Message: "three", Timestamp: base.Add(2 * time.Second)},
		{Version: 1, ID: newEventID(base.Add(3 * time.Second)), Type: "push", Branch: "release/v1", After: "a4", Message: "four", Timestamp: base.Add(3 * time.Second)},
	}
	for _, ev := range events {
		if err := r.writeEvent(ctx, r.Remote, ev); err != nil {
			t.Fatal(err)
		}
	}

	// Single glob filter: only exp/a is delivered, but the cursor advances past
	// the trailing skipped events so watchers never re-scan them forever.
	cursorFile := filepath.Join(t.TempDir(), "watch.cursor.json")
	got, cur, err := r.PollEvents(ctx, WatchOptions{
		CursorFile: cursorFile,
		Branches:   []string{"exp/*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Message != "two" {
		t.Fatalf("filtered poll = %+v, want only exp/a event", got)
	}
	if cur.Watermark != events[len(events)-1].ID {
		t.Fatalf("watermark = %q, want %q (highest skipped event)", cur.Watermark, events[len(events)-1].ID)
	}

	again, _, err := r.PollEvents(ctx, WatchOptions{
		CursorFile: cursorFile,
		Branches:   []string{"exp/*"},
	})
	if err != nil || len(again) != 0 {
		t.Fatalf("second filtered poll = %+v err=%v, want 0 events", again, err)
	}
	unfiltered, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile})
	if err != nil || len(unfiltered) != 0 {
		t.Fatalf("unfiltered follow-up poll = %+v err=%v, want 0 events (skipped events must stay skipped)", unfiltered, err)
	}

	// Multiple branch patterns are OR-ed.
	multiCursor := filepath.Join(t.TempDir(), "watch.multi.json")
	gotMulti, _, err := r.PollEvents(ctx, WatchOptions{
		CursorFile: multiCursor,
		Branches:   []string{"main", "release/*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotMulti) != 3 {
		t.Fatalf("multi-branch poll = %+v, want 3 events", gotMulti)
	}
	for _, ev := range gotMulti {
		if ev.Branch != "main" && ev.Branch != "release/v1" {
			t.Fatalf("unexpected branch %q in multi-branch poll", ev.Branch)
		}
	}

	// A pattern that matches nothing still advances the cursor past all events.
	noMatchCursor := filepath.Join(t.TempDir(), "watch.nomatch.json")
	noMatch, curNoMatch, err := r.PollEvents(ctx, WatchOptions{
		CursorFile: noMatchCursor,
		Branches:   []string{"does-not-exist"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(noMatch) != 0 || curNoMatch.Watermark != events[len(events)-1].ID {
		t.Fatalf("no-match poll = %+v watermark=%q, want 0 events and watermark %q", noMatch, curNoMatch.Watermark, events[len(events)-1].ID)
	}
	noMatchFollowUp, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: noMatchCursor})
	if err != nil || len(noMatchFollowUp) != 0 {
		t.Fatalf("follow-up poll after no-match filter = %+v err=%v, want 0 events", noMatchFollowUp, err)
	}
}

func TestWatchDeferredCursorCommit(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	base := time.Now().UTC().Add(-time.Minute)
	ev := Event{Version: 1, ID: newEventID(base), Type: "push", Branch: "main", After: "a1", Message: "one", Timestamp: base}
	if err := r.writeEvent(ctx, r.Remote, ev); err != nil {
		t.Fatal(err)
	}
	cursorFile := filepath.Join(t.TempDir(), "watch.deferred.json")

	got, cur, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile, DeferCursor: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != ev.ID {
		t.Fatalf("deferred poll = %+v, want event %s", got, ev.ID)
	}
	if _, err := os.Stat(cursorFile); !os.IsNotExist(err) {
		t.Fatalf("deferred poll persisted cursor file: err=%v", err)
	}
	// Re-polling before saving must redeliver the event (at-least-once until ack).
	redelivered, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile, DeferCursor: true})
	if err != nil || len(redelivered) != 1 || redelivered[0].ID != ev.ID {
		t.Fatalf("redelivery before ack = %+v err=%v", redelivered, err)
	}
	if err := r.SaveWatchCursorFor(cursorFile, "", cur); err != nil {
		t.Fatal(err)
	}
	after, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile, DeferCursor: true})
	if err != nil || len(after) != 0 {
		t.Fatalf("poll after cursor save = %+v err=%v, want 0 events", after, err)
	}
}

func TestSaveWatchCursorForNamedRemoteScoping(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir, "file://"+filepath.Join(t.TempDir(), "remote"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	backupCur := WatchCursor{Watermark: "20260101T000000.000Z_abcdef"}
	if err := r.SaveWatchCursorFor("", "backup", backupCur); err != nil {
		t.Fatal(err)
	}
	gotBackup, err := r.loadWatchCursorFor("", "backup")
	if err != nil || gotBackup.Watermark != backupCur.Watermark {
		t.Fatalf("load backup cursor = %+v err=%v", gotBackup, err)
	}
	gotOrig, err := r.loadWatchCursorFor("", r.defaultRemoteName())
	if err != nil || gotOrig.Watermark != "" {
		t.Fatalf("default cursor affected by backup save: %+v err=%v", gotOrig, err)
	}

	defaultCur := WatchCursor{Watermark: "20260101T000001.000Z_123456"}
	if err := r.SaveWatchCursorFor("", "", defaultCur); err != nil {
		t.Fatal(err)
	}
	gotDefault, err := r.loadWatchCursorFor("", r.defaultRemoteName())
	if err != nil || gotDefault.Watermark != defaultCur.Watermark {
		t.Fatalf("load default cursor = %+v err=%v", gotDefault, err)
	}
	aliasCur := WatchCursor{Watermark: "20260101T000002.000Z_654321"}
	if err := r.SaveWatchCursorFor("", "remote", aliasCur); err != nil {
		t.Fatal(err)
	}
	gotAlias, err := r.loadWatchCursorFor("", r.defaultRemoteName())
	if err != nil || gotAlias.Watermark != aliasCur.Watermark {
		t.Fatalf("load alias default cursor = %+v err=%v", gotAlias, err)
	}
}

func TestWatchDeferredCursorSince(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	base := time.Now().UTC().Add(-time.Minute)
	e1 := Event{Version: 1, ID: newEventID(base), Type: "push", Branch: "main", After: "a1", Message: "one", Timestamp: base}
	e2 := Event{Version: 1, ID: newEventID(base.Add(time.Second)), Type: "push", Branch: "main", After: "a2", Message: "two", Timestamp: base.Add(time.Second)}
	for _, ev := range []Event{e1, e2} {
		if err := r.writeEvent(ctx, r.Remote, ev); err != nil {
			t.Fatal(err)
		}
	}
	cursorFile := filepath.Join(t.TempDir(), "watch.since.json")
	got, cur, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile, Since: e1.ID, DeferCursor: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != e2.ID {
		t.Fatalf("deferred --since poll = %+v, want only %s", got, e2.ID)
	}
	if cur.Watermark != e2.ID {
		t.Fatalf("watermark = %q, want %q", cur.Watermark, e2.ID)
	}
	if _, err := os.Stat(cursorFile); !os.IsNotExist(err) {
		t.Fatalf("deferred --since poll persisted cursor: err=%v", err)
	}
	// Explicit --since still applies until an acknowledged cursor is saved.
	again, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile, Since: e1.ID, DeferCursor: true})
	if err != nil || len(again) != 1 || again[0].ID != e2.ID {
		t.Fatalf("deferred --since redelivery = %+v err=%v", again, err)
	}
	if err := r.SaveWatchCursorFor(cursorFile, "", cur); err != nil {
		t.Fatal(err)
	}
	after, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile, Since: e1.ID, DeferCursor: true})
	if err != nil || len(after) != 0 {
		t.Fatalf("poll after --since cursor ack = %+v err=%v", after, err)
	}
}
