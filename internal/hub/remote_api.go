package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

const (
	presignTTL           = 15 * time.Minute
	maxReposPerUser      = 100
	maxPackPutBytes      = 32 << 20
	maxSmallPutBytes     = 4 << 20
	maxCASBytes          = 4 << 20
	maxSignBatchKeys     = 100
	maxSignBatchBodySize = 64 << 10
	maxListLimit         = 5000
)

// maxPutBytesForKey caps immutable objects: packs may be up to 32 MiB while
// indexes/manifests/snapshots/keys/events/config stay small.
func maxPutBytesForKey(key string) int64 {
	if strings.HasPrefix(key, "packs/") {
		return maxPackPutBytes
	}
	return maxSmallPutBytes
}

func (s *Server) managedBucketName() string {
	cur := s.managedStore
	for cur != nil {
		if b, ok := cur.(interface{ Bucket() string }); ok {
			return strings.ToLower(strings.TrimSpace(b.Bucket()))
		}
		u, ok := cur.(interface{ Unwrap() store.Store })
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	return ""
}

// validateBYOBSConfig enforces that BYOBS repositories only target cloud object
// storage (never local server files via file://), never point at the Hub's own
// managed bucket, and use safe external HTTPS endpoints.
func (s *Server) validateBYOBSConfig(rawURI, endpoint string) error {
	uri := strings.TrimSpace(rawURI)
	if uri == "" {
		return errors.New("storage_uri is required for BYOBS repositories")
	}
	u, err := url.Parse(uri)
	if err != nil {
		return fmt.Errorf("invalid storage_uri: %w", err)
	}
	switch u.Scheme {
	case "s3", "r2", "gs":
	default:
		return fmt.Errorf("unsupported BYOBS scheme %q (allowed: s3://, r2://, gs://)", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return errors.New("BYOBS storage_uri must include a bucket name")
	}
	if managed := s.managedBucketName(); managed != "" && strings.EqualFold(u.Host, managed) {
		return errors.New("BYOBS storage_uri cannot reference the Hub's managed storage bucket")
	}
	if strings.TrimSpace(endpoint) != "" {
		if err := validateExternalHTTPSURL(endpoint); err != nil {
			return fmt.Errorf("invalid storage_endpoint: %w", err)
		}
	}
	return nil
}

// repoStoreFor resolves the isolated blob Store for a repository without
// duplicating S3/R2 clients on managed repositories. Immutable content-addressed
// keys (snapshots/*, manifests/*, indexes/*) are served through the server's
// bounded in-memory LRU cache.
func (s *Server) repoStoreFor(ctx context.Context, rp *db.Repo) (store.Store, error) {
	wrap := func(st store.Store) store.Store {
		if s.objCache == nil && s.metaCache == nil {
			return st
		}
		return &cachedImmutableStore{
			base:      st,
			namespace: rp.ID,
			cache:     s.objCache,
			metaCache: s.metaCache,
		}
	}
	if rp.StorageMode == "managed" {
		if s.managedStore == nil {
			return nil, fmt.Errorf("hub: managed blob store not configured")
		}
		sub, err := store.SubStore(s.managedStore, rp.StoragePrefix)
		if err != nil {
			return nil, err
		}
		return wrap(sub), nil
	}
	if err := s.validateBYOBSConfig(rp.StorageURI, rp.StorageEndpoint); err != nil {
		return nil, fmt.Errorf("hub: %w", err)
	}
	uri := strings.TrimSpace(rp.StorageURI)
	switch {
	case strings.HasPrefix(uri, "s3://"):
		st, err := store.NewS3(ctx, uri, rp.StorageEndpoint, rp.StoragePathStyle)
		if err != nil {
			return nil, err
		}
		return wrap(store.WithRetry(st, store.DefaultRetryPolicy())), nil
	case strings.HasPrefix(uri, "r2://"):
		st, err := store.NewR2(ctx, uri, rp.StorageEndpoint)
		if err != nil {
			return nil, err
		}
		return wrap(store.WithRetry(st, store.DefaultRetryPolicy())), nil
	case strings.HasPrefix(uri, "gs://"):
		st, err := store.NewGCS(ctx, uri, rp.StorageEndpoint)
		if err != nil {
			return nil, err
		}
		return wrap(store.WithRetry(st, store.DefaultRetryPolicy())), nil
	default:
		return nil, fmt.Errorf("hub: unsupported BYOBS storage URI %q", uri)
	}
}

func roleAtLeast(role, minRole string) bool {
	rank := func(r string) int {
		switch r {
		case "read":
			return 1
		case "write":
			return 2
		case "admin":
			return 3
		default:
			return 0
		}
	}
	return rank(role) >= rank(minRole)
}

func (s *Server) lookupRepoAuth(w http.ResponseWriter, r *http.Request, minRole string) (*db.Repo, *db.User, string, bool) {
	owner := r.PathValue("owner")
	repoName := r.PathValue("repo")
	u := userFromContext(r.Context())
	if s.cfg.PrivateAlpha && u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return nil, nil, "", false
	}
	rp, err := s.db.GetRepoByOwnerName(r.Context(), owner, repoName)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "repository not found")
			return nil, nil, "", false
		}
		writeJSONError(w, http.StatusInternalServerError, "repository lookup failed")
		return nil, nil, "", false
	}
	// Enforce single-repo token binding BEFORE checking user role so probing an
	// out-of-scope private repository never leaks its existence via a 403.
	if tok := apiTokenFromContext(r.Context()); tok != nil && tok.RepoID != "" && tok.RepoID != rp.ID {
		if rp.Visibility == "private" {
			writeJSONError(w, http.StatusNotFound, "repository not found")
		} else {
			writeJSONError(w, http.StatusForbidden, "token is scoped to a different repository")
		}
		return nil, nil, "", false
	}
	role, err := s.db.EffectiveRole(r.Context(), rp, u)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "authorization lookup failed")
		return nil, nil, "", false
	}
	if !roleAtLeast(role, requiredUserRole(minRole)) {
		if u == nil {
			writeJSONError(w, http.StatusUnauthorized, "authentication required")
		} else if rp.Visibility == "private" && role == "" {
			writeJSONError(w, http.StatusNotFound, "repository not found")
		} else {
			writeJSONError(w, http.StatusForbidden, "insufficient permissions for repository")
		}
		return nil, nil, "", false
	}
	if allowed, hideNotFound, reason := tokenAllowsRepoAction(apiTokenFromContext(r.Context()), rp, minRole); !allowed {
		if hideNotFound {
			writeJSONError(w, http.StatusNotFound, "repository not found")
		} else {
			writeJSONError(w, http.StatusForbidden, reason)
		}
		return nil, nil, "", false
	}
	return rp, u, role, true
}

