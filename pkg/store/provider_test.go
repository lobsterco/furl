package store_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
)

// The suite runs against whatever FURL_TEST_STORE_URI names (AWS S3, GCS, R2,
// MinIO) and falls back to a throwaway RustFS container. Every case below must
// hold on every provider.

func TestStoreContract(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	st := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, st)

	if prober, ok := st.(store.ConditionalProber); ok {
		if err := prober.ProbeConditionalWrites(ctx); err != nil {
			t.Fatalf("%s does not support conditional writes: %v", p.Kind, err)
		}
	}
	store.RunStoreContractTests(t, st)

	if p.Kind == "s3" && p.DataDir != "" && !p.HasData() {
		t.Fatal("emulator wrote no data to its mounted directory")
	}
}

func TestConditionalSemantics(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	st := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, st)

	etag, err := st.PutIfAbsent(ctx, "refs/branches/main", strings.NewReader(`{"snapshot":"a"}`))
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	if strings.Contains(etag, `"`) || etag == "" {
		t.Fatalf("etag must be non-empty and unquoted, got %q", etag)
	}
	if _, err := st.PutIfAbsent(ctx, "refs/branches/main", strings.NewReader(`{"snapshot":"b"}`)); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("second create: want ErrAlreadyExists, got %v", err)
	}

	body, gotTag, err := st.Get(ctx, "refs/branches/main")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(body)
	_ = body.Close()
	if !strings.Contains(string(raw), `"a"`) {
		t.Fatalf("create-once was overwritten: %s", raw)
	}
	if gotTag != etag {
		t.Fatalf("etag drifted: %q vs %q", gotTag, etag)
	}

	newTag, err := st.CompareAndSwap(ctx, "refs/branches/main", etag, strings.NewReader(`{"snapshot":"c"}`))
	if err != nil {
		t.Fatalf("matching swap: %v", err)
	}
	if newTag == etag {
		t.Fatal("cas must change the etag")
	}
	if _, err := st.CompareAndSwap(ctx, "refs/branches/main", etag, strings.NewReader(`{"snapshot":"d"}`)); !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("stale swap: want ErrPreconditionFailed, got %v", err)
	}
	body, _, err = st.Get(ctx, "refs/branches/main")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(body)
	_ = body.Close()
	if !strings.Contains(string(raw), `"c"`) {
		t.Fatalf("stale swap changed the object: %s", raw)
	}

	// Compare-and-swap against a missing key is a precondition failure, not a
	// create. Providers disagree on the wire status (S3: 404, GCS: 404/412), so
	// the backend normalizes it.
	if _, err := st.CompareAndSwap(ctx, "refs/branches/absent", "deadbeef", strings.NewReader("x")); !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("absent cas: want ErrPreconditionFailed, got %v", err)
	}
}

func TestPaginationAndRanges(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	st := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, st)

	var want []string
	for i := 0; i < 12; i++ {
		key := "chunks/indexes/" + strings.Repeat("a", i+1) + ".idx"
		want = append(want, key)
		if _, err := st.PutIfAbsent(ctx, key, strings.NewReader(key)); err != nil {
			t.Fatal(err)
		}
	}
	infos, err := st.List(ctx, "chunks/indexes/")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != len(want) {
		t.Fatalf("list returned %d objects, want %d", len(infos), len(want))
	}
	for i, info := range infos {
		if info.Key != want[i] {
			t.Fatalf("object %d = %q, want %q", i, info.Key, want[i])
		}
	}

	if _, err := st.PutIfAbsent(ctx, "chunks/packs/x.pack", strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}
	rc, err := st.GetRange(ctx, "chunks/packs/x.pack", 4, 3)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "456" {
		t.Fatalf("range = %q", got)
	}
	if _, _, err := st.Get(ctx, "chunks/packs/missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing = %v, want ErrNotFound", err)
	}
	if err := st.Delete(ctx, "chunks/packs/missing"); err != nil {
		t.Fatalf("delete missing should succeed: %v", err)
	}
}

// A non-compliant endpoint that accepts every PUT still has to be rejected at
// init. This is the one case a stub server is the right tool: real providers
// are correct, so we cannot make them behave wrongly.
func TestProbeRejectsNonConditionalEndpoint(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
				`<Name>b</Name><KeyCount>0</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`)
			return
		}
		w.Header().Set("ETag", `"always-the-same"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx := context.Background()
	s, err := store.NewS3(ctx, "s3://b/p", server.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ProbeConditionalWrites(ctx); err == nil {
		t.Fatal("expected the probe to reject an endpoint without conditional writes")
	}
}
