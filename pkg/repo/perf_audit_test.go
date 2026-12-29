package repo

// Systematic core-scenario performance audit (opt-in: FURL_PERF=1).
//
// The audit wraps the remote base store with a counting wrapper so every
// logical repository operation reports wall time plus the physical object-store
// requests it issued (GET / range GET / PUT / LIST), transferred bytes, and
// heap allocations. It complements:
//
//   - scripts/bench-workloads (-ops -ops-cold): CLI subprocess wall/RSS vs Git
//   - pkg/repo load_scenarios_test.go (FURL_LOAD_TEST=1): round-trip budgets
//   - internal/perf: large-object and public-claim perf tests
//
// Run:
//
//	FURL_PERF=1 CGO_ENABLED=0 mise exec -- go test -count=1 -run TestPerfAuditCoreMatrix -v ./pkg/repo
//
// Knobs:
//
//	FURL_PERF_AUDIT_FILES       small files in the fixture (default 400)
//	FURL_PERF_AUDIT_LARGE_MB    large binary fixture size in MiB (default 8)
//	FURL_PERF_AUDIT_JSON        write the JSON row report to this path
//	FURL_PERF_AUDIT_BASELINE    compare against a previous JSON report
//	FURL_PERF_AUDIT_ONLY        comma-separated scenario prefix filter
//
// Every row is also logged as a stable pipe-delimited line:
//
//	PERF_AUDIT|<scenario>|<op>|wall_ms=..|gets=..|ranges=..|puts=..|lists=..|...
//
// The audit matrix and the recorded numbers live in docs/13-perf-audit.md.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func perfAuditEnabled(t *testing.T) {
	t.Helper()
	if strings.TrimSpace(os.Getenv("FURL_PERF")) == "" {
		t.Skip("set FURL_PERF=1 to run the performance audit matrix")
	}
}

func perfAuditEnvInt(name string, def int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n < 0 {
		return def
	}
	return n
}

// ---------------------------------------------------------------------------
// Counting remote store

type auditCounts struct {
	Gets        int
	Ranges      int
	Puts        int
	Lists       int
	Other       int
	GetBytes    int64
	RangeBytes  int64
	PutBytes    int64
	GetPrefixes map[string]int
	PutPrefixes map[string]int
	ListKeys    map[string]int
}

type auditStore struct {
	base store.Store

	mu sync.Mutex
	c  auditCounts
}

func newAuditStore(base store.Store) *auditStore {
	return &auditStore{base: base}
}

func (s *auditStore) Unwrap() store.Store { return s.base }

func (s *auditStore) Reset() {
	s.mu.Lock()
	s.c = auditCounts{}
	s.mu.Unlock()
}

func (s *auditStore) Snapshot() auditCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.c
	cp.GetPrefixes = cloneCountMap(s.c.GetPrefixes)
	cp.PutPrefixes = cloneCountMap(s.c.PutPrefixes)
	cp.ListKeys = cloneCountMap(s.c.ListKeys)
	return cp
}

func cloneCountMap(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func auditKeyPrefix(key string) string {
	if i := strings.IndexByte(key, '/'); i >= 0 {
		return key[:i+1]
	}
	return key
}

func (s *auditStore) add(kind int, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case 0:
		s.c.Gets++
		if s.c.GetPrefixes == nil {
			s.c.GetPrefixes = map[string]int{}
		}
		s.c.GetPrefixes[auditKeyPrefix(key)]++
	case 1:
		s.c.Ranges++
		if s.c.GetPrefixes == nil {
			s.c.GetPrefixes = map[string]int{}
		}
		s.c.GetPrefixes[auditKeyPrefix(key)]++
	case 2:
		s.c.Puts++
		if s.c.PutPrefixes == nil {
			s.c.PutPrefixes = map[string]int{}
		}
		s.c.PutPrefixes[auditKeyPrefix(key)]++
	case 3:
		s.c.Lists++
		if s.c.ListKeys == nil {
			s.c.ListKeys = map[string]int{}
		}
		s.c.ListKeys[key]++
	default:
		s.c.Other++
	}
}

func (s *auditStore) addBytes(kind int, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case 0:
		s.c.GetBytes += n
	case 1:
		s.c.RangeBytes += n
	case 2:
		s.c.PutBytes += n
	}
}

