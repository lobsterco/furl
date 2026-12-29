package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestHubPrefetchPutURLsDegradesOnOldHubAndChunksBatches(t *testing.T) {
	ctx := context.Background()

	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(status)
		}))
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		if err := h.PrefetchPutURLs(ctx, []string{"chunks/packs/a.pack"}); err != nil {
			t.Fatalf("status %d: expected nil degrade, got %v", status, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("status %d: calls = %d, want 1", status, calls.Load())
		}
		srv.Close()
	}

	var batchSizes []int
	var signPutCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/owner/repo/objects/sign-batch":
			var body struct {
				Op   string   `json:"op"`
				Keys []string `json:"keys"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Op != "put" {
				http.Error(w, "bad batch", http.StatusBadRequest)
				return
			}
			batchSizes = append(batchSizes, len(body.Keys))
			urls := make(map[string]PresignedRequest, len(body.Keys))
			for _, key := range body.Keys {
				urls[key] = PresignedRequest{URL: "/blob/" + key, Method: http.MethodPut}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"urls": urls})
		case "/api/v1/repos/owner/repo/objects/sign-put":
			signPutCalls.Add(1)
			http.Error(w, "unexpected sign-put", http.StatusInternalServerError)
		default:
			if strings.HasPrefix(r.URL.Path, "/blob/") {
				w.Header().Set("ETag", `"etag-ok"`)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	keys := make([]string, 101)
	for i := range keys {
		keys[i] = fmt.Sprintf("chunks/packs/p%d.pack", i)
	}
	if err := h.PrefetchPutURLs(ctx, keys); err != nil {
		t.Fatalf("PrefetchPutURLs: %v", err)
	}
	if len(batchSizes) != 2 || batchSizes[0] != 100 || batchSizes[1] != 1 {
		t.Fatalf("batch sizes = %v, want [100 1]", batchSizes)
	}
	for _, key := range keys {
		etag, err := h.PutIfAbsent(ctx, key, strings.NewReader("payload"))
		if err != nil {
			t.Fatalf("PutIfAbsent(%s): %v", key, err)
		}
		if etag != "etag-ok" {
			t.Fatalf("PutIfAbsent(%s) etag = %q", key, etag)
		}
	}
	if signPutCalls.Load() != 0 {
		t.Fatalf("sign-put calls = %d, want 0", signPutCalls.Load())
	}
}

func TestHubPrefetchGetURLsAndGetRangeReuse(t *testing.T) {
	ctx := context.Background()
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	var (
		signBatchCalls atomic.Int64
		signGetCalls   atomic.Int64
		failNextBlob   atomic.Bool
		mu             sync.Mutex
		lastBatchKeys  []string
		lastBatchOp    string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/objects/sign-batch"):
			signBatchCalls.Add(1)
			var body struct {
				Op   string   `json:"op"`
				Keys []string `json:"keys"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad batch", http.StatusBadRequest)
				return
			}
			mu.Lock()
			lastBatchOp = body.Op
			lastBatchKeys = append([]string(nil), body.Keys...)
			mu.Unlock()
			if body.Op != "get" {
				http.Error(w, "wrong op", http.StatusBadRequest)
				return
			}
			urls := make(map[string]PresignedRequest, len(body.Keys))
			for _, key := range body.Keys {
				urls[key] = PresignedRequest{URL: "/blob/" + key, Method: http.MethodGet}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"urls": urls})
		case strings.HasSuffix(r.URL.Path, "/objects/sign-get"):
			signGetCalls.Add(1)
			var body struct {
				Key string `json:"key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad sign-get", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(PresignedRequest{URL: "/blob/" + body.Key, Method: http.MethodGet})
		case strings.HasPrefix(r.URL.Path, "/blob/"):
			if failNextBlob.CompareAndSwap(true, false) {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			w.Header().Set("ETag", `"etag-a"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	const key = "chunks/packs/aaa.pack"
	// Duplicate and ref keys are skipped before the batch request.
	if err := h.PrefetchGetURLs(ctx, []string{key, key, "refs/branches/main"}); err != nil {
		t.Fatalf("PrefetchGetURLs: %v", err)
	}
	if got := signBatchCalls.Load(); got != 1 {
		t.Fatalf("sign-batch calls = %d, want 1", got)
	}
	mu.Lock()
	op, batchKeys := lastBatchOp, append([]string(nil), lastBatchKeys...)
	mu.Unlock()
	if op != "get" {
		t.Fatalf("batch op = %q, want get", op)
	}
	if len(batchKeys) != 1 || batchKeys[0] != key {
		t.Fatalf("batch keys = %v, want [%s]", batchKeys, key)
	}

	rc, etag, err := h.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get after prefetch: %v", err)
	}
	gotBody, rerr := io.ReadAll(rc)
	_ = rc.Close()
	if rerr != nil {
		t.Fatalf("read Get body: %v", rerr)
	}
	if string(gotBody) != string(payload) || etag != "etag-a" {
		t.Fatalf("Get body/etag = %q/%q, want %q/etag-a", gotBody, etag, payload)
	}
	if got := signGetCalls.Load(); got != 0 {
		t.Fatalf("sign-get calls after cached Get = %d, want 0", got)
	}

	for i := 0; i < 5; i++ {
		off := int64(i)
		length := int64(4)
		rrc, gerr := h.GetRange(ctx, key, off, length)
		if gerr != nil {
			t.Fatalf("GetRange %d: %v", i, gerr)
		}
		data, rerr := io.ReadAll(rrc)
		_ = rrc.Close()
		if rerr != nil {
			t.Fatalf("read GetRange %d: %v", i, rerr)
		}
		if string(data) != string(payload[off:off+length]) {
			t.Fatalf("GetRange %d = %q, want %q", i, data, payload[off:off+length])
		}
	}
	if got := signGetCalls.Load(); got != 0 {
		t.Fatalf("sign-get calls after 5 cached GetRange calls = %d, want 0", got)
	}

	// A 403 on a cached presigned GET URL must evict, re-sign once, and retry.
	failNextBlob.Store(true)
	rc, _, err = h.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get after 403 on cached URL: %v", err)
	}
	gotBody, rerr = io.ReadAll(rc)
	_ = rc.Close()
	if rerr != nil {
		t.Fatalf("read retried Get body: %v", rerr)
	}
	if string(gotBody) != string(payload) {
		t.Fatalf("retried Get body = %q, want %q", gotBody, payload)
	}
	if got := signGetCalls.Load(); got != 1 {
		t.Fatalf("sign-get calls after cached 403 retry = %d, want 1", got)
	}

	// Same 403 eviction + single re-sign retry path on GetRange.
	failNextBlob.Store(true)
	rr, err := h.GetRange(ctx, key, 6, 5)
	if err != nil {
		t.Fatalf("GetRange after 403 on cached URL: %v", err)
	}
	gotRange, rerr := io.ReadAll(rr)
	_ = rr.Close()
	if rerr != nil {
		t.Fatalf("read retried GetRange body: %v", rerr)
	}
	if string(gotRange) != string(payload[6:11]) {
		t.Fatalf("retried GetRange = %q, want %q", gotRange, payload[6:11])
	}
	if got := signGetCalls.Load(); got != 2 {
		t.Fatalf("sign-get calls after GetRange 403 retry = %d, want 2", got)
	}
	if got := signBatchCalls.Load(); got != 1 {
		t.Fatalf("sign-batch calls = %d, want still 1", got)
	}
}

