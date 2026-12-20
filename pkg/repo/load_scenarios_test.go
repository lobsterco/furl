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
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

func loadScenarioEnabled(t *testing.T) {
	t.Helper()
	if strings.TrimSpace(os.Getenv("FURL_LOAD_TEST")) == "" {
		t.Skip("set FURL_LOAD_TEST=1 to run core load/perf scenarios")
	}
}

type loadStoreCounts struct {
	Gets, Ranges, Puts, Lists, Other int
	MaxInFlight                      int
	PutPrefixes                      map[string]int
	GetPrefixes                      map[string]int
}

type loadLatencyStore struct {
	store.Store
	delay time.Duration

	mu       sync.Mutex
	counts   loadStoreCounts
	inFlight int
}

func (s *loadLatencyStore) begin(ctx context.Context, kind string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	switch kind {
	case "get":
		s.counts.Gets++
	case "range":
		s.counts.Ranges++
	case "put":
		s.counts.Puts++
	case "list":
		s.counts.Lists++
	default:
		s.counts.Other++
	}
	s.inFlight++
	if s.inFlight > s.counts.MaxInFlight {
		s.counts.MaxInFlight = s.inFlight
	}
	s.mu.Unlock()
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			s.finish()
			return nil, ctx.Err()
		}
	}
	return s.finish, nil
}

func (s *loadLatencyStore) finish() {
	s.mu.Lock()
	s.inFlight--
	s.mu.Unlock()
}

func (s *loadLatencyStore) Reset() {
	s.mu.Lock()
	s.counts = loadStoreCounts{}
	s.inFlight = 0
	s.mu.Unlock()
}

func (s *loadLatencyStore) notePrefix(kind, key string) {
	prefix := key
	if i := strings.IndexByte(prefix, '/'); i >= 0 {
		prefix = prefix[:i+1]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var m map[string]int
	if kind == "put" {
		if s.counts.PutPrefixes == nil {
			s.counts.PutPrefixes = map[string]int{}
		}
		m = s.counts.PutPrefixes
	} else {
		if s.counts.GetPrefixes == nil {
			s.counts.GetPrefixes = map[string]int{}
		}
		m = s.counts.GetPrefixes
	}
	m[prefix]++
}

func (s *loadLatencyStore) Snapshot() loadStoreCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.counts
	cp.PutPrefixes = make(map[string]int, len(s.counts.PutPrefixes))
	for k, v := range s.counts.PutPrefixes {
		cp.PutPrefixes[k] = v
	}
	cp.GetPrefixes = make(map[string]int, len(s.counts.GetPrefixes))
	for k, v := range s.counts.GetPrefixes {
		cp.GetPrefixes[k] = v
	}
	return cp
}

func (s *loadLatencyStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.notePrefix("get", key)
	finish, err := s.begin(ctx, "get")
	if err != nil {
		return nil, "", err
	}
	defer finish()
	return s.Store.Get(ctx, key)
}

func (s *loadLatencyStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.notePrefix("get", key)
	finish, err := s.begin(ctx, "range")
	if err != nil {
		return nil, err
	}
	defer finish()
	return s.Store.GetRange(ctx, key, offset, length)
}

func (s *loadLatencyStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	s.notePrefix("put", key)
	finish, err := s.begin(ctx, "put")
	if err != nil {
		return "", err
	}
	defer finish()
	return s.Store.PutIfAbsent(ctx, key, r)
}

func (s *loadLatencyStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	finish, err := s.begin(ctx, "other")
	if err != nil {
		return "", err
	}
	defer finish()
	return s.Store.CompareAndSwap(ctx, key, expectedETag, r)
}

func (s *loadLatencyStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	finish, err := s.begin(ctx, "list")
	if err != nil {
		return nil, err
	}
	defer finish()
	return s.Store.List(ctx, prefix)
}

func (s *loadLatencyStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	finish, err := s.begin(ctx, "list")
	if err != nil {
		return nil, err
	}
	defer finish()
	return s.Store.ListAfter(ctx, prefix, startAfter)
}

func (s *loadLatencyStore) Delete(ctx context.Context, key string) error {
	finish, err := s.begin(ctx, "other")
	if err != nil {
		return err
	}
	defer finish()
	return s.Store.Delete(ctx, key)
}