type auditReadCloser struct {
	rc   io.ReadCloser
	s    *auditStore
	kind int
	n    int64
}

func (a *auditReadCloser) Read(p []byte) (int, error) {
	n, err := a.rc.Read(p)
	a.n += int64(n)
	return n, err
}

func (a *auditReadCloser) Close() error {
	err := a.rc.Close()
	a.s.addBytes(a.kind, a.n)
	return err
}

type auditReader struct {
	r io.Reader
	s *auditStore
	n int64
}

func (a *auditReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	a.n += int64(n)
	a.s.addBytes(2, int64(n))
	return n, err
}

func (s *auditStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.add(0, key)
	rc, etag, err := s.base.Get(ctx, key)
	if err != nil {
		return nil, "", err
	}
	return &auditReadCloser{rc: rc, s: s, kind: 0}, etag, nil
}

func (s *auditStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.add(1, key)
	rc, err := s.base.GetRange(ctx, key, offset, length)
	if err != nil {
		return nil, err
	}
	return &auditReadCloser{rc: rc, s: s, kind: 1}, nil
}

func (s *auditStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	s.add(2, key)
	ar := &auditReader{r: r, s: s}
	etag, err := s.base.PutIfAbsent(ctx, key, ar)
	if err != nil {
		// Drain accounting for failed puts (bytes were attempted).
		s.addBytes(2, ar.n)
	}
	return etag, err
}

func (s *auditStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	s.add(4, key)
	return s.base.CompareAndSwap(ctx, key, expectedETag, r)
}

func (s *auditStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	s.add(3, prefix)
	return s.base.List(ctx, prefix)
}

func (s *auditStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	s.add(3, prefix)
	return s.base.ListAfter(ctx, prefix, startAfter)
}

func (s *auditStore) Delete(ctx context.Context, key string) error {
	s.add(4, key)
	return s.base.Delete(ctx, key)
}

func (s *auditStore) Has(key string) bool {
	if h, ok := s.base.(interface{ Has(string) bool }); ok {
		return h.Has(key)
	}
	return false
}

// ---------------------------------------------------------------------------
// Recorder and reporting

type perfAuditRow struct {
	Scenario   string  `json:"scenario"`
	Op         string  `json:"op"`
	WallMS     float64 `json:"wall_ms"`
	Gets       int     `json:"gets"`
	Ranges     int     `json:"ranges"`
	Puts       int     `json:"puts"`
	Lists      int     `json:"lists"`
	Other      int     `json:"other"`
	GetBytes   int64   `json:"get_bytes"`
	RangeBytes int64   `json:"range_bytes"`
	PutBytes   int64   `json:"put_bytes"`
	AllocMB    float64 `json:"alloc_mb"`
}

type perfAudit struct {
	t     *testing.T
	only  []string
	rows  []perfAuditRow
	start time.Time
}

func newPerfAudit(t *testing.T) *perfAudit {
	t.Helper()
	a := &perfAudit{t: t, start: time.Now()}
	if raw := strings.TrimSpace(os.Getenv("FURL_PERF_AUDIT_ONLY")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if p := strings.TrimSpace(part); p != "" {
				a.only = append(a.only, p)
			}
		}
	}
	t.Cleanup(a.finish)
	return a
}