func requiredUserRole(minRole string) string {
	if minRole == "status" {
		return "write"
	}
	return minRole
}

// isImmutableKey defines the strict allowlist of key prefixes that clients may
// create directly in blob storage via presigned PutIfAbsent URLs. Mutable
// refs/* are excluded so every ref mutation passes through Hub branch
// protection and atomic CAS.
func isImmutableKey(key string) bool {
	return key == "config.json" ||
		strings.HasPrefix(key, "packs/") ||
		strings.HasPrefix(key, "indexes/") ||
		strings.HasPrefix(key, "manifests/") ||
		strings.HasPrefix(key, "snapshots/") ||
		strings.HasPrefix(key, "dirs/") ||
		strings.HasPrefix(key, "locs/") ||
		strings.HasPrefix(key, "ancestors/") ||
		strings.HasPrefix(key, "keys/") ||
		strings.HasPrefix(key, "events/") ||
		strings.HasPrefix(key, ".furl-probe-")
}

// --- Fast Push Preflight ---

func (s *Server) handleAPIPreflightPush(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only")
		return
	}
	var body struct {
		Branch string `json:"branch"`
		Signed bool   `json:"signed"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	branch := strings.TrimSpace(body.Branch)
	if err := store.ValidateRefName(branch); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid branch name")
		return
	}
	rules, err := s.db.ListBranchRules(r.Context(), rp.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not verify branch protection rules")
		return
	}
	var matched []db.BranchRule
	for _, rule := range rules {
		if matchBranchPattern(rule.Pattern, branch) {
			matched = append(matched, rule)
		}
	}
	if len(matched) == 0 {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	// Only inspect blob storage for branch existence when a PR-requiring rule matches.
	needExists := false
	for _, rule := range matched {
		if ruleRequiresPR(rule) {
			needExists = true
			break
		}
	}
	branchExists := false
	if needExists {
		st, err := s.repoStoreFor(r.Context(), rp)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_, _, existErr := manifest.ReadRef(r.Context(), st, branch)
		switch {
		case existErr == nil:
			branchExists = true
		case errors.Is(existErr, store.ErrNotFound):
			branchExists = false
		default:
			writeJSONError(w, http.StatusServiceUnavailable, "could not read current branch ref")
			return
		}
	}
	for _, rule := range matched {
		if ruleRequiresPR(rule) && branchExists {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("branch %q is protected (rule %q): direct pushes are disabled; open a pull request", branch, rule.Pattern))
			return
		}
		if rule.RequireSigned && !body.Signed {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("branch %q is protected (rule %q): valid SSHSIG commit signature required (`furl commit -S`)", branch, rule.Pattern))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// --- Direct-to-Blob Presign Endpoints ---

func (s *Server) handleAPISignGet(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := store.ValidateKey(body.Key); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid object key")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Prefer native direct-to-R2/S3 presigned URLs so heavy pack reads bypass Hub.
	if ps, hasPresign := store.AsPresigner(st); hasPresign {
		pr, err := ps.PresignGet(r.Context(), body.Key, presignTTL)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "presign get failed")
			return
		}
		writeJSON(w, http.StatusOK, pr)
		return
	}
	// Fallback signed blob URL for LocalFS / GCS stores without S3 presigner.
	exp := time.Now().UTC().Add(presignTTL).Unix()
	sig := SignBlobToken(s.secretKey, rp.ID, http.MethodGet, body.Key, exp)
	q := url.Values{}
	q.Set("key", body.Key)
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	writeJSON(w, http.StatusOK, store.PresignedRequest{
		URL:    fmt.Sprintf("%s/api/v1/repos/%s/%s/objects/blob?%s", s.baseURL(r), url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), q.Encode()),
		Method: http.MethodGet,
	})
}

func (s *Server) handleAPISignPut(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only on this Hub tier")
		return
	}
	var body struct {
		Key  string `json:"key"`
		Size int64  `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := store.ValidateKey(body.Key); err != nil || !isImmutableKey(body.Key) {
		writeJSONError(w, http.StatusBadRequest, "invalid or disallowed object key")
		return
	}
	if body.Size < 0 || body.Size > maxPutBytesForKey(body.Key) {
		writeJSONError(w, http.StatusBadRequest, "object size exceeds limit for key")
		return
	}
	if body.Key == "config.json" && s.metaCache != nil {
		s.metaCache.Delete(rp.ID)
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ps, hasPresign := store.AsPresigner(st); hasPresign {
		pr, err := ps.PresignPutIfAbsent(r.Context(), body.Key, presignTTL)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "presign put failed")
			return
		}
		writeJSON(w, http.StatusOK, pr)
		return
	}
	exp := time.Now().UTC().Add(presignTTL).Unix()
	sig := SignBlobToken(s.secretKey, rp.ID, http.MethodPut, body.Key, exp)
	q := url.Values{}
	q.Set("key", body.Key)
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	writeJSON(w, http.StatusOK, store.PresignedRequest{
		URL:    fmt.Sprintf("%s/api/v1/repos/%s/%s/objects/blob?%s", s.baseURL(r), url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), q.Encode()),
		Method: http.MethodPut,
		Headers: map[string]string{
			"If-None-Match": "*",
		},
	})
}

