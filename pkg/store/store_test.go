package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// RunStoreContractTests is the shared conformance suite every backend must
// pass. It is exported so the S3 integration test can reuse it.
func RunStoreContractTests(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()

	t.Run("missing key", func(t *testing.T) {
		if _, _, err := s.Get(ctx, "chunks/packs/nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get missing: want ErrNotFound, got %v", err)
		}
		if _, err := s.GetRange(ctx, "chunks/packs/nope", 0, 4); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRange missing: want ErrNotFound, got %v", err)
		}
	})

	t.Run("put if absent", func(t *testing.T) {
		key := "manifests/first.json"
		etag, err := s.PutIfAbsent(ctx, key, strings.NewReader("hello"))
		if err != nil {
			t.Fatalf("first put: %v", err)
		}
		if etag == "" || strings.Contains(etag, `"`) {
			t.Fatalf("etag must be non-empty and unquoted, got %q", etag)
		}
		if _, err := s.PutIfAbsent(ctx, key, strings.NewReader("other")); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("second put: want ErrAlreadyExists, got %v", err)
		}
		body, gotTag, err := s.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		defer body.Close()
		b, _ := io.ReadAll(body)
		if string(b) != "hello" {
			t.Fatalf("bytes overwritten: %q", b)
		}
		if gotTag != etag {
			t.Fatalf("etag changed: %q vs %q", gotTag, etag)
		}
	})

	t.Run("range", func(t *testing.T) {
		key := "chunks/packs/range.bin"
		if _, err := s.PutIfAbsent(ctx, key, strings.NewReader("0123456789")); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			off, n int64
			want   string
		}{{0, 3, "012"}, {4, 3, "456"}, {8, 2, "89"}} {
			r, err := s.GetRange(ctx, key, tc.off, tc.n)
			if err != nil {
				t.Fatalf("range %d+%d: %v", tc.off, tc.n, err)
			}
			b, _ := io.ReadAll(r)
			_ = r.Close()
			if string(b) != tc.want {
				t.Fatalf("range %d+%d = %q, want %q", tc.off, tc.n, b, tc.want)
			}
		}
	})

	t.Run("compare and swap", func(t *testing.T) {
		key := "refs/branches/main"
		tag, err := s.PutIfAbsent(ctx, key, strings.NewReader(`{"snapshot":"a"}`))
		if err != nil {
			t.Fatal(err)
		}
		newTag, err := s.CompareAndSwap(ctx, key, tag, strings.NewReader(`{"snapshot":"b"}`))
		if err != nil {
			t.Fatalf("matching swap: %v", err)
		}
		if newTag == tag {
			t.Fatal("swap must yield a new etag")
		}
		if _, err := s.CompareAndSwap(ctx, key, tag, strings.NewReader(`{"snapshot":"c"}`)); !errors.Is(err, ErrPreconditionFailed) {
			t.Fatalf("stale swap: want ErrPreconditionFailed, got %v", err)
		}
		if _, err := s.CompareAndSwap(ctx, "refs/branches/absent", "deadbeef", strings.NewReader("x")); !errors.Is(err, ErrPreconditionFailed) {
			t.Fatalf("absent swap: want ErrPreconditionFailed, got %v", err)
		}
	})

	t.Run("concurrent cas", func(t *testing.T) {
		key := "refs/branches/race"
		tag, err := s.PutIfAbsent(ctx, key, strings.NewReader("seed"))
		if err != nil {
			t.Fatal(err)
		}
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
				_, err := s.CompareAndSwap(ctx, key, tag, strings.NewReader("winner"))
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
	})

	t.Run("list and delete", func(t *testing.T) {
		for _, k := range []string{"chunks/indexes/b.idx", "chunks/indexes/a.idx", "chunks/packs/z.pack"} {
			if _, err := s.PutIfAbsent(ctx, k, strings.NewReader(k)); err != nil {
				t.Fatal(err)
			}
		}
		infos, err := s.List(ctx, "chunks/indexes/")
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, i := range infos {
			keys = append(keys, i.Key)
		}
		want := []string{"chunks/indexes/a.idx", "chunks/indexes/b.idx"}
		if strings.Join(keys, ",") != strings.Join(want, ",") {
			t.Fatalf("list = %v, want %v", keys, want)
		}
		if err := s.Delete(ctx, "chunks/indexes/a.idx"); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, "chunks/indexes/a.idx"); err != nil {
			t.Fatalf("delete must be idempotent: %v", err)
		}
		infos, _ = s.List(ctx, "chunks/indexes/")
		if len(infos) != 1 {
			t.Fatalf("after delete want 1 object, got %d", len(infos))
		}
	})

	t.Run("list after cursor", func(t *testing.T) {
		for _, k := range []string{"events/001.json", "events/002.json", "events/003.json", "events/004.json"} {
			if _, err := s.PutIfAbsent(ctx, k, strings.NewReader(k)); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.ListAfter(ctx, "events/", "events/002.json")
		if err != nil {
			t.Fatalf("ListAfter: %v", err)
		}
		var keys []string
		for _, i := range got {
			keys = append(keys, i.Key)
		}
		if strings.Join(keys, ",") != "events/003.json,events/004.json" {
			t.Fatalf("ListAfter = %v, want [events/003.json events/004.json]", keys)
		}
		empty, err := s.ListAfter(ctx, "events/", "events/004.json")
		if err != nil || len(empty) != 0 {
			t.Fatalf("ListAfter at tail = %v err=%v", empty, err)
		}
	})
}

