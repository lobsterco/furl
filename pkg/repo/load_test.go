package repo

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

func loadTestRepoEnvInt(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func loadTestRepoBytes(n int) []byte {
	b := make([]byte, n)
	var x uint64 = 0x9e3779b97f4a7c15
	for i := range b {
		x ^= x << 7
		x ^= x >> 9
		x ^= x << 8
		b[i] = byte(x)
	}
	return b
}

func loadTestRepoWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func loadTestRepoStorageBreakdown(t *testing.T, ctx context.Context, st store.Store) (int64, map[string]string) {
	t.Helper()
	infos, err := st.List(ctx, "")
	if err != nil {
		t.Fatalf("storage List: %v", err)
	}
	type agg struct {
		count int
		bytes int64
	}
	byPrefix := map[string]*agg{}
	var total int64
	for _, info := range infos {
		prefix := info.Key
		if i := strings.IndexByte(prefix, '/'); i >= 0 {
			prefix = prefix[:i+1]
		}
		a := byPrefix[prefix]
		if a == nil {
			a = &agg{}
			byPrefix[prefix] = a
		}
		a.count++
		a.bytes += info.Size
		total += info.Size
	}
	out := make(map[string]string, len(byPrefix))
	for prefix, a := range byPrefix {
		out[prefix] = fmt.Sprintf("%d objs / %s", a.count, formatLoadTestBytes(a.bytes))
	}
	return total, out
}

func formatLoadTestBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// TestRepoCoreLoad is an opt-in stress test for the core furl repo engine:
// scan/commit, push, clone, pull, tree, log, status, diff, and cat over a
// synthetic massive repo with many small files, multiple large files, and
// incremental commits. Locally it uses storetest's file:// temp store; set
// FURL_TEST_STORE_URI (+ optional FURL_TEST_STORE_ENDPOINT /
// FURL_TEST_STORE_REGION) to run the same load test against S3, R2, or GCS.
// Enable with FURL_LOAD_TEST=1.
//
// Size knobs (all optional):
//
//	FURL_LOAD_FILES       small files (default 20000)
//	FURL_LOAD_DIRS        directories for small files (default 200)
//	FURL_LOAD_COMMITS     incremental commits before push (default 20)
//	FURL_LOAD_LARGE_MB    initial large file MiB (default 32)
//	FURL_LOAD_MEDIUM_MB   second file MiB (default 8)
func TestRepoCoreLoad(t *testing.T) {
	if strings.TrimSpace(os.Getenv("FURL_LOAD_TEST")) == "" {
		t.Skip("set FURL_LOAD_TEST=1 to run core repo load test")
	}
	ctx := context.Background()
	smallFiles := loadTestRepoEnvInt("FURL_LOAD_FILES", 20000)
	dirCount := loadTestRepoEnvInt("FURL_LOAD_DIRS", 200)
	commitCount := loadTestRepoEnvInt("FURL_LOAD_COMMITS", 20)
	largeMB := loadTestRepoEnvInt("FURL_LOAD_LARGE_MB", 32)
	mediumMB := loadTestRepoEnvInt("FURL_LOAD_MEDIUM_MB", 8)
	if dirCount <= 0 {
		dirCount = 1
	}
	prov := storetest.AcquireOrLocal(t)
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	cloneDir := filepath.Join(root, "clone")
	buildStart := time.Now()

	r, err := Init(srcDir, prov.URI, prov.Endpoint, prov.PathStyle)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = r.Close() }()

	for i := 0; i < smallFiles; i++ {
		d := i % dirCount
		p := filepath.Join(srcDir, "data", fmt.Sprintf("d%04d", d), fmt.Sprintf("file%06d.txt", i))
		loadTestRepoWrite(t, p, []byte(fmt.Sprintf("core load small file %d in dir %d\n", i, d)))
	}
	var largeSize, mediumSize int64
	if largeMB > 0 {
		largeSize = int64(largeMB) << 20
		loadTestRepoWrite(t, filepath.Join(srcDir, "large-checkpoint.bin"), loadTestRepoBytes(int(largeSize)))
	}
	if mediumMB > 0 {
		mediumSize = int64(mediumMB) << 20
		loadTestRepoWrite(t, filepath.Join(srcDir, "data", "medium.txt"), loadTestRepoBytes(int(mediumSize)))
	}
	buildDur := time.Since(buildStart)
	t.Logf("fixture files written in %s (%s store): small_files=%d dirs=%d large=%dMiB medium=%dMiB commits=%d",
		buildDur.Round(time.Millisecond), prov.Kind, smallFiles, dirCount, largeMB, mediumMB, commitCount)

	stage := func(name string, fn func() error) time.Duration {
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		d := time.Since(start)
		t.Logf("%-24s %s", name, d.Round(time.Millisecond))
		return d
	}

	var initialCommit string
	stage("commit-initial", func() error {
		h, err := r.Commit(ctx, "initial massive tree", nil, false)
		initialCommit = h
		return err
	})
	// Exercise incremental commits with the stat cache warm on a huge tree.
	stage(fmt.Sprintf("commit-x%d", commitCount), func() error {
		for c := 0; c < commitCount; c++ {
			p := filepath.Join(srcDir, "data", fmt.Sprintf("d%04d", c%dirCount), fmt.Sprintf("file%06d.txt", c%maxInt(smallFiles, 1)))
			loadTestRepoWrite(t, p, []byte(fmt.Sprintf("incremental commit %d content %d\n", c, c)))
			if _, err := r.Commit(ctx, fmt.Sprintf("incremental commit %d", c), nil, false); err != nil {
				return err
			}
		}
		return nil
	})
	stage("push", func() error { return r.Push(ctx) })
	remoteSt := storetest.Open(t, ctx, prov)
	reportStorage := func(label string) {
		total, breakdown := loadTestRepoStorageBreakdown(t, ctx, remoteSt)
		keys := make([]string, 0, len(breakdown))
		for k := range breakdown {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+breakdown[k])
		}
		t.Logf("storage %-18s total=%s (%s)", label, formatLoadTestBytes(total), strings.Join(parts, ", "))
	}
	reportStorage("after-initial-push")

	var cloned *Repo
	stage("clone-full", func() error {
		var cerr error
		cloned, cerr = Clone(ctx, prov.URI, cloneDir, "main", view.FullSpec(), prov.Endpoint, prov.PathStyle, false)
		return cerr
	})
	if cloned != nil {
		defer func() { _ = cloned.Close() }()
	}
	if smallFiles > 0 {
		for _, idx := range []int{0, smallFiles / 2, smallFiles - 1} {
			d := idx % dirCount
			rel := filepath.Join("data", fmt.Sprintf("d%04d", d), fmt.Sprintf("file%06d.txt", idx))
			if _, err := os.Stat(filepath.Join(cloneDir, rel)); err != nil {
				t.Fatalf("clone missing %s: %v", rel, err)
			}
		}
	}
	if largeSize > 0 {
		if fi, err := os.Stat(filepath.Join(cloneDir, "large-checkpoint.bin")); err != nil || fi.Size() != largeSize {
			t.Fatalf("clone large file = %v err=%v, want size %d", fi, err, largeSize)
		}
	}
	if mediumSize > 0 {
		if fi, err := os.Stat(filepath.Join(cloneDir, "data", "medium.txt")); err != nil || fi.Size() != mediumSize {
			t.Fatalf("clone medium file = %v err=%v, want size %d", fi, err, mediumSize)
		}
	}

	var treeEntries int
	if smallFiles > 0 {
		prefix := filepath.ToSlash(filepath.Join("data", fmt.Sprintf("d%04d", dirCount/2)))
		stage("tree-prefix", func() error {
			entries, err := cloned.Tree(ctx, "main", prefix)
			treeEntries = len(entries)
			return err
		})
		if treeEntries == 0 {
			t.Fatal("tree-prefix returned no entries")
		}
	}
	var logEntries int
	stage("log-50", func() error {
		entries, err := cloned.Log(ctx, 50)
		logEntries = len(entries)
		return err
	})
	if logEntries < minInt(commitCount+1, 50) {
		t.Fatalf("log entries = %d, want >= %d", logEntries, minInt(commitCount+1, 50))
	}
	stage("status-clean", func() error {
		st, err := cloned.Status(ctx)
		if err != nil {
			return err
		}
		if len(st.Changes) != 0 {
			return fmt.Errorf("clean clone has %d status changes", len(st.Changes))
		}
		return nil
	})
	if largeSize > 0 {
		stage("cat-large", func() error {
			return cloned.Cat(ctx, "main", "large-checkpoint.bin", io.Discard)
		})
	}
	if mediumSize > 0 {
		stage("cat-medium", func() error {
			return cloned.Cat(ctx, "main", "data/medium.txt", io.Discard)
		})
	}

	// Incremental change/push/pull/diff: modify 100 small files and overwrite
	// the large checkpoint so chunking, upload, fast-forward, and semantic diff
	// all operate on a real large-file delta.
	beforeCommit, err := cloned.ResolveRef(ctx, "HEAD")
	if err != nil {
		t.Fatalf("ResolveRef: %v", err)
	}
	for i := 0; i < 100; i++ {
		p := filepath.Join(srcDir, "data", fmt.Sprintf("d%04d", i%dirCount), fmt.Sprintf("file%06d.txt", i))
		loadTestRepoWrite(t, p, []byte(fmt.Sprintf("changed for incremental load test %d\n", i)))
	}
	if largeSize > 0 {
		loadTestRepoWrite(t, filepath.Join(srcDir, "large-checkpoint.bin"), loadTestRepoBytes(int(largeSize)+4096))
	}
	var afterCommit string
	stage("commit-change", func() error {
		h, err := r.Commit(ctx, "change 100 small files and large checkpoint", nil, false)
		afterCommit = h
		return err
	})
	_ = beforeCommit
	stage("push-incremental", func() error { return r.Push(ctx) })
	reportStorage("after-incremental")
	stage("pull-incremental", func() error {
		_, err := cloned.Pull(ctx)
		return err
	})
	changedPath := filepath.Join(cloneDir, "data", "d0000", "file000000.txt")
	if got, err := os.ReadFile(changedPath); err != nil || !bytes.Contains(got, []byte("changed for incremental load test 0")) {
		t.Fatalf("pulled file content mismatch: %q err=%v", got, err)
	}
	var diffFiles int
	stage("diff-large-change", func() error {
		rep, err := cloned.Diff(ctx, DiffOptions{From: afterCommit, To: initialCommit, DisablePlugins: true})
		if err != nil {
			return err
		}
		diffFiles = len(rep.Files)
		return nil
	})
	if diffFiles == 0 {
		t.Fatal("diff reported no files")
	}
	t.Logf("summary: tree_entries=%d log_entries=%d diff_files=%d", treeEntries, logEntries, diffFiles)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