// handleAPISignBatch batch-presigns up to 100 immutable object keys in one
// control-plane round-trip so clients can transfer immutable objects directly
// to/from blob storage without one presign RTT per key.
func (s *Server) handleAPISignBatch(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSignBatchBodySize)
	var body struct {
		Op   string   `json:"op"`
		Keys []string `json:"keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.Op != "get" && body.Op != "put" {
		writeJSONError(w, http.StatusBadRequest, "op must be 'get' or 'put'")
		return
	}
	if len(body.Keys) == 0 {
		writeJSONError(w, http.StatusBadRequest, "keys required")
		return
	}
	if len(body.Keys) > maxSignBatchKeys {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("too many keys (max %d)", maxSignBatchKeys))
		return
	}
	if body.Op == "put" {
		if !roleAtLeast(role, "write") {
			if u == nil {
				writeJSONError(w, http.StatusUnauthorized, "authentication required")
			} else {
				writeJSONError(w, http.StatusForbidden, "insufficient permissions for repository")
			}
			return
		}
		if allowed, _, reason := tokenAllowsRepoAction(apiTokenFromContext(r.Context()), rp, "write"); !allowed {
			writeJSONError(w, http.StatusForbidden, reason)
			return
		}
		if rp.StorageMode == "byobs" {
			writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only on this Hub tier")
			return
		}
	}
	for _, key := range body.Keys {
		if err := store.ValidateKey(key); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid object key")
			return
		}
		if body.Op == "put" && !isImmutableKey(key) {
			writeJSONError(w, http.StatusBadRequest, "invalid or disallowed object key")
			return
		}
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ps, hasPresign := store.AsPresigner(st)
	exp := time.Now().UTC().Add(presignTTL).Unix()
	urls := make(map[string]store.PresignedRequest, len(body.Keys))
	for _, key := range body.Keys {
		if hasPresign {
			var (
				pr  store.PresignedRequest
				err error
			)
			if body.Op == "get" {
				pr, err = ps.PresignGet(r.Context(), key, presignTTL)
			} else {
				pr, err = ps.PresignPutIfAbsent(r.Context(), key, presignTTL)
			}
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, "presign "+body.Op+" failed")
				return
			}
			urls[key] = pr
			continue
		}
		method := http.MethodGet
		var headers map[string]string
		if body.Op == "put" {
			method = http.MethodPut
			headers = map[string]string{"If-None-Match": "*"}
		}
		sig := SignBlobToken(s.secretKey, rp.ID, method, key, exp)
		q := url.Values{}
		q.Set("key", key)
		q.Set("exp", strconv.FormatInt(exp, 10))
		q.Set("sig", sig)
		urls[key] = store.PresignedRequest{
			URL:     fmt.Sprintf("%s/api/v1/repos/%s/%s/objects/blob?%s", s.baseURL(r), url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), q.Encode()),
			Method:  method,
			Headers: headers,
		}
	}
	if body.Op == "put" && s.metaCache != nil {
		for _, key := range body.Keys {
			if key == "config.json" {
				s.metaCache.Delete(rp.ID)
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"urls": urls})
}

// handleAPIBlob serves HMAC-signed fallback GET / Range GET / PUT-if-absent
// requests when the Hub is backed by LocalFS (local dev / unit tests).
func (s *Server) handleAPIBlob(w http.ResponseWriter, r *http.Request) {
	owner := r.PathValue("owner")
	repoName := r.PathValue("repo")
	rp, err := s.db.GetRepoByOwnerName(r.Context(), owner, repoName)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "repository not found")
		return
	}
	key := r.URL.Query().Get("key")
	exp := r.URL.Query().Get("exp")
	sig := r.URL.Query().Get("sig")
	if !VerifyBlobToken(s.secretKey, rp.ID, r.Method, key, exp, sig) {
		writeJSONError(w, http.StatusForbidden, "invalid or expired blob signature")
		return
	}
	if err := store.ValidateKey(key); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid object key")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	switch r.Method {
	case http.MethodGet:
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			spec := strings.TrimPrefix(rng, "bytes=")
			aStr, bStr, hasDash := strings.Cut(spec, "-")
			if hasDash {
				start, err1 := strconv.ParseInt(aStr, 10, 64)
				end, err2 := strconv.ParseInt(bStr, 10, 64)
				if err1 == nil && err2 == nil && start >= 0 && end >= start {
					rc, err := st.GetRange(r.Context(), key, start, end-start+1)
					if err != nil {
						writeStoreError(w, err)
						return
					}
					defer func() { _ = rc.Close() }()
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.Copy(w, rc)
					return
				}
			}
		}
		rc, etag, err := st.Get(r.Context(), key)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		defer func() { _ = rc.Close() }()
		if etag != "" {
			w.Header().Set("ETag", `"`+etag+`"`)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, rc)

	case http.MethodPut:
		if !isImmutableKey(key) {
			writeJSONError(w, http.StatusForbidden, "disallowed object key")
			return
		}
		limit := maxPutBytesForKey(key)
		if r.ContentLength > limit {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "object exceeds size limit for key")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		etag, err := st.PutIfAbsent(r.Context(), key, r.Body)
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "object exceeds size limit for key")
				return
			}
			writeStoreError(w, err)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", `"`+etag+`"`)
		}
		w.WriteHeader(http.StatusOK)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAPIListObjects(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	q := r.URL.Query()
	prefix := q.Get("prefix")
	after := q.Get("after")
	if after == "" {
		after = q.Get("start_after")
	}
	if err := store.ValidateKeyPrefix(prefix); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid prefix")
		return
	}
	limit := 0
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		if n > 0 {
			if n > maxListLimit {
				n = maxListLimit
			}
			limit = n
		}
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var infos []store.ObjectInfo
	truncated := false
	nextStartAfter := ""
	switch {
	case limit > 0:
		if pl := store.AsPageLister(st); pl != nil {
			infos, truncated, err = pl.ListPage(r.Context(), prefix, after, limit)
			if truncated && len(infos) > 0 {
				nextStartAfter = infos[len(infos)-1].Key
			}
		} else {
			infos, err = st.ListAfter(r.Context(), prefix, after)
			if len(infos) > limit {
				infos = infos[:limit]
				truncated = true
				nextStartAfter = infos[limit-1].Key
			}
		}
	case after != "":
		infos, err = st.ListAfter(r.Context(), prefix, after)
	default:
		infos, err = st.List(r.Context(), prefix)
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	type objJSON struct {
		Key          string    `json:"key"`
		Size         int64     `json:"size"`
		ETag         string    `json:"etag"`
		LastModified time.Time `json:"last_modified"`
	}
	out := make([]objJSON, len(infos))
	for i, info := range infos {
		out[i] = objJSON{
			Key:          info.Key,
			Size:         info.Size,
			ETag:         info.ETag,
			LastModified: info.LastModified,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"objects":          out,
		"truncated":        truncated,
		"next_start_after": nextStartAfter,
	})
}

func (s *Server) handleAPIObjectCAS(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only")
		return
	}
	key := strings.TrimPrefix(r.PathValue("key"), "/")
	if err := store.ValidateKey(key); err != nil || !isImmutableKey(key) {
		writeJSONError(w, http.StatusBadRequest, "invalid or disallowed object key")
		return
	}
	expected := strings.Trim(r.Header.Get("If-Match"), `"`)
	if r.Header.Get("If-None-Match") == "*" {
		expected = ""
	}
	// Content-addressed objects (snapshots, manifests, packs, indexes, keys,
	// events, config.json) are strictly write-once/immutable; overwriting them
	// with If-Match would let a collaborator mutate history behind a protected
	// branch ref. Only ephemeral conditional-write probe keys may overwrite.
	if expected != "" && !strings.HasPrefix(key, ".furl-probe-") {
		writeJSONError(w, http.StatusForbidden, "immutable repository objects cannot be overwritten")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if r.ContentLength > maxCASBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "object exceeds size limit")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCASBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "object exceeds size limit")
		} else {
			writeJSONError(w, http.StatusBadRequest, "read body failed")
		}
		return
	}
	newETag, err := st.CompareAndSwap(r.Context(), key, expected, bytes.NewReader(body))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if newETag != "" {
		w.Header().Set("ETag", `"`+newETag+`"`)
	}
	writeJSON(w, http.StatusOK, map[string]string{"etag": newETag})
}