func (s loadStoreCounts) String() string {
	formatMap := func(m map[string]int) string {
		if len(m) == 0 {
			return "{}"
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprintf("gets=%d ranges=%d puts=%d lists=%d other=%d max_inflight=%d put_keys=%s get_keys=%s",
		s.Gets, s.Ranges, s.Puts, s.Lists, s.Other, s.MaxInFlight, formatMap(s.PutPrefixes), formatMap(s.GetPrefixes))
}

func loadScenarioParseSizes(def string) []int {
	raw := strings.TrimSpace(os.Getenv("FURL_LOAD_SCALE_SIZES"))
	if raw == "" {
		raw = def
	}
	var out []int
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Ints(out)
	return out
}

// TestRepoLatencyRoundTripBudgets injects per-operation store latency and
// asserts that core operations remain bounded by pack/leaf/object counts rather
// than scaling with the number of files. This is the local approximation of
// real S3/R2/GCS round-trip behavior.
func TestRepoLatencyRoundTripBudgets(t *testing.T) {
	loadScenarioEnabled(t)
	ctx := context.Background()
	delay := time.Duration(loadTestRepoEnvInt("FURL_LOAD_LATENCY_MS", 5)) * time.Millisecond
	prov := storetest.AcquireOrLocal(t)
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	src, err := Init(srcDir, prov.URI, prov.Endpoint, prov.PathStyle)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = src.Close() }()

	smallFiles := loadTestRepoEnvInt("FURL_LOAD_LATENCY_FILES", 1500)
	dirs := 30
	for i := 0; i < smallFiles; i++ {
		p := filepath.Join(srcDir, "src", fmt.Sprintf("d%02d", i%dirs), fmt.Sprintf("f%04d.txt", i))
		loadTestRepoWrite(t, p, []byte(fmt.Sprintf("latency small %d\n", i)))
	}
	bigSize := int64(loadTestRepoEnvInt("FURL_LOAD_LATENCY_BIG_MB", 8)) << 20
	bigRel := filepath.Join("weights", "big.bin")
	bigData := loadTestRepoBytes(int(bigSize))
	if bigSize > 0 {
		loadTestRepoWrite(t, filepath.Join(srcDir, bigRel), bigData)
	}
	if _, err := src.Commit(ctx, "latency base", nil, false); err != nil {
		t.Fatalf("Commit base: %v", err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatalf("Push base: %v", err)
	}
	if smallFiles == 0 {
		t.Skip("FURL_LOAD_LATENCY_FILES must be > 0 for latency scenario")
	}

	// Slow remote wrapper on the writer repo: one-file incremental push must not
	// scale round trips with the repo file count.
	srcSlow := &loadLatencyStore{Store: src.Remote, delay: delay}
	src.Remote = srcSlow
	src.Content.remote = srcSlow
	changedRel := filepath.Join("src", "d00", "f0000.txt")
	loadTestRepoWrite(t, filepath.Join(srcDir, changedRel), []byte("writer one-file update\n"))
	if _, err := src.Commit(ctx, "one file update", nil, false); err != nil {
		t.Fatalf("Commit update: %v", err)
	}
	srcSlow.Reset()
	start := time.Now()
	if err := src.Push(ctx); err != nil {
		t.Fatalf("Push update: %v", err)
	}
	pushDur := time.Since(start)
	pushCounts := srcSlow.Snapshot()
	t.Logf("latency=%v incremental-push %v %s", delay, pushDur.Round(time.Millisecond), pushCounts)
	if pushCounts.Puts > 16 || pushCounts.Gets > 10 || pushCounts.Gets+pushCounts.Ranges > 20 {
		t.Fatalf("incremental push round trips grew with file count: %s", pushCounts)
	}

	// Clone a sparse view (excludes weights/big.bin) through the slow remote.
	cloneDir := filepath.Join(root, "clone")
	cloned, rollback, err := initSkeleton(cloneDir, prov.URI, prov.Endpoint, prov.PathStyle)
	if err != nil {
		t.Fatalf("initSkeleton: %v", err)
	}
	cloneSlow := &loadLatencyStore{Store: cloned.Remote, delay: delay}
	cloned.Remote = cloneSlow
	cloned.Content.remote = cloneSlow
	start = time.Now()
	err = cloneFromRemote(ctx, cloned, "main", view.ViewSpec{Include: []string{"src/**"}}, false)
	cloneDur := time.Since(start)
	if err != nil {
		rollback()
		t.Fatalf("cloneFromRemote: %v", err)
	}
	defer func() { _ = cloned.Close() }()
	cloneCounts := cloneSlow.Snapshot()
	t.Logf("latency=%v clone-sparse(%d files) %v %s", delay, smallFiles, cloneDur.Round(time.Millisecond), cloneCounts)
	if cloneCounts.Puts != 0 {
		t.Fatalf("clone wrote %d remote objects", cloneCounts.Puts)
	}
	if cloneCounts.Gets > 50 || cloneCounts.Ranges > 12 {
		t.Fatalf("clone round trips scale with files: %s", cloneCounts)
	}
	if bigSize > 0 {
		if _, err := os.Stat(filepath.Join(cloneDir, bigRel)); !os.IsNotExist(err) {
			t.Fatalf("sparse clone materialized excluded big file: err=%v", err)
		}
	}

	// Incremental pull on the sparse clone.
	loadTestRepoWrite(t, filepath.Join(srcDir, changedRel), []byte("writer second update\n"))
	if _, err := src.Commit(ctx, "second one-file update", nil, false); err != nil {
		t.Fatalf("Commit second update: %v", err)
	}
	srcSlow.Reset()
	if err := src.Push(ctx); err != nil {
		t.Fatalf("Push second update: %v", err)
	}
	cloneSlow.Reset()
	start = time.Now()
	if _, err := cloned.Pull(ctx); err != nil {
		t.Fatalf("Pull incremental: %v", err)
	}
	pullDur := time.Since(start)
	pullCounts := cloneSlow.Snapshot()
	t.Logf("latency=%v pull-incremental %v %s", delay, pullDur.Round(time.Millisecond), pullCounts)
	if pullCounts.Puts != 0 || pullCounts.Gets > 40 || pullCounts.Ranges > 8 {
		t.Fatalf("incremental pull round trips scale with files: %s", pullCounts)
	}
	if got, err := os.ReadFile(filepath.Join(cloneDir, changedRel)); err != nil || !bytes.Contains(got, []byte("writer second update")) {
		t.Fatalf("pull did not update worktree: %q err=%v", got, err)
	}

	// Fetch the excluded large file through the slow remote: coalesced ranges
	// must stay bounded, not one request per chunk.
	if bigSize > 0 {
		cloneSlow.Reset()
		start = time.Now()
		n, err := cloned.Fetch(ctx, bigRel, false)
		if err != nil || n != 1 {
			t.Fatalf("Fetch big: n=%d err=%v", n, err)
		}
		fetchDur := time.Since(start)
		fetchCounts := cloneSlow.Snapshot()
		t.Logf("latency=%v fetch-big(%d MiB) %v %s", delay, bigSize>>20, fetchDur.Round(time.Millisecond), fetchCounts)
		if fetchCounts.Puts != 0 || fetchCounts.Gets > 40 || fetchCounts.Ranges > 12 {
			t.Fatalf("large-file fetch round trips are not coalesced/bounded: %s", fetchCounts)
		}
		got, err := os.ReadFile(filepath.Join(cloneDir, bigRel))
		if err != nil || !bytes.Equal(got, bigData) {
			t.Fatalf("fetched big file mismatch: len=%d err=%v", len(got), err)
		}
	}
}

// TestRepoSmallFileScalingAndCachedStatus reports per-file scaling for initial
// commit, clone, cold vs cached status, one-file commit, and incremental push.
func TestRepoSmallFileScalingAndCachedStatus(t *testing.T) {
	loadScenarioEnabled(t)
	sizes := loadScenarioParseSizes("1000,5000,20000")
	if len(sizes) == 0 {
		t.Skip("no valid FURL_LOAD_SCALE_SIZES")
	}
	for _, n := range sizes {
		n := n
		t.Run(fmt.Sprintf("%d_files", n), func(t *testing.T) {
			ctx := context.Background()
			prov := storetest.AcquireOrLocal(t)
			root := t.TempDir()
			srcDir := filepath.Join(root, "src")
			r, err := Init(srcDir, prov.URI, prov.Endpoint, prov.PathStyle)
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer func() { _ = r.Close() }()
			dirs := n / 100
			if dirs < 1 {
				dirs = 1
			}
			for i := 0; i < n; i++ {
				p := filepath.Join(srcDir, "data", fmt.Sprintf("d%04d", i%dirs), fmt.Sprintf("file%06d.txt", i))
				loadTestRepoWrite(t, p, []byte(fmt.Sprintf("scaling file %d\n", i)))
			}
			start := time.Now()
			if _, err := r.Commit(ctx, "initial scaling commit", nil, false); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			initDur := time.Since(start)
			start = time.Now()
			if err := r.Push(ctx); err != nil {
				t.Fatalf("Push: %v", err)
			}
			pushDur := time.Since(start)

			cloneDir := filepath.Join(root, "clone")
			start = time.Now()
			cloned, err := Clone(ctx, prov.URI, cloneDir, "main", view.FullSpec(), prov.Endpoint, prov.PathStyle, false)
			if err != nil {
				t.Fatalf("Clone: %v", err)
			}
			cloneDur := time.Since(start)
			defer func() { _ = cloned.Close() }()

			start = time.Now()
			st, err := cloned.Status(ctx)
			if err != nil || len(st.Changes) != 0 {
				t.Fatalf("cold Status = %+v err=%v", st, err)
			}
			coldStatusDur := time.Since(start)
			stats, err := cloned.DB.LoadStats(cloned.checkoutID())
			if err != nil {
				t.Fatalf("LoadStats: %v", err)
			}
			if len(stats) < n {
				t.Fatalf("cold status populated %d stat rows, want >= %d", len(stats), n)
			}
			start = time.Now()
			st, err = cloned.Status(ctx)
			if err != nil || len(st.Changes) != 0 {
				t.Fatalf("warm Status = %+v err=%v", st, err)
			}
			warmStatusDur := time.Since(start)
			if n >= 5000 && coldStatusDur > 20*time.Millisecond && warmStatusDur >= coldStatusDur {
				t.Errorf("cached status (%v) was not faster than cold status (%v)", warmStatusDur, coldStatusDur)
			}

			editRel := filepath.Join("data", "d0000", "file000000.txt")
			loadTestRepoWrite(t, filepath.Join(cloneDir, editRel), []byte("one-file scaling commit\n"))
			start = time.Now()
			if _, err := cloned.Commit(ctx, "one file change", nil, false); err != nil {
				t.Fatalf("one-file Commit: %v", err)
			}
			oneCommitDur := time.Since(start)
			start = time.Now()
			if err := cloned.Push(ctx); err != nil {
				t.Fatalf("one-file Push: %v", err)
			}
			onePushDur := time.Since(start)

			t.Logf("scaling n=%d init_commit=%v (%.1f us/file) push=%v clone=%v (%.1f us/file) status_cold=%v status_warm=%v (%.1f us/file) commit_one=%v push_one=%v",
				n,
				initDur.Round(time.Millisecond), float64(initDur.Microseconds())/float64(n),
				pushDur.Round(time.Millisecond),
				cloneDur.Round(time.Millisecond), float64(cloneDur.Microseconds())/float64(n),
				coldStatusDur.Round(time.Millisecond), warmStatusDur.Round(time.Millisecond), float64(warmStatusDur.Microseconds())/float64(n),
				oneCommitDur.Round(time.Millisecond), onePushDur.Round(time.Millisecond),
			)
		})
	}
}

// TestRepoPackFragmentationLoad exercises many incremental commits/pushes that
// create many packs and indexes, then verifies clone/log/tree still work and
// reports object counts/latency.
func TestRepoPackFragmentationLoad(t *testing.T) {
	loadScenarioEnabled(t)
	ctx := context.Background()
	prov := storetest.AcquireOrLocal(t)
	files := loadTestRepoEnvInt("FURL_LOAD_FRAG_FILES", 300)
	commits := loadTestRepoEnvInt("FURL_LOAD_FRAG_COMMITS", 40)
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	r, err := Init(srcDir, prov.URI, prov.Endpoint, prov.PathStyle)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	for i := 0; i < files; i++ {
		p := filepath.Join(srcDir, "data", fmt.Sprintf("d%02d", i%20), fmt.Sprintf("f%04d.txt", i))
		loadTestRepoWrite(t, p, []byte(fmt.Sprintf("fragmentation file %d\n", i)))
	}
	if _, err := r.Commit(ctx, "base", nil, false); err != nil {
		t.Fatalf("Commit base: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push base: %v", err)
	}
	commitStart := time.Now()
	for c := 0; c < commits; c++ {
		p := filepath.Join(srcDir, "data", fmt.Sprintf("d%02d", c%20), fmt.Sprintf("f%04d.txt", c%files))
		loadTestRepoWrite(t, p, []byte(fmt.Sprintf("fragmentation commit %d\n", c)))
		if _, err := r.Commit(ctx, fmt.Sprintf("fragment %d", c), nil, false); err != nil {
			t.Fatalf("Commit %d: %v", c, err)
		}
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push %d: %v", c, err)
		}
	}
	fragDur := time.Since(commitStart)
	remote := storetest.Open(t, ctx, prov)
	total, breakdown := loadTestRepoStorageBreakdown(t, ctx, remote)
	keys := make([]string, 0, len(breakdown))
	for k := range breakdown {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+breakdown[k])
	}
	t.Logf("fragmentation commits=%d files=%d commit_push_series=%v storage=%s (%s)",
		commits, files, fragDur.Round(time.Millisecond), formatLoadTestBytes(total), strings.Join(parts, ", "))

	cloneDir := filepath.Join(root, "clone")
	start := time.Now()
	cloned, err := Clone(ctx, prov.URI, cloneDir, "main", view.FullSpec(), prov.Endpoint, prov.PathStyle, false)
	if err != nil {
		t.Fatalf("Clone fragmented repo: %v", err)
	}
	defer func() { _ = cloned.Close() }()
	cloneDur := time.Since(start)
	start = time.Now()
	entries, err := cloned.Log(ctx, 100)
	if err != nil {
		t.Fatalf("Log fragmented repo: %v", err)
	}
	logDur := time.Since(start)
	start = time.Now()
	tree, err := cloned.Tree(ctx, "main", "data/d00")
	if err != nil || len(tree) == 0 {
		t.Fatalf("Tree fragmented repo: entries=%d err=%v", len(tree), err)
	}
	treeDur := time.Since(start)
	t.Logf("fragmentation clone=%v log(%d)=%v tree=%v", cloneDur.Round(time.Millisecond), len(entries), logDur.Round(time.Millisecond), treeDur.Round(time.Millisecond))
	if len(entries) < commits {
		t.Fatalf("log entries = %d, want >= %d", len(entries), commits)
	}
}