func (a *perfAudit) skipScenario(name string) bool {
	if len(a.only) == 0 {
		return false
	}
	for _, p := range a.only {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

func (a *perfAudit) add(row perfAuditRow) {
	a.rows = append(a.rows, row)
	a.t.Logf("PERF_AUDIT|%s|%s|wall_ms=%.2f|gets=%d|ranges=%d|puts=%d|lists=%d|other=%d|get_bytes=%d|range_bytes=%d|put_bytes=%d|alloc_mb=%.2f",
		row.Scenario, row.Op, row.WallMS, row.Gets, row.Ranges, row.Puts, row.Lists, row.Other,
		row.GetBytes, row.RangeBytes, row.PutBytes, row.AllocMB)
}

func (a *perfAudit) measure(scenario, op string, st *auditStore, fn func() error) {
	a.t.Helper()
	if a.skipScenario(scenario) {
		return
	}
	if st != nil {
		st.Reset()
	}
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	start := time.Now()
	err := fn()
	wall := time.Since(start)
	runtime.ReadMemStats(&m1)
	if err != nil {
		a.t.Fatalf("%s/%s: %v", scenario, op, err)
	}
	a.record(scenario, op, st, wall, m1.TotalAlloc-m0.TotalAlloc)
}

// measureErr runs fn expecting an error matching want.
func (a *perfAudit) measureErr(scenario, op string, st *auditStore, want error, fn func() error) {
	a.t.Helper()
	if a.skipScenario(scenario) {
		return
	}
	if st != nil {
		st.Reset()
	}
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	start := time.Now()
	err := fn()
	wall := time.Since(start)
	runtime.ReadMemStats(&m1)
	if !errors.Is(err, want) {
		a.t.Fatalf("%s/%s: err = %v, want %v", scenario, op, err, want)
	}
	a.record(scenario, op, st, wall, m1.TotalAlloc-m0.TotalAlloc)
}

func (a *perfAudit) record(scenario, op string, st *auditStore, wall time.Duration, allocBytes uint64) {
	row := perfAuditRow{
		Scenario: scenario,
		Op:       op,
		WallMS:   float64(wall.Microseconds()) / 1000.0,
		AllocMB:  float64(allocBytes) / (1 << 20),
	}
	if st != nil {
		c := st.Snapshot()
		row.Gets, row.Ranges, row.Puts, row.Lists, row.Other = c.Gets, c.Ranges, c.Puts, c.Lists, c.Other
		row.GetBytes, row.RangeBytes, row.PutBytes = c.GetBytes, c.RangeBytes, c.PutBytes
	}
	a.add(row)
}

func (a *perfAudit) finish() {
	if len(a.rows) == 0 {
		return
	}
	total := time.Since(a.start)
	var ru syscall.Rusage
	rssMiB := 0.0
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		// ru_maxrss is bytes on Darwin and KiB on Linux.
		if runtime.GOOS == "darwin" {
			rssMiB = float64(ru.Maxrss) / (1 << 20)
		} else {
			rssMiB = float64(ru.Maxrss) / 1024.0
		}
	}
	a.t.Logf("PERF_AUDIT_RSS|peak_mib=%.1f|rows=%d|total_wall_s=%.1f", rssMiB, len(a.rows), total.Seconds())
	if path := strings.TrimSpace(os.Getenv("FURL_PERF_AUDIT_JSON")); path != "" {
		payload, err := json.MarshalIndent(struct {
			PeakRSSMiB float64        `json:"peak_rss_mib"`
			Rows       []perfAuditRow `json:"rows"`
		}{PeakRSSMiB: rssMiB, Rows: a.rows}, "", "  ")
		if err != nil {
			a.t.Fatalf("marshal audit report: %v", err)
		}
		if err := os.WriteFile(path, payload, 0o644); err != nil {
			a.t.Fatalf("write audit report %s: %v", path, err)
		}
		a.t.Logf("PERF_AUDIT_JSON|%s", path)
	}
	if basePath := strings.TrimSpace(os.Getenv("FURL_PERF_AUDIT_BASELINE")); basePath != "" {
		data, err := os.ReadFile(basePath)
		if err != nil {
			a.t.Logf("PERF_AUDIT_BASELINE|read error: %v", err)
			return
		}
		var base struct {
			Rows []perfAuditRow `json:"rows"`
		}
		if err := json.Unmarshal(data, &base); err != nil {
			a.t.Logf("PERF_AUDIT_BASELINE|parse error: %v", err)
			return
		}
		byOp := map[string]perfAuditRow{}
		for _, r := range base.Rows {
			byOp[r.Scenario+"|"+r.Op] = r
		}
		for _, r := range a.rows {
			b, ok := byOp[r.Scenario+"|"+r.Op]
			if !ok {
				continue
			}
			pct := 0.0
			if b.WallMS > 0.05 {
				pct = (r.WallMS - b.WallMS) / b.WallMS * 100
			}
			a.t.Logf("PERF_DELTA|%s|%s|base_ms=%.2f|new_ms=%.2f|delta_pct=%+.1f|base_gets=%d/%d/%d/%d|new_gets=%d/%d/%d/%d",
				r.Scenario, r.Op, b.WallMS, r.WallMS, pct,
				b.Gets, b.Ranges, b.Puts, b.Lists,
				r.Gets, r.Ranges, r.Puts, r.Lists)
		}
	}
}

// ---------------------------------------------------------------------------
// Fixtures and helpers

func auditRemoteDir(uri string) string {
	return strings.TrimPrefix(uri, "file://")
}

// attachAuditRemote replaces the repository's default remote with a history
// wrapper over a counting base store bound to the same file:// remote
// directory, so physical pack/index/chunk requests are all counted.
func attachAuditRemote(t *testing.T, r *Repo, remoteDir string) *auditStore {
	t.Helper()
	base, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatalf("open counting remote: %v", err)
	}
	au := newAuditStore(base)
	st := history.Wrap(au)
	if r.Cipher != nil {
		st.SetCipher(r.Cipher)
	}
	r.configureHistoryStore(st, true)
	r.Remote = st
	if r.Content != nil {
		r.Content.remote = st
	}
	r.remotesMu.Lock()
	r.remotes = map[string]store.Store{}
	r.remotesMu.Unlock()
	return au
}