func (s *Server) handleAPIDeleteObject(w http.ResponseWriter, r *http.Request) {
	rp, _, role, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only")
		return
	}
	key := strings.TrimPrefix(r.PathValue("key"), "/")
	if err := store.ValidateKey(key); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid object key")
		return
	}
	if strings.HasPrefix(key, "refs/branches/") {
		branch := strings.TrimPrefix(key, "refs/branches/")
		if branch == rp.DefaultBranch {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("cannot delete default branch %q", branch))
			return
		}
		rules, err := s.db.ListBranchRules(r.Context(), rp.ID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not verify branch protection rules")
			return
		}
		for _, rule := range rules {
			if matchBranchPattern(rule.Pattern, branch) {
				writeJSONError(w, http.StatusForbidden, fmt.Sprintf("cannot delete protected branch %q (rule %q)", branch, rule.Pattern))
				return
			}
		}
	} else if !strings.HasPrefix(key, ".furl-probe-") {
		if role != "admin" {
			writeJSONError(w, http.StatusForbidden, "only repository admins may delete stored objects")
			return
		}
		if allowed, _, reason := tokenAllowsRepoAction(apiTokenFromContext(r.Context()), rp, "admin"); !allowed {
			writeJSONError(w, http.StatusForbidden, reason)
			return
		}
	}

	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := st.Delete(r.Context(), key); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Ref Read & Branch-Protected Atomic CAS ---