// TestRepoFailureRecoveryAtScale verifies an interrupted fetch of a large file
// leaves no partial file/temp files on a realistic small-file tree, then retries
// cleanly.
func TestRepoFailureRecoveryAtScale(t *testing.T) {
	loadScenarioEnabled(t)
	ctx := context.Background()
	prov := storetest.AcquireOrLocal(t)
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	src, err := Init(srcDir, prov.URI, prov.Endpoint, prov.PathStyle)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = src.Close() }()
	files := loadTestRepoEnvInt("FURL_LOAD_FAIL_FILES", 1000)
	for i := 0; i < files; i++ {
		p := filepath.Join(srcDir, "src", fmt.Sprintf("d%02d", i%20), fmt.Sprintf("f%04d.txt", i))
		loadTestRepoWrite(t, p, []byte(fmt.Sprintf("failure scale %d\n", i)))
	}
	bigSize := int64(loadTestRepoEnvInt("FURL_LOAD_FAIL_BIG_MB", 8)) << 20
	bigRel := filepath.Join("weights", "big.bin")
	bigData := loadTestRepoBytes(int(bigSize))
	loadTestRepoWrite(t, filepath.Join(srcDir, bigRel), bigData)
	if _, err := src.Commit(ctx, "failure scale base", nil, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}

	cloneDir := filepath.Join(root, "clone")
	cloned, err := Clone(ctx, prov.URI, cloneDir, "main", view.ViewSpec{Include: []string{"src/**"}}, prov.Endpoint, prov.PathStyle, false)
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	defer func() { _ = cloned.Close() }()
	fault := newFaultStore(cloned.Remote)
	fault.truncatePackRanges.Store(true)
	cloned.Remote = fault
	cloned.Content.remote = fault
	if _, err := cloned.Fetch(ctx, bigRel, false); err == nil {
		t.Fatal("Fetch with truncated pack stream unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(cloneDir, bigRel)); !os.IsNotExist(err) {
		t.Fatalf("failed Fetch left partial big file: err=%v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(cloneDir, "weights")); err == nil {
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), ".tmp-") {
				t.Fatalf("failed Fetch left stray temp file %q", de.Name())
			}
		}
	}
	fault.truncatePackRanges.Store(false)
	if n, err := cloned.Fetch(ctx, bigRel, false); err != nil || n != 1 {
		t.Fatalf("retry Fetch: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(filepath.Join(cloneDir, bigRel))
	if err != nil || !bytes.Equal(got, bigData) {
		t.Fatalf("retry Fetch content mismatch: len=%d err=%v", len(got), err)
	}
}
