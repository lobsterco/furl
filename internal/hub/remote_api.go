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

const presignTTL = 15 * time.Minute

// repoStoreFor resolves the isolated blob Store for a repository without
// duplicating S3/R2 clients on managed repositories.
func (s *Server) repoStoreFor(ctx context.Context, rp *db.Repo) (store.Store, error) {
	if rp.StorageMode == "managed" {
		if s.managedStore == nil {
			return nil, fmt.Errorf("hub: managed blob store not configured")
		}
		return store.SubStore(s.managedStore, rp.StoragePrefix)
	}
	uri := strings.TrimSpace(rp.StorageURI)
	switch {
	case strings.HasPrefix(uri, "s3://"):
		st, err := store.NewS3(ctx, uri, rp.StorageEndpoint, rp.StoragePathStyle)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "r2://"):
		st, err := store.NewR2(ctx, uri, rp.StorageEndpoint)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "gs://"):
		st, err := store.NewGCS(ctx, uri, rp.StorageEndpoint)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "file://"):
		return store.NewLocalFS(strings.TrimPrefix(uri, "file://"))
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
	rp, err := s.db.GetRepoByOwnerName(r.Context(), owner, repoName)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "repository not found")
			return nil, nil, "", false
		}
		writeJSONError(w, http.StatusInternalServerError, "repository lookup failed")
		return nil, nil, "", false
	}
	role, err := s.db.EffectiveRole(r.Context(), rp, u)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "authorization lookup failed")
		return nil, nil, "", false
	}
	if !roleAtLeast(role, minRole) {
		if u == nil {
			writeJSONError(w, http.StatusUnauthorized, "authentication required")
		} else if rp.Visibility == "private" && role == "" {
			writeJSONError(w, http.StatusNotFound, "repository not found")
		} else {
			writeJSONError(w, http.StatusForbidden, "insufficient permissions for repository")
		}
		return nil, nil, "", false
	}
	return rp, u, role, true
}

