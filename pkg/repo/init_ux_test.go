package repo

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
)

func TestInitRejectsBarePathRemote(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	if _, err := InitWithOptions(dir, InitOptions{RemoteURI: "./some-folder"}); err == nil || !strings.Contains(err.Error(), "URI with a scheme") {
		t.Fatalf("expected bare-path remote rejection, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".furl")); !os.IsNotExist(err) {
		t.Fatalf("failed init left .furl behind: %v", err)
	}
}

func TestInitProbesRemoteConditionalWritesAndRollsBack(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	// Stub endpoint accepts every PUT with the same ETag and ignores
	// If-None-Match/If-Match; init must reject it and clean up .furl.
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

	dir := filepath.Join(t.TempDir(), "repo")
	_, err := InitWithOptions(dir, InitOptions{
		RemoteURI: "s3://bucket/proj",
		Endpoint:  server.URL,
		PathStyle: true,
	})
	if err == nil || !strings.Contains(err.Error(), "conditional-write probe") {
		t.Fatalf("expected conditional-write probe failure, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".furl")); !os.IsNotExist(statErr) {
		t.Fatalf("failed init left .furl behind: %v", statErr)
	}
}

type failingProbeStore struct {
	store.Store
	err error
}

func (s failingProbeStore) ProbeConditionalWrites(context.Context) error { return s.err }

func TestInitProbePreservesProviderErrors(t *testing.T) {
	for _, providerErr := range []error{store.ErrNoBucket, store.ErrPermissionDenied} {
		r := &Repo{Remote: failingProbeStore{err: providerErr}}
		err := r.probeRemoteConditionalWrites(context.Background())
		if !errors.Is(err, providerErr) {
			t.Fatalf("probe error = %v, want %v", err, providerErr)
		}
		if strings.Contains(err.Error(), "conditional-write probe failed") {
			t.Fatalf("provider error mislabeled as probe failure: %v", err)
		}
	}
}

func TestInitCanceledDuringProbeRollsBack(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := filepath.Join(t.TempDir(), "repo")
	done := make(chan error, 1)
	go func() {
		_, err := InitWithOptionsContext(ctx, dir, InitOptions{
			RemoteURI: "s3://bucket/proj",
			Endpoint:  server.URL,
			PathStyle: true,
		})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("conditional-write probe did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled init unexpectedly succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled init did not return")
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".furl")); !os.IsNotExist(statErr) {
		t.Fatalf("canceled init left .furl behind: %v", statErr)
	}
}

func TestInitLocalFileURIStillSucceeds(t *testing.T) {
	base := t.TempDir()
	remote := "file://" + filepath.Join(base, "remote")

	r, err := InitWithOptions(filepath.Join(base, "repo"), InitOptions{RemoteURI: remote})
	if err != nil {
		t.Fatalf("init with file:// remote: %v", err)
	}
	defer r.Close()
	if r.Cfg.Remote.URI != remote {
		t.Fatalf("remote URI = %q, want %q", r.Cfg.Remote.URI, remote)
	}
	writeFile(t, r.Dir, "a.txt", []byte("hello\n"))
	if _, err := r.Commit(context.Background(), "init", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := r.Push(context.Background()); err != nil {
		t.Fatalf("push after init: %v", err)
	}
}
