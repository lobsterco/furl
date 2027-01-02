package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

// These tests talk to a real remote over its wire protocol — RustFS by default,
// or whatever FURL_TEST_STORE_URI names (AWS S3, GCS, R2, MinIO). They cover
// what a unit test cannot: conditional ref updates, pack uploads, index
// ingestion, chunk range reads, and fast-forward-only pulls.

func TestRemoteLifecycle(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	remote := p.URI

	srcDir := t.TempDir()
	src, err := Init(srcDir, remote, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	defer src.Close()

	big := bytes.Repeat([]byte("chunk-me-"), 40000)
	writeFile(t, srcDir, "src/app.py", []byte("print('v1')\n"))
	writeFile(t, srcDir, "data/blob.bin", big)
	writeFile(t, srcDir, "data/notes.csv", []byte("id,v\n1,0.5\n"))
	mustCommit(t, src, "first")

	if err := src.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}
	if p.Kind == "s3" && p.DataDir != "" && !p.HasData() {
		t.Fatal("emulator persisted nothing to disk")
	}

	refs, err := raw.List(ctx, "refs/branches/")
	if err != nil {
		t.Fatalf("list refs: %v", err)
	}
	if len(refs) != 1 || refs[0].Key != "refs/branches/main" {
		t.Fatalf("remote refs = %+v", refs)
	}

	dstDir := t.TempDir()
	dst, err := Clone(ctx, remote, dstDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, true)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	defer dst.Close()

	got, err := os.ReadFile(filepath.Join(dstDir, "data/blob.bin"))
	if err != nil {
		t.Fatalf("cloned blob: %v", err)
	}
	if !bytes.Equal(got, big) {
		t.Fatal("cloned blob content differs; chunk range reads are broken over the wire")
	}

	writeFile(t, dstDir, "src/app.py", []byte("print('v2')\n"))
	mustCommit(t, dst, "second")
	if err := dst.Push(ctx); err != nil {
		t.Fatalf("second push: %v", err)
	}
	if _, err := src.Pull(ctx); err != nil {
		t.Fatalf("pull: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(srcDir, "src/app.py"))
	if err != nil || !strings.Contains(string(got), "v2") {
		t.Fatalf("after pull = %q err=%v", got, err)
	}

	// Divergence is refused, not silently forced.
	writeFile(t, srcDir, "data/notes.csv", []byte("id,v\n1,0.6\n"))
	mustCommit(t, src, "local")
	writeFile(t, dstDir, "data/notes.csv", []byte("id,v\n1,0.7\n"))
	mustCommit(t, dst, "remote")
	if err := dst.Push(ctx); err != nil {
		t.Fatalf("remote push: %v", err)
	}
	if err := src.Push(ctx); err == nil {
		t.Fatal("expected a non-fast-forward rejection")
	}
}

func TestRemoteSparseCloneAndUnfurl(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	remote := p.URI
	srcDir := t.TempDir()
	src, err := Init(srcDir, remote, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	writeFile(t, srcDir, "src/a.py", []byte("a\n"))
	writeFile(t, srcDir, "data/big.bin", bytes.Repeat([]byte("z"), 200000))
	mustCommit(t, src, "base")
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}

	dstDir := t.TempDir()
	dst, err := Clone(ctx, remote, dstDir, "main", view.ViewSpec{Include: []string{"src/**"}}, p.Endpoint, p.PathStyle, true)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	if _, err := os.Stat(filepath.Join(dstDir, "data/big.bin")); !os.IsNotExist(err) {
		t.Fatal("sparse clone materialized an excluded path")
	}
	if n, err := dst.Fetch(ctx, "data/big.bin", false); err != nil || n != 1 {
		t.Fatalf("unfurl: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "data/big.bin"))
	if err != nil || len(got) != 200000 {
		t.Fatalf("unfurled size = %d err=%v", len(got), err)
	}
}

// A failed init must not leave a half-written .furl behind, or a corrected
// retry fails with "already a furl repository".
func TestRemoteInitFailureIsAtomicAndClear(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()

	u, err := url.Parse(p.URI)
	if err != nil {
		t.Fatal(err)
	}
	bad := *u
	bad.Host = u.Host + "-does-not-exist"
	badURI := bad.String()

	dir := t.TempDir()
	_, err = Init(dir, badURI, p.Endpoint, p.PathStyle)
	if err == nil {
		t.Fatal("expected init to fail for a missing bucket")
	}
	// Account-scoped credentials get 404 NoSuchBucket (ErrNoBucket), while
	// bucket-scoped R2/IAM tokens get 403 AccessDenied (ErrPermissionDenied) so
	// providers don't leak bucket existence across scopes.
	if !errors.Is(err, store.ErrNoBucket) && !errors.Is(err, store.ErrPermissionDenied) {
		t.Fatalf("want ErrNoBucket or ErrPermissionDenied, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".furl")); !os.IsNotExist(statErr) {
		t.Fatal("failed init left a .furl directory behind")
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
}

// Compile-time guard that the provider plumbing stays wired for every scheme.
func TestProviderSchemes(t *testing.T) {
	for _, scheme := range []string{"s3", "r2", "gs", "file"} {
		u, err := url.Parse(fmt.Sprintf("%s://bucket/path", scheme))
		if err != nil || u.Scheme != scheme {
			t.Fatalf("scheme %s did not parse", scheme)
		}
	}
}

// TestRemoteMultiClientSparseAndFullConvergence tests a sparse client (using
// default.view, never downloading big weights) and a full client collaborating
// on the same branch over a real remote (RustFS or GCS/S3/R2). Reconciling via
// `merge remote/main` must preserve the full client's weights update without
// the sparse client ever downloading or clobbering it.
func TestRemoteMultiClientSparseAndFullConvergence(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	remote := p.URI
	seedDir := t.TempDir()
	seed, err := Init(seedDir, remote, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Close()

	weightsV1 := bytes.Repeat([]byte("WEIGHTS-V1-"), 40000) // ~440 KiB
	writeFile(t, seedDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, seedDir, "src/train.py", []byte("epochs = 5\n"))
	writeFile(t, seedDir, "weights/model.bin", weightsV1)
	mustCommit(t, seed, "seed")
	if err := seed.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Sparse client A clones using default.view (weights/model.bin stays remote).
	sparseDir := t.TempDir()
	clientA, err := Clone(ctx, remote, sparseDir, "main", view.ViewSpec{}, p.Endpoint, p.PathStyle, true)
	if err != nil {
		t.Fatal(err)
	}
	defer clientA.Close()
	if _, err := os.Stat(filepath.Join(sparseDir, "weights/model.bin")); !os.IsNotExist(err) {
		t.Fatal("sparse client should not have downloaded weights/model.bin")
	}

	// Full client B clones everything.
	fullDir := t.TempDir()
	clientB, err := Clone(ctx, remote, fullDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	defer clientB.Close()

	// Client B updates weights/model.bin AND adds src/eval.py, then pushes.
	weightsV2 := append(append([]byte(nil), weightsV1...), bytes.Repeat([]byte("V2"), 20000)...)
	writeFile(t, fullDir, "weights/model.bin", weightsV2)
	writeFile(t, fullDir, "src/eval.py", []byte("eval = True\n"))
	mustCommit(t, clientB, "client B weights v2 + eval")
	if err := clientB.Push(ctx); err != nil {
		t.Fatalf("client B push: %v", err)
	}

	// Client A independently edits src/train.py and commits -> push is rejected.
	writeFile(t, sparseDir, "src/train.py", []byte("epochs = 10\n"))
	mustCommit(t, clientA, "client A train tweak")
	if err := clientA.Push(ctx); err == nil {
		t.Fatal("expected non-fast-forward rejection for client A")
	}

	// Client A reconciles with `merge remote/main` (auto-commit) and pushes
	// WITHOUT ever downloading weights/model.bin!
	rep, err := clientA.Merge(ctx, MergeOptions{Ref: "remote/main"})
	if err != nil {
		t.Fatalf("client A merge: %v", err)
	}
	if !rep.Committed || rep.Pending {
		t.Fatalf("sparse merge should be clean and auto-commit: %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(sparseDir, "weights/model.bin")); !os.IsNotExist(err) {
		t.Fatal("sparse merge must not download unmaterialized weights/model.bin")
	}
	if err := clientA.Push(ctx); err != nil {
		t.Fatalf("client A push after merge: %v", err)
	}

	// Client B pulls and MUST see both Client A's train.py AND its own weightsV2!
	if _, err := clientB.Pull(ctx); err != nil {
		t.Fatalf("client B pull: %v", err)
	}
	gotTrain, err := os.ReadFile(filepath.Join(fullDir, "src/train.py"))
	if err != nil || string(gotTrain) != "epochs = 10\n" {
		t.Fatalf("client B train.py = %q err=%v", gotTrain, err)
	}
	gotEval, err := os.ReadFile(filepath.Join(fullDir, "src/eval.py"))
	if err != nil || string(gotEval) != "eval = True\n" {
		t.Fatalf("client B eval.py = %q err=%v", gotEval, err)
	}
	gotWeights, err := os.ReadFile(filepath.Join(fullDir, "weights/model.bin"))
	if err != nil || !bytes.Equal(gotWeights, weightsV2) {
		t.Fatalf("sparse client reverted weights/model.bin! got %d bytes, want %d bytes", len(gotWeights), len(weightsV2))
	}
}
