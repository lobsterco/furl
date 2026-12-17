package store

import (
	"context"
	"encoding/json"
	"fmt"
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
		if err := h.PrefetchPutURLs(ctx, []string{"packs/a.pack"}); err != nil {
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
		keys[i] = fmt.Sprintf("packs/p%d.pack", i)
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

type hubListAccess struct {
	limit string
	after string
}

func TestHubListPaginatesAcrossPages(t *testing.T) {
	ctx := context.Background()
	allKeys := []string{
		"packs/a.pack", "packs/b.pack", "packs/c.pack",
		"packs/d.pack", "packs/e.pack", "packs/f.pack", "packs/g.pack",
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

	got, err := h.List(ctx, "packs/")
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
	wantAfter := []string{"", "packs/c.pack", "packs/f.pack"}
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
	after, err := h.ListAfter(ctx, "packs/", "packs/b.pack")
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
	if resumeAccess[0].after != "packs/b.pack" || resumeAccess[1].after != "packs/e.pack" {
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
		_, _ = w.Write([]byte(`{"objects":[{"key":"packs/a.pack","size":1,"etag":"e1","last_modified":"2026-01-01T00:00:00Z"},{"key":"packs/b.pack","size":2,"etag":"e2","last_modified":"2026-01-01T00:00:00Z"}]}`))
	}))
	defer srv.Close()

	h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	got, err := h.List(ctx, "packs/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got[0].Key != "packs/a.pack" || got[1].Key != "packs/b.pack" {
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
			_, _ = w.Write([]byte(`{"objects":[{"key":"packs/a.pack"}],"truncated":true,"next_start_after":""}`))
		}))
		defer srv.Close()
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		if _, err := h.List(ctx, "packs/"); err == nil {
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
			_, _ = w.Write([]byte(`{"objects":[{"key":"packs/a.pack"}],"truncated":true,"next_start_after":"packs/a.pack"}`))
		}))
		defer srv.Close()
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		if _, err := h.List(ctx, "packs/"); err == nil {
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
			next := fmt.Sprintf("packs/%06d.pack", seq)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"objects":[{"key":%q}],"truncated":true,"next_start_after":%q}`, next, next)
		}))
		defer srv.Close()
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		_, err = h.List(ctx, "packs/")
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
				_, _ = w.Write([]byte(`{"urls":{"packs/x.pack":` + raw + `}}`))
			}))
			defer srv.Close()
			h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			if err := h.PrefetchPutURLs(ctx, []string{"packs/x.pack"}); err == nil {
				t.Fatalf("%s: expected unsafe batch presign to be rejected", name)
			}
		})
	}
}