func TestLocalFSContract(t *testing.T) {
	lf, err := NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	RunStoreContractTests(t, lf)
}

func TestValidateKey(t *testing.T) {
	bad := []string{"", "/abs", "trail/", "a//b", "../x", "a/./b", `back\slash`, "ctrl\x01"}
	for _, k := range bad {
		if err := ValidateKey(k); err == nil {
			t.Fatalf("key %q should be invalid", k)
		}
	}
	good := []string{"config.json", "chunks/packs/abc.pack", "refs/branches/exp/run-1"}
	for _, k := range good {
		if err := ValidateKey(k); err != nil {
			t.Fatalf("key %q should be valid: %v", k, err)
		}
	}
}

func TestValidateRefName(t *testing.T) {
	for _, n := range []string{"", "/x", "x/", "a//b", ".", "..", "a b", `a\b`} {
		if err := ValidateRefName(n); err == nil {
			t.Fatalf("ref %q should be invalid", n)
		}
	}
	for _, n := range []string{"main", "exp/run-14"} {
		if err := ValidateRefName(n); err != nil {
			t.Fatalf("ref %q should be valid: %v", n, err)
		}
	}
}

func TestHubRejectsUnsafePresignedRequests(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/owner/repo/objects/sign-get":
			w.Header().Set("Content-Type", "application/json")
			switch mode {
			case "bad-scheme":
				_, _ = w.Write([]byte(`{"url":"file:///etc/passwd","method":"GET"}`))
			case "bad-method":
				_, _ = w.Write([]byte(`{"url":"` + "http://" + r.Host + `/blob","method":"POST"}`))
			default:
				_, _ = w.Write([]byte(`{"url":"` + "http://" + r.Host + `/blob","method":"GET"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"bad-scheme", "bad-method"} {
		mode = tc
		if _, _, err := h.Get(context.Background(), "chunks/packs/x.pack"); err == nil {
			t.Fatalf("mode %s: expected unsafe presigned request to be rejected", tc)
		}
		if _, err := h.GetRange(context.Background(), "chunks/packs/x.pack", 0, 4); err == nil {
			t.Fatalf("mode %s: expected unsafe presigned range to be rejected", tc)
		}
	}
}

func TestNewR2UsesR2CredentialsOverAWS(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("ETag", `"abc"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Set conflicting AWS credentials to prove R2_* wins cleanly without clobbering AWS_*.
	t.Setenv("AWS_ACCESS_KEY_ID", "aws-other-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-other-secret")
	t.Setenv("AWS_REGION", "us-west-2")
	t.Setenv("R2_ACCESS_KEY_ID", "r2-specific-key")
	t.Setenv("R2_SECRET_ACCESS_KEY", "r2-specific-secret")
	t.Setenv("R2_ENDPOINT", srv.URL)
	t.Setenv("R2_ACCOUNT_ID", "")

	ctx := context.Background()
	st, err := NewR2(ctx, "r2://furl-test/proj", "")
	if err != nil {
		t.Fatalf("NewR2: %v", err)
	}
	if _, err := st.PutIfAbsent(ctx, "config.json", strings.NewReader("{}")); err != nil {
		t.Fatalf("PutIfAbsent via NewR2: %v", err)
	}
	if !strings.Contains(gotAuth, "Credential=r2-specific-key/") || !strings.Contains(gotAuth, "/auto/s3/aws4_request") {
		t.Fatalf("expected R2 static key + auto region in SigV4 header, got %q", gotAuth)
	}

	// Bucket-specific R2 URL copied from Cloudflare UI (`.../furl-test`) is
	// normalized so path-style requests don't double the bucket segment.
	var gotPath string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("ETag", `"def"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv2.Close()
	t.Setenv("R2_ENDPOINT", srv2.URL+"/furl-test")
	st2, err := NewR2(ctx, "r2://furl-test/proj", "")
	if err != nil {
		t.Fatalf("NewR2 normalized: %v", err)
	}
	if _, err := st2.PutIfAbsent(ctx, "config.json", strings.NewReader("{}")); err != nil {
		t.Fatalf("PutIfAbsent normalized: %v", err)
	}
	if gotPath != "/furl-test/proj/config.json" {
		t.Fatalf("normalized R2 path = %q, want /furl-test/proj/config.json", gotPath)
	}

	// 403 AccessDenied maps to ErrPermissionDenied with the bucket name.
	srv403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
	}))
	defer srv403.Close()
	t.Setenv("R2_ENDPOINT", srv403.URL)
	st403, err := NewR2(ctx, "r2://other-bucket/proj", "")
	if err != nil {
		t.Fatalf("NewR2 403: %v", err)
	}
	if _, err := st403.PutIfAbsent(ctx, "config.json", strings.NewReader("{}")); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("403 PutIfAbsent want ErrPermissionDenied, got %v", err)
	}
	if _, _, err := st403.Get(ctx, "config.json"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("403 Get want ErrPermissionDenied, got %v", err)
	}

	// Missing endpoint & account ID must fail clearly.
	t.Setenv("R2_ENDPOINT", "")
	t.Setenv("R2_ACCOUNT_ID", "")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "")
	if _, err := NewR2(ctx, "r2://furl-test", ""); err == nil {
		t.Fatal("expected error when no R2 endpoint or account ID is set")
	}
}

var _ = bytes.MinRead
