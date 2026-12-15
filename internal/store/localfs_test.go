package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLocalFSPrefixScopedList(t *testing.T) {
	ctx := context.Background()
	lf, err := NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{
		"packs/a.pack",
		"packs/sub/b.pack",
		"refs/branches/main",
		"refs/tags/v1",
		"indexes/x.idx",
		"config.json",
	} {
		if _, err := lf.PutIfAbsent(ctx, k, strings.NewReader(k)); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		prefix string
		want   []string
	}{
		{"packs/", []string{"packs/a.pack", "packs/sub/b.pack"}},
		{"packs/a", []string{"packs/a.pack"}},
		{"refs/branches/", []string{"refs/branches/main"}},
		{"indexes/", []string{"indexes/x.idx"}},
		{"missing/dir/", nil},
	}
	for _, tc := range cases {
		got, err := lf.List(ctx, tc.prefix)
		if err != nil {
			t.Fatalf("List(%q): %v", tc.prefix, err)
		}
		var keys []string
		for _, info := range got {
			keys = append(keys, info.Key)
		}
		if strings.Join(keys, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("List(%q) = %v, want %v", tc.prefix, keys, tc.want)
		}
	}
}

func TestLocalFSStaleLockFileDoesNotDeadlock(t *testing.T) {
	root := t.TempDir()
	locks := filepath.Join(root, ".locks")
	if err := os.MkdirAll(locks, 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulate a lock file left behind by a crashed process.
	if err := os.WriteFile(filepath.Join(locks, "global.lock"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	lf, err := NewLocalFS(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := lf.PutIfAbsent(ctx, "refs/branches/main", strings.NewReader("ok")); err != nil {
		t.Fatalf("PutIfAbsent with stale lock file: %v", err)
	}
}

func TestLocalFSConcurrentCASAcrossInstances(t *testing.T) {
	root := t.TempDir()
	a, err := NewLocalFS(root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewLocalFS(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := "refs/branches/race"
	tag, err := a.PutIfAbsent(ctx, key, strings.NewReader("seed"))
	if err != nil {
		t.Fatal(err)
	}

	stores := []*LocalFS{a, b}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		wins    int
		losers  int
		unknown []error
	)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := stores[i%2].CompareAndSwap(ctx, key, tag, strings.NewReader("winner"))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrPreconditionFailed):
				losers++
			default:
				unknown = append(unknown, err)
			}
		}(i)
	}
	wg.Wait()
	if len(unknown) > 0 {
		t.Fatalf("unexpected errors: %v", unknown)
	}
	if wins != 1 || losers != 15 {
		t.Fatalf("want exactly 1 winner and 15 losers, got %d/%d", wins, losers)
	}
}