func TestHubPrefetchGetURLsDegradesOnOldHub(t *testing.T) {
	ctx := context.Background()
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(status)
		}))
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			srv.Close()
			t.Fatalf("NewHub: %v", err)
		}
		if err := h.PrefetchGetURLs(ctx, []string{"chunks/packs/a.pack"}); err != nil {
			srv.Close()
			t.Fatalf("status %d: expected nil degrade, got %v", status, err)
		}
		if calls.Load() != 1 {
			srv.Close()
			t.Fatalf("status %d: calls = %d, want 1", status, calls.Load())
		}
		srv.Close()
	}
}

type hubListAccess struct {
	limit string
	after string
}

func TestHubListPaginatesAcrossPages(t *testing.T) {
	ctx := context.Background()
	allKeys := []string{
		"chunks/packs/a.pack", "chunks/packs/b.pack", "chunks/packs/c.pack",
		"chunks/packs/d.pack", "chunks/packs/e.pack", "chunks/packs/f.pack", "chunks/packs/g.pack",
	}
	const pageSize = 3
	var mu sync.Mutex
	var access []hubListAccess

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/owner/repo/objects" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		prefix := q.Get("prefix")
		after := q.Get("after")
		mu.Lock()
		access = append(access, hubListAccess{limit: q.Get("limit"), after: after})
		mu.Unlock()

		var remaining []string
		for _, k := range allKeys {
			if prefix != "" && !strings.HasPrefix(k, prefix) {
				continue
			}
			if after != "" && k <= after {
				continue
			}
			remaining = append(remaining, k)
		}
		truncated := len(remaining) > pageSize
		page := remaining
		if truncated {
			page = remaining[:pageSize]
		}
		objs := make([]map[string]any, len(page))
		for i, k := range page {
			objs[i] = map[string]any{
				"key":           k,
				"size":          int64(1),
				"etag":          "etag-" + k,
				"last_modified": "2026-01-01T00:00:00Z",
			}
		}
		next := ""
		if truncated && len(page) > 0 {
			next = page[len(page)-1]
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"objects":          objs,
			"truncated":        truncated,
			"next_start_after": next,
		})
	}))
	defer srv.Close()

	h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}

	got, err := h.List(ctx, "chunks/packs/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(allKeys) {
		t.Fatalf("List returned %d keys, want %d: %+v", len(got), len(allKeys), got)
	}
	for i, want := range allKeys {
		if got[i].Key != want {
			t.Fatalf("List[%d] = %q, want %q", i, got[i].Key, want)
		}
	}
	mu.Lock()
	listAccess := append([]hubListAccess(nil), access...)
	mu.Unlock()
	if len(listAccess) != 3 {
		t.Fatalf("List made %d requests, want 3: %+v", len(listAccess), listAccess)
	}
	wantAfter := []string{"", "chunks/packs/c.pack", "chunks/packs/f.pack"}
	for i, a := range listAccess {
		if a.limit != "1000" {
			t.Fatalf("request %d limit = %q, want 1000", i, a.limit)
		}
		if a.after != wantAfter[i] {
			t.Fatalf("request %d after = %q, want %q", i, a.after, wantAfter[i])
		}
	}

	// ListAfter resumes from the supplied cursor across pages.
	mu.Lock()
	access = nil
	mu.Unlock()
	after, err := h.ListAfter(ctx, "chunks/packs/", "chunks/packs/b.pack")
	if err != nil {
		t.Fatalf("ListAfter: %v", err)
	}
	wantAfterKeys := allKeys[2:]
	if len(after) != len(wantAfterKeys) {
		t.Fatalf("ListAfter returned %d keys, want %d", len(after), len(wantAfterKeys))
	}
	for i, want := range wantAfterKeys {
		if after[i].Key != want {
			t.Fatalf("ListAfter[%d] = %q, want %q", i, after[i].Key, want)
		}
	}
	mu.Lock()
	resumeAccess := append([]hubListAccess(nil), access...)
	mu.Unlock()
	if len(resumeAccess) != 2 {
		t.Fatalf("ListAfter made %d requests, want 2: %+v", len(resumeAccess), resumeAccess)
	}
	if resumeAccess[0].after != "chunks/packs/b.pack" || resumeAccess[1].after != "chunks/packs/e.pack" {
		t.Fatalf("ListAfter cursors = %+v, want [packs/b.pack packs/e.pack]", resumeAccess)
	}
}

