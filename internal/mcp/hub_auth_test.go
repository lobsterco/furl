package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHubClientAuthHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer srv.Close()
	c := &hubClient{baseURL: srv.URL, owner: "owner", repo: "repo", token: "tok", http: srv.Client()}
	_, err := c.do(context.Background(), http.MethodGet, "/pulls", nil)
	if err == nil {
		t.Fatal("expected unauthorized error")
	}
	if !strings.Contains(err.Error(), "furl hub login") {
		t.Fatalf("error missing login hint: %v", err)
	}
}
