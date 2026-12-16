package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lobsterco/furl/internal/store"
)

type listObjectsPage struct {
	Objects        []listObjectJSON `json:"objects"`
	Truncated      bool             `json:"truncated"`
	NextStartAfter string           `json:"next_start_after"`
}

type listObjectJSON struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
	ETag string `json:"etag"`
}

func fetchListPage(t *testing.T, client *http.Client, baseURL, token string, q url.Values) listObjectsPage {
	t.Helper()
	endpoint := baseURL + "/api/v1/repos/owner/batch/objects"
	if enc := q.Encode(); enc != "" {
		endpoint += "?" + enc
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", endpoint, resp.StatusCode)
	}
	var page listObjectsPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatalf("decode list page: %v", err)
	}
	return page
}

func TestHubAPIListObjectsPagination(t *testing.T) {
	srv, pg, ts := newTestHub(t)
	ownerTok, _, _ := seedBatchRepo(t, srv, pg)
	ctx := context.Background()

	hubStore, err := store.NewHub(ts.URL+"/owner/batch", ownerTok, ts.Client())
	if err != nil {
		t.Fatalf("store.NewHub: %v", err)
	}
	wantKeys := []string{
		"packs/a.pack", "packs/b.pack", "packs/c.pack",
		"packs/d.pack", "packs/e.pack", "packs/f.pack", "packs/g.pack",
	}
	for _, key := range wantKeys {
		if _, err := hubStore.PutIfAbsent(ctx, key, strings.NewReader("payload-"+key)); err != nil {
			t.Fatalf("PutIfAbsent(%s): %v", key, err)
		}
	}
	if _, err := hubStore.PutIfAbsent(ctx, "indexes/other.idx", strings.NewReader("idx")); err != nil {
		t.Fatalf("PutIfAbsent(indexes/other.idx): %v", err)
	}

	// Raw paginated endpoint: ?limit=2 with next_start_after cursor.
	var gotKeys []string
	cursor := ""
	pages := 0
	for {
		q := url.Values{"prefix": {"packs/"}, "limit": {"2"}}
		if cursor != "" {
			q.Set("after", cursor)
		}
		page := fetchListPage(t, ts.Client(), ts.URL, ownerTok, q)
		pages++
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		if page.Truncated {
			if len(page.Objects) != 2 {
				t.Fatalf("page %d truncated with %d objects, want 2", pages, len(page.Objects))
			}
			if page.NextStartAfter == "" || page.NextStartAfter <= cursor {
				t.Fatalf("page %d next_start_after = %q (cursor %q), want advancing cursor", pages, page.NextStartAfter, cursor)
			}
			if page.NextStartAfter != page.Objects[len(page.Objects)-1].Key {
				t.Fatalf("page %d next_start_after = %q, want last key %q", pages, page.NextStartAfter, page.Objects[len(page.Objects)-1].Key)
			}
		} else if page.NextStartAfter != "" {
			t.Fatalf("page %d non-truncated but next_start_after = %q", pages, page.NextStartAfter)
		}
		for _, o := range page.Objects {
			gotKeys = append(gotKeys, o.Key)
		}
		if !page.Truncated {
			break
		}
		cursor = page.NextStartAfter
	}
	if pages != 4 {
		t.Fatalf("pages = %d, want 4 for 7 keys at limit=2", pages)
	}
	if strings.Join(gotKeys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("paginated keys = %v, want %v", gotKeys, wantKeys)
	}

	// Unpaginated (limit omitted or 0) preserves legacy behavior.
	for _, rawQuery := range []string{"prefix=packs/", "prefix=packs/&limit=0"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/repos/owner/batch/objects?"+rawQuery, nil)
		req.Header.Set("Authorization", "Bearer "+ownerTok)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", rawQuery, err)
		}
		var page listObjectsPage
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode unpaginated page: %v", err)
		}
		_ = resp.Body.Close()
		if page.Truncated || page.NextStartAfter != "" || len(page.Objects) != len(wantKeys) {
			t.Fatalf("unpaginated (%s) = truncated=%v next=%q objects=%d, want false/\"\"/%d", rawQuery, page.Truncated, page.NextStartAfter, len(page.Objects), len(wantKeys))
		}
	}

	// Invalid limit is rejected.
	for _, rawLimit := range []string{"abc", "-1"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/repos/owner/batch/objects?prefix=packs/&limit="+rawLimit, nil)
		req.Header.Set("Authorization", "Bearer "+ownerTok)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("invalid limit=%s request: %v", rawLimit, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid limit=%s status = %d, want 400", rawLimit, resp.StatusCode)
		}
	}

	// End-to-end: store.NewHub loops across pages when the server caps pages
	// at 2 objects per response.
	var listCalls atomic.Int64
	capped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/objects") {
			q := r.URL.Query()
			if q.Get("limit") != "" {
				listCalls.Add(1)
				q.Set("limit", "2")
				r2 := r.Clone(r.Context())
				r2.URL.RawQuery = q.Encode()
				r = r2
			}
		}
		srv.ServeHTTP(w, r)
	}))
	defer capped.Close()

	cappedStore, err := store.NewHub(capped.URL+"/owner/batch", ownerTok, capped.Client())
	if err != nil {
		t.Fatalf("store.NewHub capped: %v", err)
	}
	all, err := cappedStore.List(ctx, "packs/")
	if err != nil {
		t.Fatalf("capped List: %v", err)
	}
	if len(all) != len(wantKeys) {
		t.Fatalf("capped List returned %d keys, want %d", len(all), len(wantKeys))
	}
	for i, key := range wantKeys {
		if all[i].Key != key {
			t.Fatalf("capped List[%d] = %q, want %q", i, all[i].Key, key)
		}
	}
	if listCalls.Load() != 4 {
		t.Fatalf("capped List list calls = %d, want 4", listCalls.Load())
	}

	listCalls.Store(0)
	resumed, err := cappedStore.ListAfter(ctx, "packs/", "packs/c.pack")
	if err != nil {
		t.Fatalf("capped ListAfter: %v", err)
	}
	wantResumed := wantKeys[3:]
	if len(resumed) != len(wantResumed) {
		t.Fatalf("capped ListAfter returned %d keys, want %d", len(resumed), len(wantResumed))
	}
	for i, key := range wantResumed {
		if resumed[i].Key != key {
			t.Fatalf("capped ListAfter[%d] = %q, want %q", i, resumed[i].Key, key)
		}
	}
	if listCalls.Load() != 2 {
		t.Fatalf("capped ListAfter list calls = %d, want 2", listCalls.Load())
	}
}