// auditAddFile writes a small file under dir.
func auditWrite(t *testing.T, dir, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func auditCommit(t *testing.T, r *Repo, ctx context.Context, msg string) string {
	t.Helper()
	snap, err := r.Commit(ctx, msg, nil, false)
	if err != nil {
		t.Fatalf("commit %q: %v", msg, err)
	}
	return snap
}

// TestPerfAuditCoreMatrix runs the core scenario matrix used by
// docs/13-perf-audit.md: status, commit variants, push/pull, clone variants,
// old-commit metadata reads, cat/log/tree/ls/diff variants, merge,
// check/clean/backfill/compact, fetch content/history, and encrypted variants.
func TestPerfAuditCoreMatrix(t *testing.T) {
	perfAuditEnabled(t)
	ctx := context.Background()
	audit := newPerfAudit(t)

	smallFiles := perfAuditEnvInt("FURL_PERF_AUDIT_FILES", 400)
	largeMB := perfAuditEnvInt("FURL_PERF_AUDIT_LARGE_MB", 8)
	if smallFiles < 20 {
		smallFiles = 20
	}
	if largeMB < 1 {
		largeMB = 1
	}
	largeBytes := loadTestRepoBytes(largeMB << 20)

	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote")
	remoteURI := "file://" + remoteDir
	srcDir := filepath.Join(root, "src")
	src, err := Init(srcDir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	srcRemote := attachAuditRemote(t, src, remoteDir)
	defer func() { _ = src.Close() }()

	// Fixture tree: small source files under src/, data under data/, a large
	// binary under weights/, and one deep path.
	dataRel := ""
	for i := 0; i < smallFiles; i++ {
		var rel string
		switch i % 3 {
		case 0, 1:
			rel = fmt.Sprintf("src/m%02d/f%04d.py", i%12, i)
		default:
			rel = fmt.Sprintf("data/d%02d/f%04d.txt", i%8, i)
			if dataRel == "" {
				dataRel = rel
			}
		}
		auditWrite(t, srcDir, rel, []byte(fmt.Sprintf("audit file %d\n", i)))
	}
	auditWrite(t, srcDir, "weights/model.bin", largeBytes)
	auditWrite(t, srcDir, "deep/a/b/c/d/e/f.txt", []byte("deep file\n"))
	auditWrite(t, srcDir, ".furl/views/src.view", []byte("src/**\n"))
	baseSnap := auditCommit(t, src, ctx, "base")
	if err := src.CreateBranch(ctx, "old", baseSnap); err != nil {
		t.Fatalf("CreateBranch old: %v", err)
	}
	audit.measure("setup", "push-base", srcRemote, func() error { return src.Push(ctx) })
	if err := src.PushBranchTo(ctx, "old", ""); err != nil {
		t.Fatalf("PushBranchTo old: %v", err)
	}

	// ---- status -----------------------------------------------------------
	audit.measure("status", "warm", srcRemote, func() error {
		_, err := src.Status(ctx)
		return err
	})
	audit.measure("status", "path-filter", srcRemote, func() error {
		_, err := src.StatusPaths(ctx, []string{"src/m00"})
		return err
	})
	audit.measure("status", "cold", srcRemote, func() error {
		if err := src.DB.ClearStats(src.checkoutID()); err != nil {
			return err
		}
		_, err := src.Status(ctx)
		return err
	})
	sparseDir, err := src.NewWorktree(ctx, "sparse-wt", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		t.Fatalf("NewWorktree sparse: %v", err)
	}
	sparseWT, err := Open(sparseDir)
	if err != nil {
		t.Fatalf("Open sparse wt: %v", err)
	}
	sparseRemote := attachAuditRemote(t, sparseWT, remoteDir)
	defer func() { _ = sparseWT.Close() }()
	audit.measure("status", "sparse-view", sparseRemote, func() error {
		_, err := sparseWT.Status(ctx)
		return err
	})

	// ---- commit variants --------------------------------------------------
	small := "src/m00/f0000.py"
	auditWrite(t, srcDir, small, []byte("audit modified\n"))
	audit.measure("commit", "modify", srcRemote, func() error {
		_, err := src.Commit(ctx, "modify", nil, false)
		return err
	})
	auditWrite(t, srcDir, "src/m00/new_file.txt", []byte("audit added\n"))
	audit.measure("commit", "add", srcRemote, func() error {
		_, err := src.Commit(ctx, "add", nil, false)
		return err
	})
	auditWrite(t, srcDir, "src/m00/to_delete.txt", []byte("audit delete me\n"))
	if _, err := src.Commit(ctx, "seed delete", nil, false); err != nil {
		t.Fatalf("seed delete: %v", err)
	}
	if err := os.Remove(filepath.Join(srcDir, "src/m00/to_delete.txt")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	audit.measure("commit", "delete", srcRemote, func() error {
		_, err := src.Commit(ctx, "delete", nil, false)
		return err
	})
	auditWrite(t, srcDir, "src/m00/rename_me.txt", []byte("audit rename\n"))
	if _, err := src.Commit(ctx, "seed rename", nil, false); err != nil {
		t.Fatalf("seed rename: %v", err)
	}
	if err := os.Rename(filepath.Join(srcDir, "src/m00/rename_me.txt"), filepath.Join(srcDir, "src/m00/renamed.txt")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	audit.measure("commit", "rename", srcRemote, func() error {
		_, err := src.Commit(ctx, "rename", nil, false)
		return err
	})
	auditWrite(t, srcDir, "src/m02/expand.txt", []byte("audit file-to-dir\n"))
	if _, err := src.Commit(ctx, "seed filetodir", nil, false); err != nil {
		t.Fatalf("seed filetodir: %v", err)
	}
	if err := os.Remove(filepath.Join(srcDir, "src/m02/expand.txt")); err != nil {
		t.Fatalf("remove expand: %v", err)
	}
	auditWrite(t, srcDir, "src/m02/expand/child.txt", []byte("audit child\n"))
	audit.measure("commit", "file-to-dir", srcRemote, func() error {
		_, err := src.Commit(ctx, "file to dir", nil, false)
		return err
	})
	audit.measure("push", "incremental", srcRemote, func() error { return src.Push(ctx) })

	// Large-file commit + push.
	auditWrite(t, srcDir, "weights/model.bin", append(append([]byte(nil), largeBytes...), []byte("audit append")...))
	audit.measure("commit", "large-modify", srcRemote, func() error {
		_, err := src.Commit(ctx, "large modify", nil, false)
		return err
	})
	audit.measure("push", "large", srcRemote, func() error { return src.Push(ctx) })

	// ---- log / tree / ls / diff on the source repo (local history) --------
	audit.measure("log", "recent", srcRemote, func() error {
		_, err := src.Log(ctx, 1)
		return err
	})
	audit.measure("log", "old-ref", srcRemote, func() error {
		_, err := src.LogWithFilter(ctx, LogOptions{Ref: "old", Limit: 5})
		return err
	})
	audit.measure("log", "full", srcRemote, func() error {
		_, err := src.LogWithFilter(ctx, LogOptions{Ref: "main"})
		return err
	})
	audit.measure("tree", "recent", srcRemote, func() error {
		_, err := src.Tree(ctx, "HEAD", "")
		return err
	})
	audit.measure("tree", "old-ref", srcRemote, func() error {
		_, err := src.Tree(ctx, "old", "")
		return err
	})
	audit.measure("tree", "deep-prefix", srcRemote, func() error {
		_, err := src.Tree(ctx, "HEAD", "deep/a/b/c/d/e")
		return err
	})
	audit.measure("ls", "recent", srcRemote, func() error {
		_, err := src.ListFiles(ctx, "HEAD", "")
		return err
	})
	audit.measure("ls", "old-ref", srcRemote, func() error {
		_, err := src.ListFiles(ctx, "old", "")
		return err
	})
	audit.measure("ls", "dir", srcRemote, func() error {
		_, err := src.ListDir(ctx, "HEAD", "src")
		return err
	})
	auditWrite(t, srcDir, small, []byte("audit worktree diff\n"))
	audit.measure("diff", "worktree", srcRemote, func() error {
		_, err := src.Diff(ctx, DiffOptions{})
		return err
	})
	audit.measure("diff", "stat", srcRemote, func() error {
		_, err := src.Diff(ctx, DiffOptions{Stat: true})
		return err
	})
	audit.measure("diff", "commits", srcRemote, func() error {
		_, err := src.Diff(ctx, DiffOptions{From: "old", To: "main"})
		return err
	})
	audit.measure("diff", "old-ref", srcRemote, func() error {
		_, err := src.Diff(ctx, DiffOptions{From: "old", To: "main", Stat: true})
		return err
	})
	// Restore the working tree edit so the repo is clean for merge.
	if _, err := src.Restore(ctx, "HEAD", []string{small}); err != nil {
		t.Fatalf("restore: %v", err)
	}

	// ---- merge ------------------------------------------------------------
	featureDir, err := src.NewWorktree(ctx, "feature-merge", "", view.ViewSpec{})
	if err != nil {
		t.Fatalf("NewWorktree feature: %v", err)
	}
	feature, err := Open(featureDir)
	if err != nil {
		t.Fatalf("Open feature: %v", err)
	}
	auditWrite(t, featureDir, "src/m04/feature.txt", []byte("feature change\n"))
	if _, err := feature.Commit(ctx, "feature work", nil, false); err != nil {
		t.Fatalf("feature commit: %v", err)
	}
	_ = feature.Close()
	audit.measure("merge", "auto-commit", srcRemote, func() error {
		_, err := src.Merge(ctx, MergeOptions{Ref: "feature-merge", Message: "merge feature"})
		return err
	})
	audit.measure("push", "after-merge", srcRemote, func() error { return src.Push(ctx) })

	// ---- maintenance ------------------------------------------------------
	audit.measure("backfill", "local", srcRemote, func() error {
		_, err := src.Backfill(ctx, BackfillOptions{})
		return err
	})
	audit.measure("check", "local", srcRemote, func() error {
		_, err := src.Check(ctx, CheckOptions{})
		return err
	})
	audit.measure("compact", "remote", srcRemote, func() error {
		_, err := src.Compact(ctx, CompactOptions{Remote: true, Delta: true, DeleteOld: true})
		return err
	})
	audit.measure("clean", "remote-dry-run", srcRemote, func() error {
		_, err := src.Clean(ctx, CleanOptions{Remote: true, DryRun: true})
		return err
	})

	// ---- clones (full / sparse) -------------------------------------------
	cloneFullDir := filepath.Join(root, "clone-full")
	cloneFull, _, err := initSkeleton(cloneFullDir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("initSkeleton clone full: %v", err)
	}
	cloneFullRemote := attachAuditRemote(t, cloneFull, remoteDir)
	audit.measure("clone", "full", cloneFullRemote, func() error {
		return cloneFromRemote(ctx, cloneFull, "main", view.FullSpec(), false)
	})

	cloneSparseDir := filepath.Join(root, "clone-sparse")
	cloneSparse, _, err := initSkeleton(cloneSparseDir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("initSkeleton clone sparse: %v", err)
	}
	cloneSparseRemote := attachAuditRemote(t, cloneSparse, remoteDir)
	audit.measure("clone", "sparse-view", cloneSparseRemote, func() error {
		return cloneFromRemote(ctx, cloneSparse, "main", view.ViewSpec{Include: []string{"src/**"}}, false)
	})
	if _, err := os.Stat(filepath.Join(cloneSparseDir, "weights", "model.bin")); !os.IsNotExist(err) {
		t.Fatalf("sparse clone materialized excluded large file: %v", err)
	}

	// cat / fetch / log / tree / diff from the sparse clone; data/ and
	// weights/ are unmaterialized so reads fall through to remote packs.
	audit.measure("cat", "head", cloneSparseRemote, func() error {
		return cloneSparse.Cat(ctx, "HEAD", "src/m00/f0000.py", io.Discard)
	})
	audit.measure("cat", "head-unmaterialized", cloneSparseRemote, func() error {
		return cloneSparse.Cat(ctx, "HEAD", dataRel, io.Discard)
	})
	audit.measure("fetch", "content", cloneSparseRemote, func() error {
		n, err := cloneSparse.Fetch(ctx, "weights/model.bin", false)
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("fetch materialized %d files, want 1", n)
		}
		return nil
	})

	// Cat/log/tree of an old commit whose metadata is not in the clone local
	// store (only tip metadata is copied at clone time) on genuinely cold
	// handles: close, clear state/cache, reopen, reattach counter. These run
	// before FetchHistory so the old metadata is still remote-only.
	coldCat, coldCatRemote := auditColdReopen(t, cloneSparseDir, remoteDir)
	audit.measure("cat", "old-commit-cold", coldCatRemote, func() error {
		return coldCat.Cat(ctx, "old", "src/m00/f0000.py", io.Discard)
	})
	audit.measure("cat", "old-commit-warm", coldCatRemote, func() error {
		return coldCat.Cat(ctx, "old", "src/m00/f0000.py", io.Discard)
	})
	audit.measureErr("cat", "absent", coldCatRemote, store.ErrNotFound, func() error {
		return coldCat.Cat(ctx, "old", "does/not/exist.txt", io.Discard)
	})
	_ = coldCat.Close()

	coldLog, coldLogRemote := auditColdReopen(t, cloneSparseDir, remoteDir)
	audit.measure("log", "old-cold", coldLogRemote, func() error {
		_, err := coldLog.LogWithFilter(ctx, LogOptions{Ref: "old", Limit: 5})
		return err
	})
	_ = coldLog.Close()

	coldTree, coldTreeRemote := auditColdReopen(t, cloneSparseDir, remoteDir)
	audit.measure("tree", "old-cold", coldTreeRemote, func() error {
		_, err := coldTree.Tree(ctx, "old", "")
		return err
	})
	_ = coldTree.Close()

	audit.measure("fetch", "history", cloneSparseRemote, func() error {
		_, err := cloneSparse.FetchHistory(ctx, FetchHistoryOptions{Refs: []string{"main"}, Depth: 3})
		return err
	})
	audit.measure("fetch", "history-metadata-only", cloneSparseRemote, func() error {
		_, err := cloneSparse.FetchHistory(ctx, FetchHistoryOptions{Refs: []string{"main"}, MetadataOnly: true})
		return err
	})
	// Diff in the sparse clone where the left side is remote metadata.
	auditWrite(t, cloneSparseDir, "src/m00/f0000.py", []byte("sparse clone edit for diff\n"))
	audit.measure("diff", "clone-worktree", cloneSparseRemote, func() error {
		_, err := cloneSparse.Diff(ctx, DiffOptions{})
		return err
	})
	if _, err := cloneSparse.Restore(ctx, "HEAD", []string{"src/m00/f0000.py"}); err != nil {
		t.Fatalf("clone restore: %v", err)
	}

	// Incremental pull: source commits + pushes one file; clone pulls.
	auditWrite(t, srcDir, small, []byte("audit pull update\n"))
	if _, err := src.Commit(ctx, "pull update", nil, false); err != nil {
		t.Fatalf("commit pull update: %v", err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatalf("push pull update: %v", err)
	}
	audit.measure("pull", "incremental", cloneSparseRemote, func() error {
		_, err := cloneSparse.Pull(ctx)
		return err
	})

	// ---- metadata-only clone ----------------------------------------------
	metaDir := filepath.Join(root, "clone-meta")
	metaRepo, _, err := initSkeleton(metaDir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("initSkeleton clone meta: %v", err)
	}
	metaRemote := attachAuditRemote(t, metaRepo, remoteDir)
	audit.measure("clone", "metadata-only", metaRemote, func() error {
		if err := cloneFromRemote(ctx, metaRepo, "main", view.ViewSpec{Include: []string{"src/**"}}, false); err != nil {
			return err
		}
		_, err := metaRepo.FetchHistory(ctx, FetchHistoryOptions{Refs: []string{"main"}, MetadataOnly: true})
		return err
	})

	// Cleanup cloned handles before the encrypted fixture allocates more.
	_ = metaRepo.Close()
	_ = cloneFull.Close()
	_ = cloneSparse.Close()

	// ---- encrypted variants ------------------------------------------------
	keyFile := filepath.Join(root, "audit-age.txt")
	pub, err := furlcrypto.GenerateAgeKeyFile(keyFile)
	if err != nil {
		t.Fatalf("GenerateAgeKeyFile: %v", err)
	}
	t.Setenv("FURL_KEY_FILE", keyFile)
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	encRemoteDir := filepath.Join(root, "enc-remote")
	encRemoteURI := "file://" + encRemoteDir
	encDir := filepath.Join(root, "enc-src")
	enc, err := InitWithOptions(encDir, InitOptions{
		RemoteURI:  encRemoteURI,
		Encrypt:    true,
		Recipients: []string{pub},
	})
	if err != nil {
		t.Fatalf("encrypted Init: %v", err)
	}
	encRemote := attachAuditRemote(t, enc, encRemoteDir)
	defer func() { _ = enc.Close() }()
	encFiles := smallFiles / 4
	if encFiles < 10 {
		encFiles = 10
	}
	for i := 0; i < encFiles; i++ {
		auditWrite(t, encDir, fmt.Sprintf("src/e%02d/f%04d.txt", i%5, i), []byte(fmt.Sprintf("encrypted file %d\n", i)))
	}
	auditWrite(t, encDir, "weights/model.bin", largeBytes)
	encBase := auditCommit(t, enc, ctx, "enc base")
	if err := enc.CreateBranch(ctx, "old", encBase); err != nil {
		t.Fatalf("enc CreateBranch old: %v", err)
	}
	audit.measure("encrypted", "push-base", encRemote, func() error { return enc.Push(ctx) })
	if err := enc.PushBranchTo(ctx, "old", ""); err != nil {
		t.Fatalf("enc PushBranchTo old: %v", err)
	}
	auditWrite(t, encDir, "src/e00/f0000.txt", []byte("encrypted modify\n"))
	audit.measure("encrypted", "commit-modify", encRemote, func() error {
		_, err := enc.Commit(ctx, "enc modify", nil, false)
		return err
	})
	audit.measure("encrypted", "push-incremental", encRemote, func() error { return enc.Push(ctx) })
	audit.measure("encrypted", "status-warm", encRemote, func() error {
		_, err := enc.Status(ctx)
		return err
	})
	encCloneDir := filepath.Join(root, "enc-clone")
	encClone, _, err := initSkeleton(encCloneDir, encRemoteURI, "", false)
	if err != nil {
		t.Fatalf("initSkeleton enc clone: %v", err)
	}
	encCloneRemote := attachAuditRemote(t, encClone, encRemoteDir)
	audit.measure("encrypted", "clone-sparse", encCloneRemote, func() error {
		return cloneFromRemote(ctx, encClone, "main", view.ViewSpec{Include: []string{"src/**"}}, false)
	})
	_ = encClone.Close()
	encCold, encColdRemote := auditColdReopen(t, encCloneDir, encRemoteDir)
	audit.measure("encrypted", "cat-old-cold", encColdRemote, func() error {
		// Cold metadata read of an old encrypted commit (AEAD open + index parse).
		return encCold.Cat(ctx, "old", "src/e00/f0000.txt", io.Discard)
	})
	_ = encCold.Close()
}

// auditColdReopen closes nothing; it clears the repository's local state and
// cache directories, reopens the repository, and returns the handle with its
// remote wrapped in a counting store.
func auditColdReopen(t *testing.T, dir, remoteDir string) (*Repo, *auditStore) {
	t.Helper()
	auditColdReopenDir(t, dir)
	r, err := Open(dir)
	if err != nil {
		t.Fatalf("Open cold %s: %v", dir, err)
	}
	au := attachAuditRemote(t, r, remoteDir)
	return r, au
}

func auditColdReopenDir(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"state", "cache"} {
		if err := os.RemoveAll(filepath.Join(dir, ".furl", name)); err != nil {
			t.Fatalf("clear %s: %v", name, err)
		}
	}
}
