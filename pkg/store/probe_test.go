package store_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
)

// TestProbeAcceptsDistinctOutOfOrderETags ensures the probe tracks each
// probe-key ETag by key index rather than goroutine completion order.
func TestProbeAcceptsDistinctOutOfOrderETags(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_ENDPOINT_URL_S3", "")

	var (
		mu   sync.Mutex
		objs = map[string]string{}
		seq  int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		suffix := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if r.Method == http.MethodDelete {
			mu.Lock()
			delete(objs, suffix)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		ifMatch := r.Header.Get("If-Match")
		ifNone := r.Header.Get("If-None-Match")
		mu.Lock()
		_, exists := objs[suffix]
		isCreate := !exists && ifMatch == "" && ifNone != ""
		mu.Unlock()
		if isCreate {
			// Force create responses to complete in reverse key order so a
			// completion-order tag mapping uses the wrong ETag for key 3.
			switch suffix {
			case ".furl-probe-1":
				time.Sleep(60 * time.Millisecond)
			case ".furl-probe-2":
				time.Sleep(30 * time.Millisecond)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		cur, exists := objs[suffix]
		if ifMatch != "" {
			if !exists || cur != strings.Trim(ifMatch, `"`) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			seq++
			tag := "etag-" + suffix + "-v" + string(rune('0'+seq%10))
			objs[suffix] = tag
			w.Header().Set("ETag", `"`+tag+`"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		if ifNone != "" && exists {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		seq++
		tag := "etag-" + suffix + "-v" + string(rune('0'+seq%10))
		objs[suffix] = tag
		w.Header().Set("ETag", `"`+tag+`"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	s, err := store.NewS3(context.Background(), "s3://probe-bucket", server.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ProbeConditionalWrites(context.Background()); err != nil {
		t.Fatalf("probe failed with distinct per-key ETags: %v", err)
	}
}

func TestConditionalProbeSkipHonoursEndpointEnv(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_ENDPOINT_URL_S3", "")
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	ctx := context.Background()

	s3Default, err := store.NewS3(ctx, "s3://probe-bucket", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !s3Default.SkipConditionalWriteProbe() {
		t.Fatal("default AWS S3 should skip conditional probe")
	}
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:1")
	s3EnvEndpoint, err := store.NewS3(ctx, "s3://probe-bucket", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if s3EnvEndpoint.SkipConditionalWriteProbe() {
		t.Fatal("AWS_ENDPOINT_URL_S3 must force the conditional probe")
	}
	// Sub preserves the provider policy.
	if sub, err := s3Default.Sub("prefix"); err != nil {
		t.Fatal(err)
	} else if sk, ok := sub.(store.ConditionalProbeSkipper); !ok || !sk.SkipConditionalWriteProbe() {
		t.Fatal("Sub dropped conditional-probe skip policy")
	}

	t.Setenv("STORAGE_EMULATOR_HOST", "127.0.0.1:1")
	gcsEmu, err := store.NewGCS(ctx, "gs://probe-bucket", "")
	if err != nil {
		t.Fatal(err)
	}
	if gcsEmu.SkipConditionalWriteProbe() {
		t.Fatal("STORAGE_EMULATOR_HOST must force the conditional probe")
	}
}