func TestHubListSupportsLegacyUnpaginatedResponse(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.URL.Query().Get("limit"); got != "1000" {
			t.Errorf("limit query = %q, want 1000", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"objects":[{"key":"chunks/packs/a.pack","size":1,"etag":"e1","last_modified":"2026-01-01T00:00:00Z"},{"key":"chunks/packs/b.pack","size":2,"etag":"e2","last_modified":"2026-01-01T00:00:00Z"}]}`))
	}))
	defer srv.Close()

	h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	got, err := h.List(ctx, "chunks/packs/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got[0].Key != "chunks/packs/a.pack" || got[1].Key != "chunks/packs/b.pack" {
		t.Fatalf("List = %+v, want packs/a.pack and packs/b.pack", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("legacy server calls = %d, want 1", calls.Load())
	}
}

func TestHubListRejectsNonAdvancingCursor(t *testing.T) {
	ctx := context.Background()

	t.Run("empty-next", func(t *testing.T) {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"objects":[{"key":"chunks/packs/a.pack"}],"truncated":true,"next_start_after":""}`))
		}))
		defer srv.Close()
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		if _, err := h.List(ctx, "chunks/packs/"); err == nil {
			t.Fatal("expected error for truncated page with empty next_start_after")
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("stale-next", func(t *testing.T) {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"objects":[{"key":"chunks/packs/a.pack"}],"truncated":true,"next_start_after":"chunks/packs/a.pack"}`))
		}))
		defer srv.Close()
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		if _, err := h.List(ctx, "chunks/packs/"); err == nil {
			t.Fatal("expected error for non-advancing cursor")
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2 (first cursor accepted, repeated cursor rejected)", calls.Load())
		}
	})

	t.Run("max-pages", func(t *testing.T) {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seq := calls.Add(1)
			next := fmt.Sprintf("chunks/packs/%06d.pack", seq)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"objects":[{"key":%q}],"truncated":true,"next_start_after":%q}`, next, next)
		}))
		defer srv.Close()
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		_, err = h.List(ctx, "chunks/packs/")
		if err == nil || !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("err = %v, want exceeded max pages error", err)
		}
		if calls.Load() != hubListMaxPages {
			t.Fatalf("calls = %d, want %d", calls.Load(), hubListMaxPages)
		}
	})
}

func TestHubPrefetchPutURLsRejectsUnsafeBatchEntries(t *testing.T) {
	ctx := context.Background()
	cases := map[string]string{
		"bad-scheme": `{"url":"file:///etc/passwd","method":"PUT"}`,
		"bad-method": `{"url":"/blob/packs/x.pack","method":"POST"}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"urls":{"chunks/packs/x.pack":` + raw + `}}`))
			}))
			defer srv.Close()
			h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			if err := h.PrefetchPutURLs(ctx, []string{"chunks/packs/x.pack"}); err == nil {
				t.Fatalf("%s: expected unsafe batch presign to be rejected", name)
			}
		})
	}
}