func validateRefPath(refPath string) error {
	if err := store.ValidateKey("refs/" + refPath); err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(refPath, "branches/"):
		return store.ValidateRefName(strings.TrimPrefix(refPath, "branches/"))
	case strings.HasPrefix(refPath, "tags/"):
		return store.ValidateRefName(strings.TrimPrefix(refPath, "tags/"))
	default:
		return nil
	}
}

func (s *Server) handleAPIGetRef(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	refPath := strings.TrimPrefix(r.PathValue("ref"), "/")
	if err := validateRefPath(refPath); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid ref name")
		return
	}
	key := "refs/" + refPath
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rc, etag, err := st.Get(r.Context(), key)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()
	if etag != "" {
		w.Header().Set("ETag", `"`+etag+`"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) handleAPIPutRef(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only")
		return
	}
	refPath := strings.TrimPrefix(r.PathValue("ref"), "/")
	if err := validateRefPath(refPath); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid ref name")
		return
	}
	key := "refs/" + refPath
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "read ref body failed")
		return
	}
	expected := strings.Trim(r.Header.Get("If-Match"), `"`)
	if r.Header.Get("If-None-Match") == "*" {
		expected = ""
	}

	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Reject ref payloads whose manifest hash does not match the snapshot it
	// points at before any CAS or branch protection check can be bypassed.
	if verr := validateRefManifest(r.Context(), st, body); verr != nil {
		writeJSONError(w, http.StatusBadRequest, verr.Error())
		return
	}

	// Enforce branch protection rules on refs/branches/<branch> (fail-closed).
	if strings.HasPrefix(refPath, "branches/") {
		branch := strings.TrimPrefix(refPath, "branches/")
		if status, err := s.enforceBranchProtection(r.Context(), rp, st, branch, body, expected); err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
	}

	newETag, err := st.CompareAndSwap(r.Context(), key, expected, bytes.NewReader(body))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	_ = s.db.TouchRepoPush(r.Context(), rp.ID)
	var refData any = string(body)
	if json.Valid(body) {
		refData = json.RawMessage(body)
	}
	fields := map[string]any{
		"ref":      "refs/" + refPath,
		"ref_data": refData,
	}
	if strings.HasPrefix(refPath, "branches/") {
		fields["branch"] = strings.TrimPrefix(refPath, "branches/")
	}
	if json.Valid(body) {
		var ref manifest.Ref
		if err := json.Unmarshal(body, &ref); err == nil {
			if snap := strings.TrimSpace(ref.Snapshot); snap != "" {
				fields["snapshot"] = snap
			}
		}
	}
	s.emitWebhook(rp, "push", "push", fields)
	if newETag != "" {
		w.Header().Set("ETag", `"`+newETag+`"`)
	}
	writeJSON(w, http.StatusOK, map[string]string{"etag": newETag})
}

// validateRefManifest rejects ref payloads whose declared manifest hash does
// not match the manifest recorded by the referenced snapshot. Encrypted repos
// are exempt because Hub cannot read encrypted snapshots.
func validateRefManifest(ctx context.Context, st store.Store, body []byte) error {
	var ref manifest.Ref
	if err := json.Unmarshal(body, &ref); err != nil {
		return nil
	}
	if strings.TrimSpace(ref.Manifest) == "" {
		return nil
	}
	if isRepoEncrypted(ctx, st) {
		return nil
	}
	snap, err := manifest.ReadSnapshot(ctx, st, ref.Snapshot)
	if err != nil || ref.Manifest != snap.Manifest {
		return fmt.Errorf("ref manifest does not match snapshot manifest")
	}
	return nil
}

// enforceBranchProtection validates branch_rules fail-closed before ref CAS.
// Boundary contract (docs/07-hub-and-store-boundary.md): always reuse
// internal/manifest helpers (ReadRef, IsAncestor, ReadSnapshot) rather than
// duplicating VCS parsing/ancestry logic inside internal/hub.
func (s *Server) enforceBranchProtection(ctx context.Context, rp *db.Repo, st store.Store, branch string, newRefBody []byte, expectedETag string) (int, error) {
	rules, err := s.db.ListBranchRules(ctx, rp.ID)
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("could not verify branch protection rules")
	}
	var matched []db.BranchRule
	for _, rule := range rules {
		if matchBranchPattern(rule.Pattern, branch) {
			matched = append(matched, rule)
		}
	}
	if len(matched) == 0 {
		return 0, nil
	}

	// Protected branches require a valid manifest.Ref JSON with a non-empty snapshot hash.
	var incoming manifest.Ref
	if err := json.Unmarshal(newRefBody, &incoming); err != nil || strings.TrimSpace(incoming.Snapshot) == "" {
		return http.StatusBadRequest, fmt.Errorf("branch %q is protected: ref payload must be valid JSON with a non-empty snapshot", branch)
	}
	if err := validateRefManifest(ctx, st, newRefBody); err != nil {
		return http.StatusBadRequest, err
	}

	// Fail closed on any storage read error other than ErrNotFound.
	existingRef, existingETag, existErr := manifest.ReadRef(ctx, st, branch)
	branchExists := false
	switch {
	case existErr == nil:
		branchExists = true
	case errors.Is(existErr, store.ErrNotFound):
		branchExists = false
	default:
		return http.StatusServiceUnavailable, fmt.Errorf("branch %q protection check failed reading current ref", branch)
	}

	// Prevent TOCTOU between the protection check and CompareAndSwap: the
	// caller's expectedETag must match the exact ref state we just verified.
	if branchExists {
		if expectedETag == "" || expectedETag != existingETag {
			return http.StatusPreconditionFailed, store.ErrPreconditionFailed
		}
	} else if expectedETag != "" {
		return http.StatusPreconditionFailed, store.ErrPreconditionFailed
	}

	for _, rule := range matched {
		if ruleRequiresPR(rule) && branchExists {
			return http.StatusForbidden, fmt.Errorf("branch %q is protected (rule %q): direct pushes are disabled; open a pull request", branch, rule.Pattern)
		}
		if !rule.AllowForcePush && branchExists && existingRef.Snapshot != incoming.Snapshot {
			if existingRef.Snapshot == "" {
				return http.StatusForbidden, fmt.Errorf("branch %q is protected (rule %q): cannot verify ancestry of existing ref", branch, rule.Pattern)
			}
			ok, err := manifest.IsAncestor(ctx, st, existingRef.Snapshot, incoming.Snapshot)
			if err != nil || !ok {
				return http.StatusForbidden, fmt.Errorf("branch %q is protected (rule %q): non-fast-forward force push rejected", branch, rule.Pattern)
			}
		}
		if rule.RequireSigned {
			snap, err := manifest.ReadSnapshot(ctx, st, incoming.Snapshot)
			if err != nil {
				return http.StatusForbidden, fmt.Errorf("branch %q is protected (rule %q): cannot inspect snapshot for signature", branch, rule.Pattern)
			}
			allowed := allowedSignersForRepo(ctx, s.db, rp)
			vr := snap.Verify(allowed)
			if !vr.Signed || !vr.Valid {
				return http.StatusForbidden, fmt.Errorf("branch %q is protected (rule %q): requires signed commits (`furl commit -S`)", branch, rule.Pattern)
			}
			if !vr.Trusted {
				return http.StatusForbidden, fmt.Errorf("branch %q is protected (rule %q): commit signature is not trusted; register your SSH signing key at /settings/keys", branch, rule.Pattern)
			}
		}
	}
	return 0, nil
}

