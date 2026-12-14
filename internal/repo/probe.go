package repo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/workspace"
)

// ProbeCheck is one step in a `furl remote probe` compatibility report.
type ProbeCheck struct {
	Name       string `json:"name"`
	OK         bool   `json:"ok"`
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ProbeReport summarizes whether an object-storage remote satisfies every
// primitive furl needs for lock-free atomic ref updates and coalesced reads.
type ProbeReport struct {
	URI        string       `json:"uri"`
	Endpoint   string       `json:"endpoint,omitempty"`
	Compatible bool         `json:"compatible"`
	DurationMS int64        `json:"duration_ms"`
	Checks     []ProbeCheck `json:"checks"`
}

// ProbeRemote opens rc (resolving R2 env vars when applicable) and executes
// the full live compatibility probe against it, cleaning up any temporary
// probe objects on exit.
func ProbeRemote(ctx context.Context, rc workspace.RemoteConfig) (*ProbeReport, error) {
	rc = resolveRemoteConfig(rc)
	if rc.URI == "" {
		return nil, fmt.Errorf("repo: remote URI is required")
	}
	started := time.Now()
	st, err := openRemoteConfig(ctx, rc)
	if err != nil {
		rep := &ProbeReport{
			URI:        rc.URI,
			Endpoint:   rc.Endpoint,
			Compatible: false,
			DurationMS: time.Since(started).Milliseconds(),
			Checks: []ProbeCheck{{
				Name:       "open store",
				OK:         false,
				DurationMS: time.Since(started).Milliseconds(),
				Error:      err.Error(),
			}},
		}
		return rep, nil
	}
	if store.IsHubURI(rc.URI) {
		return probeHubStore(ctx, rc, st), nil
	}
	rep := ProbeRemoteStore(ctx, rc.URI, st)
	rep.Endpoint = rc.Endpoint
	return rep, nil
}

func probeHubStore(ctx context.Context, rc workspace.RemoteConfig, st store.Store) *ProbeReport {
	started := time.Now()
	rep := &ProbeReport{URI: rc.URI, Endpoint: rc.Endpoint}

	t0 := time.Now()
	branches, err := st.List(ctx, "refs/branches/")
	if err != nil {
		rep.Checks = append(rep.Checks, ProbeCheck{
			Name:       "hub auth & repo access",
			OK:         false,
			DurationMS: time.Since(t0).Milliseconds(),
			Error:      err.Error(),
		})
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep
	}
	rep.Checks = append(rep.Checks, ProbeCheck{
		Name:       "hub auth & repo access",
		OK:         true,
		DurationMS: time.Since(t0).Milliseconds(),
		Detail:     fmt.Sprintf("%d branch(es) visible", len(branches)),
	})
	rep.Checks = append(rep.Checks, ProbeCheck{
		Name:   "atomic ref CAS",
		OK:     true,
		Detail: "managed by furl Hub control plane",
	})
	rep.Compatible = true
	rep.DurationMS = time.Since(started).Milliseconds()
	return rep
}

// ProbeRemoteStore runs the 6-step live compatibility probe against st:
//  1. auth & bucket access (missing key returns ErrNotFound, not ErrNoBucket/ErrPermissionDenied)
//  2. create-once (PutIfAbsent succeeds once, duplicate returns ErrAlreadyExists)
//  3. CAS update (CompareAndSwap with valid ETag succeeds, stale ETag & missing key return ErrPreconditionFailed)
//  4. range read (GetRange returns exact middle byte slice)
//  5. offset list (ListAfter excludes startAfter key and returns the next key)
//  6. cleanup (Delete removes both probe objects cleanly, deferred even on partial failure)
func ProbeRemoteStore(ctx context.Context, uri string, st store.Store) *ProbeReport {
	started := time.Now()
	rep := &ProbeReport{URI: uri}

	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tag := hex.EncodeToString(rnd[:])
	probePrefix := ".furl-probe-" + tag
	probeKey := probePrefix + "-a"
	probeKey2 := probePrefix + "-b"
	missingKey := ".furl-probe-missing-" + tag

	created := false
	created2 := false
	createdMissing := false
	defer func() {
		if created || created2 || createdMissing {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if created {
				_ = st.Delete(cleanCtx, probeKey)
			}
			if created2 {
				_ = st.Delete(cleanCtx, probeKey2)
			}
			if createdMissing {
				_ = st.Delete(cleanCtx, missingKey)
			}
		}
	}()

	record := func(name string, t0 time.Time, detail string, err error) bool {
		chk := ProbeCheck{
			Name:       name,
			OK:         err == nil,
			DurationMS: time.Since(t0).Milliseconds(),
			Detail:     detail,
		}
		if err != nil {
			chk.Error = err.Error()
		}
		rep.Checks = append(rep.Checks, chk)
		return err == nil
	}

	// 1. Auth & bucket check: reading a nonexistent key must return ErrNotFound.
	t0 := time.Now()
	rc, _, err := st.Get(ctx, missingKey)
	if rc != nil {
		_ = rc.Close()
	}
	var authErr error
	switch {
	case err == nil:
		authErr = fmt.Errorf("unexpectedly found nonexistent key %q", missingKey)
	case errors.Is(err, store.ErrNotFound):
		authErr = nil
	default:
		authErr = err
	}
	if !record("auth & bucket", t0, "bucket reachable", authErr) {
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep
	}

	// 2. Create-once (If-None-Match: * / DoesNotExist).
	t0 = time.Now()
	payload1 := []byte("furl-probe-v1-0123456789abcdef")
	etag1, err := st.PutIfAbsent(ctx, probeKey, bytes.NewReader(payload1))
	if err == nil {
		created = true
		if strings.TrimSpace(etag1) == "" {
			err = fmt.Errorf("PutIfAbsent returned empty ETag")
		}
	}
	if err == nil {
		_, dupErr := st.PutIfAbsent(ctx, probeKey, bytes.NewReader([]byte("duplicate")))
		if !errors.Is(dupErr, store.ErrAlreadyExists) {
			err = fmt.Errorf("duplicate PutIfAbsent returned %v, want ErrAlreadyExists (endpoint ignores If-None-Match!)", dupErr)
		}
	}
	if !record("create-once (If-None-Match)", t0, "duplicate rejected", err) {
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep
	}

	// 3. Compare-and-swap (If-Match / GenerationMatch).
	t0 = time.Now()
	payload2 := []byte("furl-probe-v2-fedcba9876543210")
	etag2, err := st.CompareAndSwap(ctx, probeKey, etag1, bytes.NewReader(payload2))
	if err == nil && strings.TrimSpace(etag2) == "" {
		err = fmt.Errorf("CompareAndSwap returned empty ETag")
	}
	if err == nil {
		// Stale ETag MUST fail with ErrPreconditionFailed!
		_, staleErr := st.CompareAndSwap(ctx, probeKey, etag1, bytes.NewReader([]byte("stale")))
		if !errors.Is(staleErr, store.ErrPreconditionFailed) {
			err = fmt.Errorf("stale-ETag CompareAndSwap returned %v, want ErrPreconditionFailed (endpoint ignores If-Match!)", staleErr)
		}
	}
	if err == nil {
		// Missing key with non-empty ETag MUST fail with ErrPreconditionFailed!
		_, missErr := st.CompareAndSwap(ctx, missingKey, etag2, bytes.NewReader([]byte("ghost")))
		if missErr == nil {
			createdMissing = true
		}
		if !errors.Is(missErr, store.ErrPreconditionFailed) {
			err = fmt.Errorf("missing-key CompareAndSwap returned %v, want ErrPreconditionFailed", missErr)
		}
	}
	if !record("CAS update (If-Match)", t0, "stale ETag & missing key rejected", err) {
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep
	}

	// 4. Byte-range read (GetRange — required for coalesced pack reads & header-only remote diffs).
	t0 = time.Now()
	rangeRC, err := st.GetRange(ctx, probeKey, 5, 9) // "probe-v2-"
	if err == nil {
		got, rerr := io.ReadAll(rangeRC)
		_ = rangeRC.Close()
		if rerr != nil {
			err = rerr
		} else if string(got) != "probe-v2-" {
			err = fmt.Errorf("GetRange(5, 9) = %q, want %q", string(got), "probe-v2-")
		}
	}
	if !record("range read (GetRange)", t0, "exact slice verified", err) {
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep
	}

	// 5. Offset list (ListAfter uses exclusive StartAfter / StartOffset semantics).
	t0 = time.Now()
	payload3 := []byte("furl-probe-listing-target")
	_, err = st.PutIfAbsent(ctx, probeKey2, bytes.NewReader(payload3))
	if err == nil {
		created2 = true
		listPrefix := ".furl-probe-" + tag
		var listed []store.ObjectInfo
		listed, err = st.ListAfter(ctx, listPrefix, probeKey)
		if err == nil {
			var gotSelf, gotSecond bool
			var keys []string
			for _, obj := range listed {
				keys = append(keys, obj.Key)
				if obj.Key == probeKey {
					gotSelf = true
				}
				if obj.Key == probeKey2 {
					gotSecond = true
				}
			}
			if gotSelf || !gotSecond {
				err = fmt.Errorf("ListAfter(%q, %q) = %v, want %q without %q", listPrefix, probeKey, keys, probeKey2, probeKey)
			}
		}
	}
	if !record("offset list (StartAfter)", t0, "exclusive cursor verified", err) {
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep
	}

	// 6. Delete cleanup.
	t0 = time.Now()
	err = st.Delete(ctx, probeKey)
	if err == nil {
		created = false
		err = st.Delete(ctx, probeKey2)
		if err == nil {
			created2 = false
		}
	}
	if err == nil {
		for _, key := range []string{probeKey, probeKey2} {
			checkRC, _, gerr := st.Get(ctx, key)
			if checkRC != nil {
				_ = checkRC.Close()
			}
			if !errors.Is(gerr, store.ErrNotFound) {
				err = fmt.Errorf("probe object %s still readable after Delete: %v", key, gerr)
				break
			}
		}
	}
	if !record("cleanup (Delete)", t0, "0 leftover objects", err) {
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep
	}

	rep.Compatible = true
	rep.DurationMS = time.Since(started).Milliseconds()
	return rep
}
