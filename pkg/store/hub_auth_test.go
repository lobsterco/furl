package store

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHubAuthErrorsHintLogin(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"error":"denied"}`))
		}))
		h, err := NewHub(srv.URL+"/owner/repo", "tok", srv.Client())
		if err != nil {
			srv.Close()
			t.Fatalf("NewHub: %v", err)
		}
		_, _, err = h.Get(context.Background(), "chunks/packs/x.pack")
		srv.Close()
		if err == nil {
			t.Fatalf("status %d: expected error", code)
		}
		if !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("status %d: want ErrPermissionDenied, got %v", code, err)
		}
		if !strings.Contains(err.Error(), "furl hub login") {
			t.Fatalf("status %d: error missing login hint: %v", code, err)
		}
	}
}