func matchBranchPattern(pattern, branch string) bool {
	if pattern == branch || pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "*")
		if strings.HasPrefix(branch, prefix) {
			return true
		}
	}
	ok, err := path.Match(pattern, branch)
	return err == nil && ok
}

// --- Repo & Commit Status JSON APIs ---

func (s *Server) handleAPICreateRepo(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireFullAccountAuth(w, r)
	if !ok {
		return
	}
	var body struct {
		Name             string `json:"name"`
		Description      string `json:"description"`
		Visibility       string `json:"visibility"`
		StorageMode      string `json:"storage_mode"`
		StorageURI       string `json:"storage_uri"`
		StorageEndpoint  string `json:"storage_endpoint"`
		StoragePathStyle bool   `json:"storage_path_style"`
		DefaultBranch    string `json:"default_branch"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	vis := body.Visibility
	if vis == "" {
		vis = "private"
	}
	if vis != "public" && vis != "private" {
		writeJSONError(w, http.StatusBadRequest, "visibility must be 'public' or 'private'")
		return
	}
	mode := body.StorageMode
	if mode == "" {
		mode = "managed"
	}
	if mode != "managed" && mode != "byobs" {
		writeJSONError(w, http.StatusBadRequest, "storage_mode must be 'managed' or 'byobs'")
		return
	}
	if mode == "byobs" {
		if !u.IsAdmin {
			writeJSONError(w, http.StatusForbidden, "connecting BYOBS buckets requires Hub admin privileges")
			return
		}
		if err := s.validateBYOBSConfig(body.StorageURI, body.StorageEndpoint); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if !u.IsAdmin {
		n, cerr := s.db.CountReposByOwner(r.Context(), u.ID)
		if cerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not verify repository count")
			return
		}
		if n >= maxReposPerUser {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("repository limit reached (%d repositories per account)", maxReposPerUser))
			return
		}
	}
	rp, err := s.db.CreateRepo(r.Context(), db.Repo{
		OwnerID:          u.ID,
		Name:             body.Name,
		Description:      body.Description,
		Visibility:       vis,
		StorageMode:      mode,
		StorageURI:       strings.TrimSpace(body.StorageURI),
		StorageEndpoint:  strings.TrimSpace(body.StorageEndpoint),
		StoragePathStyle: body.StoragePathStyle,
		DefaultBranch:    body.DefaultBranch,
	})
	if err != nil {
		switch {
		case errors.Is(err, db.ErrInvalidInput):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, db.ErrConflict):
			writeJSONError(w, http.StatusConflict, "repository already exists")
		default:
			writeJSONError(w, http.StatusInternalServerError, "could not create repository")
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":             rp.ID,
		"owner":          rp.OwnerHandle,
		"name":           rp.Name,
		"visibility":     rp.Visibility,
		"storage_mode":   rp.StorageMode,
		"default_branch": rp.DefaultBranch,
		"remote_uri":     fmt.Sprintf("%s/%s/%s", s.baseURL(r), rp.OwnerHandle, rp.Name),
	})
}

func (s *Server) handleAPIListRepos(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	repos, err := s.db.ListReposForUser(r.Context(), u.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list repositories")
		return
	}
	out := make([]map[string]any, 0, len(repos))
	base := s.baseURL(r)
	for _, rp := range repos {
		out = append(out, map[string]any{
			"id":             rp.ID,
			"owner":          rp.OwnerHandle,
			"name":           rp.Name,
			"description":    rp.Description,
			"visibility":     rp.Visibility,
			"storage_mode":   rp.StorageMode,
			"default_branch": rp.DefaultBranch,
			"star_count":     rp.StarCount,
			"last_push_at":   rp.LastPushAt,
			"created_at":     rp.CreatedAt,
			"updated_at":     rp.UpdatedAt,
			"remote_uri":     fmt.Sprintf("%s/%s/%s", base, rp.OwnerHandle, rp.Name),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": out})
}

func (s *Server) handleAPIGetRepo(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":             rp.ID,
		"owner":          rp.OwnerHandle,
		"name":           rp.Name,
		"description":    rp.Description,
		"visibility":     rp.Visibility,
		"storage_mode":   rp.StorageMode,
		"default_branch": rp.DefaultBranch,
		"star_count":     rp.StarCount,
		"last_push_at":   rp.LastPushAt,
		"remote_uri":     fmt.Sprintf("%s/%s/%s", s.baseURL(r), rp.OwnerHandle, rp.Name),
	})
}

func (s *Server) handleAPIPostStatus(w http.ResponseWriter, r *http.Request) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "status")
	if !ok {
		return
	}
	snap := strings.TrimSpace(r.PathValue("snapshot"))
	var body struct {
		Context     string `json:"context"`
		State       string `json:"state"`
		Description string `json:"description"`
		TargetURL   string `json:"target_url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	body.Context = strings.TrimSpace(body.Context)
	if body.Context == "" {
		body.Context = "default"
	}
	switch body.State {
	case "pending", "success", "failure", "error":
	default:
		writeJSONError(w, http.StatusBadRequest, "state must be pending, success, failure, or error")
		return
	}
	creatorID := ""
	if u != nil {
		creatorID = u.ID
	}
	st, err := s.db.UpsertCommitStatus(r.Context(), db.CommitStatus{
		RepoID:       rp.ID,
		SnapshotHash: snap,
		Context:      body.Context,
		State:        body.State,
		Description:  body.Description,
		TargetURL:    body.TargetURL,
		CreatorID:    creatorID,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not record commit status")
		return
	}
	fields := map[string]any{
		"snapshot": snap,
		"status": map[string]any{
			"id":          st.ID,
			"snapshot":    snap,
			"context":     st.Context,
			"state":       st.State,
			"description": st.Description,
			"target_url":  st.TargetURL,
			"creator":     st.CreatorID,
			"created_at":  st.CreatedAt,
			"updated_at":  st.UpdatedAt,
		},
	}
	if u != nil {
		fields["sender"] = u.Handle
	}
	s.emitWebhook(rp, "commit_status", st.State, fields)
	if openPRs, err := s.db.ListOpenPullRequestsByHeadSnapshot(r.Context(), rp.ID, snap); err == nil {
		for i := range openPRs {
			pr := openPRs[i]
			s.emitPRLinearSync(rp, &pr, "commit_status")
		}
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleAPIListStatuses(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	snap := strings.TrimSpace(r.PathValue("snapshot"))
	statuses, err := s.db.ListCommitStatuses(r.Context(), rp.ID, snap)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list statuses")
		return
	}
	if statuses == nil {
		statuses = []db.CommitStatus{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"statuses": statuses})
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrAlreadyExists):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrPreconditionFailed):
		writeJSONError(w, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, store.ErrPermissionDenied):
		writeJSONError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, store.ErrInvalidKey):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}