// isImmutableKey defines the key prefixes that clients may upload directly to
// blob storage via presigned PutIfAbsent URLs. Mutable refs/* are intentionally
// excluded so every ref mutation passes through Hub branch protection & CAS.
func isImmutableKey(key string) bool {
	if strings.HasPrefix(key, "refs/") {
		return false
	}
	return key == "config.json" ||
		strings.HasPrefix(key, "packs/") ||
		strings.HasPrefix(key, "indexes/") ||
		strings.HasPrefix(key, "manifests/") ||
		strings.HasPrefix(key, "snapshots/") ||
		strings.HasPrefix(key, "keys/") ||
		strings.HasPrefix(key, "events/") ||
		strings.HasPrefix(key, ".furl-probe-") ||
		!strings.HasPrefix(key, "refs/")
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
		Key string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := store.ValidateKey(body.Key); err != nil || !isImmutableKey(body.Key) {
		writeJSONError(w, http.StatusBadRequest, "invalid or ref-protected object key")
		return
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
		etag, err := st.PutIfAbsent(r.Context(), key, r.Body)
		if err != nil {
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
	prefix := r.URL.Query().Get("prefix")
	after := r.URL.Query().Get("after")
	if err := store.ValidateKeyPrefix(prefix); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid prefix")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var infos []store.ObjectInfo
	if after != "" {
		infos, err = st.ListAfter(r.Context(), prefix, after)
	} else {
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
	writeJSON(w, http.StatusOK, map[string]any{"objects": out})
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
	if err := store.ValidateKey(key); err != nil || strings.HasPrefix(key, "refs/") {
		writeJSONError(w, http.StatusBadRequest, "invalid object key")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	expected := strings.Trim(r.Header.Get("If-Match"), `"`)
	if r.Header.Get("If-None-Match") == "*" {
		expected = ""
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "read body failed")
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
		if rules, err := s.db.ListBranchRules(r.Context(), rp.ID); err == nil {
			for _, rule := range rules {
				if matchBranchPattern(rule.Pattern, branch) {
					writeJSONError(w, http.StatusForbidden, fmt.Sprintf("cannot delete protected branch %q (rule %q)", branch, rule.Pattern))
					return
				}
			}
		}
	} else if !strings.HasPrefix(key, ".furl-probe-") && role != "admin" {
		writeJSONError(w, http.StatusForbidden, "only repository admins may delete stored objects")
		return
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

func (s *Server) handleAPIGetRef(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	refPath := strings.TrimPrefix(r.PathValue("ref"), "/")
	key := "refs/" + refPath
	if err := store.ValidateKey(key); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid ref key")
		return
	}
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
	key := "refs/" + refPath
	if err := store.ValidateKey(key); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid ref key")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "read ref body failed")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Enforce branch protection rules on refs/branches/<branch>.
	if strings.HasPrefix(refPath, "branches/") {
		branch := strings.TrimPrefix(refPath, "branches/")
		if err := s.enforceBranchProtection(r.Context(), rp, st, branch, body); err != nil {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
	}

	expected := strings.Trim(r.Header.Get("If-Match"), `"`)
	if r.Header.Get("If-None-Match") == "*" {
		expected = ""
	}
	newETag, err := st.CompareAndSwap(r.Context(), key, expected, bytes.NewReader(body))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	_ = s.db.TouchRepoPush(r.Context(), rp.ID)
	if rp.WebhookURL != "" {
		go s.firePushWebhook(rp.WebhookURL, rp.OwnerHandle, rp.Name, refPath, body)
	}
	if newETag != "" {
		w.Header().Set("ETag", `"`+newETag+`"`)
	}
	writeJSON(w, http.StatusOK, map[string]string{"etag": newETag})
}

func (s *Server) enforceBranchProtection(ctx context.Context, rp *db.Repo, st store.Store, branch string, newRefBody []byte) error {
	rules, err := s.db.ListBranchRules(ctx, rp.ID)
	if err != nil || len(rules) == 0 {
		return nil
	}
	var matched []db.BranchRule
	for _, rule := range rules {
		if matchBranchPattern(rule.Pattern, branch) {
			matched = append(matched, rule)
		}
	}
	if len(matched) == 0 {
		return nil
	}

	var incoming manifest.Ref
	_ = json.Unmarshal(newRefBody, &incoming)

	// Allow initial bootstrap push to an empty branch even when require_pr is set
	// so newly created repos with default main protection can receive their first push.
	existingRef, _, existErr := manifest.ReadRef(ctx, st, branch)
	branchExists := existErr == nil

	for _, rule := range matched {
		if rule.RequirePR && branchExists {
			return fmt.Errorf("branch %q is protected (rule %q): direct pushes are disabled; open a pull request", branch, rule.Pattern)
		}
		if !rule.AllowForcePush && branchExists && incoming.Snapshot != "" && existingRef.Snapshot != "" && existingRef.Snapshot != incoming.Snapshot {
			ok, err := manifest.IsAncestor(ctx, st, existingRef.Snapshot, incoming.Snapshot)
			if err != nil || !ok {
				return fmt.Errorf("branch %q is protected (rule %q): non-fast-forward force push rejected", branch, rule.Pattern)
			}
		}
		if rule.RequireSigned && incoming.Snapshot != "" {
			snap, err := manifest.ReadSnapshot(ctx, st, incoming.Snapshot)
			if err != nil {
				return fmt.Errorf("branch %q is protected (rule %q): cannot inspect snapshot for signature", branch, rule.Pattern)
			}
			if snap.Signature == nil {
				return fmt.Errorf("branch %q is protected (rule %q): signed commits are required (`furl commit -S`)", branch, rule.Pattern)
			}
		}
	}
	return nil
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

func (s *Server) firePushWebhook(webhookURL, owner, repoName, refPath string, refBody []byte) {
	payload, _ := json.Marshal(map[string]any{
		"event":     "push",
		"owner":     owner,
		"repo":      repoName,
		"ref":       "refs/" + refPath,
		"ref_data":  json.RawMessage(refBody),
		"timestamp": time.Now().UTC(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "furl-hub-webhook/1")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

// --- Repo & Commit Status JSON APIs ---

func (s *Server) handleAPICreateRepo(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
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
	if mode == "byobs" && strings.TrimSpace(body.StorageURI) == "" {
		writeJSONError(w, http.StatusBadRequest, "storage_uri is required for BYOBS repositories")
		return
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
	rp, u, _, ok := s.lookupRepoAuth(w, r, "write")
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
