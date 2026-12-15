package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
