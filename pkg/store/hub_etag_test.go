package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Cloudflare rewrites strong ETags to weak W/"..." values when it compresses
// Hub responses. The Hub client must normalize them before echoing them back
// in If-Match, otherwise conditional ref updates fail with 412 forever.
func TestHubETagNormalizesWeakValidators(t *testing.T) {
	ctx := context.Background()
	const (
		refBody  = `{"snapshot":"abc"}`
		refETag  = "ref-etag-1"
		refETag2 = "ref-etag-2"
		objBody  = "pack-bytes"
		objETag  = "obj-etag-1"
	)
	var gotIfMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/refs/branches/main") && r.Method == http.MethodGet:
			w.Header().Set("ETag", `W/"`+refETag+`"`)
			_, _ = io.WriteString(w, refBody)
		case strings.HasSuffix(r.URL.Path, "/refs/branches/main") && r.Method == http.MethodPut:
			gotIfMatch = r.Header.Get("If-Match")
			w.Header().Set("ETag", `W/"`+refETag2+`"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"etag":"`+refETag2+`"}`)
		case strings.HasSuffix(r.URL.Path, "/objects/sign-get"):
			var body struct {
				Key string `json:"key"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(PresignedRequest{URL: "/blob/" + body.Key, Method: http.MethodGet})
		case strings.HasPrefix(r.URL.Path, "/blob/"):
			w.Header().Set("ETag", `W/"`+objETag+`"`)
			_, _ = io.WriteString(w, objBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	rc, etag, err := h.Get(ctx, "refs/branches/main")
	if err != nil {
		t.Fatalf("Get ref: %v", err)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()
	if etag != refETag {
		t.Fatalf("Get ref etag = %q, want %q", etag, refETag)
	}
	newETag, err := h.CompareAndSwap(ctx, "refs/branches/main", etag, strings.NewReader(`{"snapshot":"def"}`))
	if err != nil {
		t.Fatalf("CompareAndSwap ref: %v", err)
	}
	if gotIfMatch != `"`+refETag+`"` {
		t.Fatalf("If-Match = %q, want %q", gotIfMatch, `"`+refETag+`"`)
	}
	if newETag != refETag2 {
		t.Fatalf("CompareAndSwap etag = %q, want %q", newETag, refETag2)
	}

	rc, etag, err = h.Get(ctx, "chunks/packs/a.pack")
	if err != nil {
		t.Fatalf("Get object: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != objBody || etag != objETag {
		t.Fatalf("Get object body/etag = %q/%q, want %q/%q", got, etag, objBody, objETag)
	}
}
