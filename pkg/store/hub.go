package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HubRef identifies a remote repository hosted on a furl Hub server.
type HubRef struct {
	BaseURL string // e.g. "https://hub.furl.sh" or "http://127.0.0.1:8080"
	Host    string // e.g. "hub.furl.sh" or "127.0.0.1:8080"
	Owner   string
	Repo    string
}

// IsHubURI reports whether uri targets a furl Hub HTTP(S) or hub:// remote.
func IsHubURI(uri string) bool {
	u := strings.TrimSpace(uri)
	return strings.HasPrefix(u, "https://") ||
		strings.HasPrefix(u, "http://") ||
		strings.HasPrefix(u, "hub://")
}

// ParseHubURI parses https://<host>/<owner>/<repo>, http://<host>/<owner>/<repo>,
// or hub://<host>/<owner>/<repo>.
func ParseHubURI(raw string) (HubRef, error) {
	trimmed := strings.TrimSpace(raw)
	if !IsHubURI(trimmed) {
		return HubRef{}, fmt.Errorf("store: not a hub remote uri: %q", raw)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return HubRef{}, fmt.Errorf("store: parse hub uri %q: %w", raw, err)
	}
	if u.Host == "" {
		return HubRef{}, fmt.Errorf("store: hub uri missing host: %q", raw)
	}
	scheme := u.Scheme
	if scheme == "hub" {
		hostOnly := strings.ToLower(u.Hostname())
		if hostOnly == "localhost" || hostOnly == "127.0.0.1" || hostOnly == "::1" {
			scheme = "http"
		} else {
			scheme = "https"
		}
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return HubRef{}, fmt.Errorf("store: hub uri must be <scheme>://<host>/<owner>/<repo>, got %q", raw)
	}
	owner := parts[0]
	repoName := strings.TrimSuffix(parts[1], ".furl")
	if repoName == "" {
		return HubRef{}, fmt.Errorf("store: hub uri missing repo name: %q", raw)
	}
	return HubRef{
		BaseURL: scheme + "://" + u.Host,
		Host:    u.Host,
		Owner:   owner,
		Repo:    repoName,
	}, nil
}

// Hub is a Store backed by a furl Hub control plane whose immutable data plane
// reads and writes directly against object storage (R2/S3/GCS) via short-lived
// presigned URLs, while mutable refs go through the Hub for branch protection
// and atomic CAS.
//
// Boundary contract (docs/07-hub-and-store-boundary.md): pkg/repo talks
// only to store.Store; all Hub HTTP / presigned-URL transport details (including
// future small-object batching/inlining) stay encapsulated inside this backend.
type Hub struct {
	ref    HubRef
	token  string
	client *http.Client

	putMu       sync.Mutex
	putURLCache map[string]cachedSignedURL

	getMu       sync.Mutex
	getURLCache map[string]cachedSignedURL
}

type cachedSignedURL struct {
	pr      PresignedRequest
	expires time.Time
	created time.Time
}

const (
	signBatchMaxKeys = 100
	// Hub presigns with a 15-minute TTL; cache conservatively for 10 minutes.
	putURLCacheTTL        = 10 * time.Minute
	maxGetURLCacheEntries = 4096

	hubListPageLimit = 1000
	hubListMaxPages  = 1000
)

// NewHub constructs a Hub remote store for uri using an optional bearer token.
func NewHub(uri, token string, client *http.Client) (*Hub, error) {
	ref, err := ParseHubURI(uri)
	if err != nil {
		return nil, err
	}
	if client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = 256
		tr.MaxIdleConnsPerHost = 128
		tr.ForceAttemptHTTP2 = true
		client = &http.Client{
			Timeout:   5 * time.Minute,
			Transport: tr,
		}
	}
	return &Hub{
		ref:    ref,
		token:  strings.TrimSpace(token),
		client: client,
	}, nil
}

// Ref returns the parsed Hub repository coordinates.
func (h *Hub) Ref() HubRef { return h.ref }

func (h *Hub) repoAPI(suffix string) string {
	return fmt.Sprintf("%s/api/v1/repos/%s/%s%s",
		h.ref.BaseURL,
		url.PathEscape(h.ref.Owner),
		url.PathEscape(h.ref.Repo),
		suffix,
	)
}

func (h *Hub) setAuth(req *http.Request) {
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
}

type hubErrorResponse struct {
	Error string `json:"error"`
}

type hubHTTPStatusError struct {
	status int
	msg    string
}

func (e *hubHTTPStatusError) Error() string {
	if e.msg != "" {
		return fmt.Sprintf("hub http %d: %s", e.status, e.msg)
	}
	return fmt.Sprintf("hub http %d", e.status)
}

func (e *hubHTTPStatusError) HTTPStatusCode() int { return e.status }

func decodeHubError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	msg := strings.TrimSpace(string(body))
	var er hubErrorResponse
	if json.Unmarshal(body, &er) == nil && er.Error != "" {
		msg = er.Error
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		var permErr error = ErrPermissionDenied
		if msg != "" {
			permErr = fmt.Errorf("%w: %s", ErrPermissionDenied, msg)
		}
		return fmt.Errorf("%w (run `furl hub login` to authenticate)", permErr)
	case http.StatusNotFound:
		if msg != "" {
			return fmt.Errorf("%w: %s", ErrNotFound, msg)
		}
		return ErrNotFound
	case http.StatusConflict:
		if msg != "" {
			return fmt.Errorf("%w: %s", ErrAlreadyExists, msg)
		}
		return ErrAlreadyExists
	case http.StatusPreconditionFailed:
		if msg != "" {
			return fmt.Errorf("%w: %s", ErrPreconditionFailed, msg)
		}
		return ErrPreconditionFailed
	default:
		return &hubHTTPStatusError{status: resp.StatusCode, msg: msg}
	}
}

func isRefKey(key string) bool {
	return strings.HasPrefix(key, "refs/")
}

func escapeKeyPath(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func (h *Hub) signObject(ctx context.Context, endpoint, key string) (PresignedRequest, error) {
	payload, err := json.Marshal(struct {
		Key string `json:"key"`
	}{Key: key})
	if err != nil {
		return PresignedRequest{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.repoAPI(endpoint), bytes.NewReader(payload))
	if err != nil {
		return PresignedRequest{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	h.setAuth(req)

	resp, err := h.client.Do(req)
	if err != nil {
		return PresignedRequest{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return PresignedRequest{}, decodeHubError(resp)
	}
	var pr PresignedRequest
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return PresignedRequest{}, fmt.Errorf("store: decode hub sign response: %w", err)
	}
	expectedMethod := http.MethodPut
	if strings.HasSuffix(endpoint, "/sign-get") {
		expectedMethod = http.MethodGet
	}
	return h.validatePresignedRequest(pr, expectedMethod)
}

func (h *Hub) validatePresignedRequest(pr PresignedRequest, expectedMethod string) (PresignedRequest, error) {
	if pr.URL == "" {
		return PresignedRequest{}, fmt.Errorf("store: hub returned empty signed url")
	}
	if strings.HasPrefix(pr.URL, "/") {
		pr.URL = h.ref.BaseURL + pr.URL
	}
	u, err := url.Parse(pr.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return PresignedRequest{}, fmt.Errorf("store: hub returned unsafe presigned url %q", pr.URL)
	}
	method := strings.ToUpper(strings.TrimSpace(pr.Method))
	if method == "" {
		method = expectedMethod
	}
	if method != expectedMethod {
		return PresignedRequest{}, fmt.Errorf("store: hub returned unexpected presigned method %q, want %s", pr.Method, expectedMethod)
	}
	pr.Method = method
	return pr, nil
}

// PrefetchPutURLs batch-presigns upcoming PutIfAbsent keys in chunks of 100 in
// one control-plane RTT per chunk and caches them for PutIfAbsent to consume.
// Older Hub servers without /objects/sign-batch return 404/405 and degrade
// cleanly to nil (PutIfAbsent falls back to /objects/sign-put).
func (h *Hub) PrefetchPutURLs(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	for _, key := range keys {
		if err := ValidateKey(key); err != nil {
			return err
		}
	}
	for start := 0; start < len(keys); start += signBatchMaxKeys {
		end := start + signBatchMaxKeys
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		payload, err := json.Marshal(struct {
			Op   string   `json:"op"`
			Keys []string `json:"keys"`
		}{Op: "put", Keys: batch})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.repoAPI("/objects/sign-batch"), bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		h.setAuth(req)
		resp, err := h.client.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil
		}
		if resp.StatusCode != http.StatusOK {
			err := decodeHubError(resp)
			_ = resp.Body.Close()
			return err
		}
		var br struct {
			URLs map[string]PresignedRequest `json:"urls"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&br)
		_ = resp.Body.Close()
		if decErr != nil {
			return fmt.Errorf("store: decode hub sign-batch response: %w", decErr)
		}
		validated := make(map[string]PresignedRequest, len(batch))
		for _, key := range batch {
			pr, ok := br.URLs[key]
			if !ok {
				return fmt.Errorf("store: hub sign-batch missing key %q", key)
			}
			vpr, verr := h.validatePresignedRequest(pr, http.MethodPut)
			if verr != nil {
				return verr
			}
			validated[key] = vpr
		}
		now := time.Now()
		expires := now.Add(putURLCacheTTL)
		h.putMu.Lock()
		if h.putURLCache == nil {
			h.putURLCache = make(map[string]cachedSignedURL, len(batch))
		}
		for key, pr := range validated {
			h.putURLCache[key] = cachedSignedURL{pr: pr, expires: expires, created: now}
		}
		h.putMu.Unlock()
	}
	return nil
}

func (h *Hub) takePutURL(key string) (PresignedRequest, bool) {
	h.putMu.Lock()
	defer h.putMu.Unlock()
	entry, ok := h.putURLCache[key]
	if !ok {
		return PresignedRequest{}, false
	}
	delete(h.putURLCache, key)
	if time.Now().After(entry.expires) {
		return PresignedRequest{}, false
	}
	return entry.pr, true
}

// PrefetchGetURLs batch-presigns upcoming Get/GetRange keys in chunks of 100
// in one control-plane RTT per chunk and caches them for Get/GetRange to
// reuse. Older Hub servers without /objects/sign-batch return 404/405 and
// degrade cleanly to nil (Get/GetRange fall back to /objects/sign-get).
func (h *Hub) PrefetchGetURLs(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	for _, key := range keys {
		if err := ValidateKey(key); err != nil {
			return err
		}
	}
	now := time.Now()
	seen := make(map[string]struct{}, len(keys))
	pending := make([]string, 0, len(keys))
	h.getMu.Lock()
	for _, key := range keys {
		if isRefKey(key) {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if entry, ok := h.getURLCache[key]; ok && now.Before(entry.expires) {
			continue
		}
		pending = append(pending, key)
	}
	h.getMu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	if len(pending) > maxGetURLCacheEntries {
		pending = pending[:maxGetURLCacheEntries]
	}
	for start := 0; start < len(pending); start += signBatchMaxKeys {
		end := start + signBatchMaxKeys
		if end > len(pending) {
			end = len(pending)
		}
		batch := pending[start:end]
		payload, err := json.Marshal(struct {
			Op   string   `json:"op"`
			Keys []string `json:"keys"`
		}{Op: "get", Keys: batch})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.repoAPI("/objects/sign-batch"), bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		h.setAuth(req)
		resp, err := h.client.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil
		}
		if resp.StatusCode != http.StatusOK {
			err := decodeHubError(resp)
			_ = resp.Body.Close()
			return err
		}
		var br struct {
			URLs map[string]PresignedRequest `json:"urls"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&br)
		_ = resp.Body.Close()
		if decErr != nil {
			return fmt.Errorf("store: decode hub sign-batch response: %w", decErr)
		}
		validated := make(map[string]PresignedRequest, len(batch))
		for _, key := range batch {
			pr, ok := br.URLs[key]
			if !ok {
				return fmt.Errorf("store: hub sign-batch missing key %q", key)
			}
			vpr, verr := h.validatePresignedRequest(pr, http.MethodGet)
			if verr != nil {
				return verr
			}
			validated[key] = vpr
		}
		storedAt := time.Now()
		expires := storedAt.Add(putURLCacheTTL)
		h.getMu.Lock()
		if h.getURLCache == nil {
			h.getURLCache = make(map[string]cachedSignedURL, len(batch))
		}
		for key, pr := range validated {
			h.getURLCache[key] = cachedSignedURL{pr: pr, expires: expires, created: storedAt}
		}
		h.pruneGetURLCacheLocked(storedAt)
		h.getMu.Unlock()
	}
	return nil
}

func (h *Hub) pruneGetURLCacheLocked(now time.Time) {
	for key, entry := range h.getURLCache {
		if now.After(entry.expires) {
			delete(h.getURLCache, key)
		}
	}
	for len(h.getURLCache) > maxGetURLCacheEntries {
		var (
			oldestKey string
			oldest    time.Time
			first     = true
		)
		for key, entry := range h.getURLCache {
			if first || entry.created.Before(oldest) {
				oldestKey, oldest, first = key, entry.created, false
			}
		}
		delete(h.getURLCache, oldestKey)
	}
}

func (h *Hub) peekGetURL(key string) (PresignedRequest, bool) {
	h.getMu.Lock()
	defer h.getMu.Unlock()
	entry, ok := h.getURLCache[key]
	if !ok {
		return PresignedRequest{}, false
	}
	if time.Now().After(entry.expires) {
		delete(h.getURLCache, key)
		return PresignedRequest{}, false
	}
	return entry.pr, true
}

func (h *Hub) storeGetURL(key string, pr PresignedRequest) {
	now := time.Now()
	h.getMu.Lock()
	if h.getURLCache == nil {
		h.getURLCache = make(map[string]cachedSignedURL, 1)
	}
	h.getURLCache[key] = cachedSignedURL{pr: pr, expires: now.Add(putURLCacheTTL), created: now}
	h.pruneGetURLCacheLocked(now)
	h.getMu.Unlock()
}

func (h *Hub) evictGetURL(key string) {
	h.getMu.Lock()
	delete(h.getURLCache, key)
	h.getMu.Unlock()
}

// getSignedURL returns a cached presigned GET request when available, else
// signs one via /objects/sign-get and caches it. The bool reports whether the
// returned request came from the cache.
func (h *Hub) getSignedURL(ctx context.Context, key string) (PresignedRequest, bool, error) {
	if pr, ok := h.peekGetURL(key); ok {
		return pr, true, nil
	}
	pr, err := h.signObject(ctx, "/objects/sign-get", key)
	if err != nil {
		return PresignedRequest{}, false, err
	}
	h.storeGetURL(key, pr)
	return pr, false, nil
}

// PreflightPush checks write access and branch protection rules on the Hub in
// one lightweight round-trip before uploading any packs or listing objects.
// Falls back cleanly (returns nil) on older Hub servers returning 404 for the
// preflight endpoint.
func (h *Hub) PreflightPush(ctx context.Context, branch string, signed bool) error {
	if err := ValidateRefName(branch); err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		Branch string `json:"branch"`
		Signed bool   `json:"signed"`
	}{
		Branch: branch,
		Signed: signed,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.repoAPI("/preflight"), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	h.setAuth(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	// Backwards-compatible fallback if talking to an older Hub without /preflight,
	// unless the error body explicitly indicates the repository itself was not found.
	if resp.StatusCode == http.StatusNotFound {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var er hubErrorResponse
		if json.Unmarshal(body, &er) == nil && er.Error != "" {
			return fmt.Errorf("%w: %s", ErrNotFound, er.Error)
		}
		return nil
	}
	return decodeHubError(resp)
}

func (h *Hub) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := ValidateKey(key); err != nil {
		return nil, "", err
	}
	if isRefKey(key) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.repoAPI("/refs/"+escapeKeyPath(strings.TrimPrefix(key, "refs/"))), nil)
		if err != nil {
			return nil, "", err
		}
		h.setAuth(req)
		resp, err := h.client.Do(req)
		if err != nil {
			return nil, "", err
		}
		if resp.StatusCode != http.StatusOK {
			err := decodeHubError(resp)
			_ = resp.Body.Close()
			return nil, "", err
		}
		return resp.Body, normalizeHubETag(resp.Header.Get("ETag")), nil
	}

	pr, cached, err := h.getSignedURL(ctx, key)
	if err != nil {
		return nil, "", err
	}
	for attempt := 0; ; attempt++ {
		req, err := newPresignedGetRequest(ctx, pr)
		if err != nil {
			return nil, "", err
		}
		resp, err := h.client.Do(req)
		if err != nil {
			return nil, "", err
		}
		if resp.StatusCode == http.StatusForbidden && cached && attempt == 0 {
			// Cached presigned URLs can expire or skew against server clocks;
			// evict and re-sign once before surfacing the error.
			_ = resp.Body.Close()
			h.evictGetURL(key)
			pr, err = h.signObject(ctx, "/objects/sign-get", key)
			if err != nil {
				return nil, "", err
			}
			h.storeGetURL(key, pr)
			cached = false
			continue
		}
		if resp.StatusCode != http.StatusOK {
			err := decodeHubError(resp)
			_ = resp.Body.Close()
			return nil, "", err
		}
		return resp.Body, normalizeHubETag(resp.Header.Get("ETag")), nil
	}
}

// normalizeHubETag strips HTTP weak-validator prefixes and quotes from an ETag
// header. Proxies in front of Hub (Cloudflare in front of Cloud Run) rewrite
// strong ETags to W/"..." on compressed responses; echoing that value back in
// If-Match never matches the backend object and breaks conditional ref CAS.
func normalizeHubETag(raw string) string {
	tag := strings.TrimSpace(raw)
	if len(tag) >= 2 && (tag[:2] == "W/" || tag[:2] == "w/") {
		tag = strings.TrimSpace(tag[2:])
	}
	return strings.Trim(tag, `"`)
}

func newPresignedGetRequest(ctx context.Context, pr PresignedRequest) (*http.Request, error) {
	method := pr.Method
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, pr.URL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range pr.Headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

func (h *Hub) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("store: negative range")
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	pr, cached, err := h.getSignedURL(ctx, key)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		req, err := newPresignedGetRequest(ctx, pr)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
		resp, err := h.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusForbidden && cached && attempt == 0 {
			_ = resp.Body.Close()
			h.evictGetURL(key)
			pr, err = h.signObject(ctx, "/objects/sign-get", key)
			if err != nil {
				return nil, err
			}
			h.storeGetURL(key, pr)
			cached = false
			continue
		}
		if resp.StatusCode == http.StatusPartialContent {
			return resp.Body, nil
		}
		if resp.StatusCode == http.StatusOK {
			// Some servers return 200 for full-body responses; slice to requested
			// range after bounding how much of the body we are willing to buffer.
			const maxRangeFullBodyBytes = 64 << 20
			data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxRangeFullBodyBytes))
			_ = resp.Body.Close()
			if rerr != nil {
				return nil, rerr
			}
			if offset >= int64(len(data)) {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			end := offset + length
			if end > int64(len(data)) {
				end = int64(len(data))
			}
			return io.NopCloser(bytes.NewReader(data[offset:end])), nil
		}
		err = decodeHubError(resp)
		_ = resp.Body.Close()
		return nil, err
	}
}

func (h *Hub) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	if isRefKey(key) {
		tag, err := h.CompareAndSwap(ctx, key, "", r)
		if errors.Is(err, ErrPreconditionFailed) {
			return "", ErrAlreadyExists
		}
		return tag, err
	}

	pr, cached := h.takePutURL(key)
	if !cached {
		var err error
		pr, err = h.signObject(ctx, "/objects/sign-put", key)
		if err != nil {
			return "", err
		}
	}
	body, size, cleanup, err := sizedSeekableBody(r)
	if err != nil {
		return "", err
	}
	defer cleanup()

	method := pr.Method
	if method == "" {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, pr.URL, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = size
	for k, v := range pr.Headers {
		req.Header.Set(k, v)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
		return "", ErrAlreadyExists
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return "", decodeHubError(resp)
	}
	return normalizeHubETag(resp.Header.Get("ETag")), nil
}

func (h *Hub) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	body, size, cleanup, err := sizedSeekableBody(r)
	if err != nil {
		return "", err
	}
	defer cleanup()

	var target string
	if isRefKey(key) {
		target = h.repoAPI("/refs/" + escapeKeyPath(strings.TrimPrefix(key, "refs/")))
	} else {
		target = h.repoAPI("/objects/cas/" + escapeKeyPath(key))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = size
	if expectedETag == "" {
		req.Header.Set("If-None-Match", "*")
	} else {
		req.Header.Set("If-Match", quoteETag(expectedETag))
	}
	h.setAuth(req)

	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusConflict && expectedETag == "" {
		return "", ErrAlreadyExists
	}
	if resp.StatusCode == http.StatusPreconditionFailed {
		if expectedETag == "" {
			return "", ErrAlreadyExists
		}
		return "", ErrPreconditionFailed
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", decodeHubError(resp)
	}
	return normalizeHubETag(resp.Header.Get("ETag")), nil
}

type hubListResponse struct {
	Objects        []hubObjectJSON `json:"objects"`
	Truncated      bool            `json:"truncated"`
	NextStartAfter string          `json:"next_start_after"`
}

type hubObjectJSON struct {
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	ETag         string    `json:"etag"`
	LastModified time.Time `json:"last_modified"`
}

func (h *Hub) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	return h.ListAfter(ctx, prefix, "")
}

// ListAfter pages through GET /objects using limit + next_start_after until
// the Hub reports truncated=false. Older Hub servers ignore limit and return
// everything with truncated=false, which completes in a single page.
func (h *Hub) ListAfter(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	var out []ObjectInfo
	cursor := startAfter
	for page := 0; page < hubListMaxPages; page++ {
		objs, truncated, next, err := h.listObjects(ctx, prefix, cursor)
		if err != nil {
			return nil, err
		}
		out = append(out, objs...)
		if !truncated {
			return out, nil
		}
		if next == "" || next <= cursor {
			return nil, fmt.Errorf("store: hub list pagination did not advance (cursor %q, next %q)", cursor, next)
		}
		cursor = next
	}
	return nil, fmt.Errorf("store: hub list exceeded %d pages", hubListMaxPages)
}

func (h *Hub) listObjects(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, bool, string, error) {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(hubListPageLimit))
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if startAfter != "" {
		q.Set("after", startAfter)
	}
	endpoint := h.repoAPI("/objects") + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, "", err
	}
	h.setAuth(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, false, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false, "", decodeHubError(resp)
	}
	var lr hubListResponse
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		return nil, false, "", fmt.Errorf("store: decode hub list response: %w", err)
	}
	out := make([]ObjectInfo, len(lr.Objects))
	for i, o := range lr.Objects {
		out[i] = ObjectInfo{
			Key:          o.Key,
			Size:         o.Size,
			ETag:         normalizeHubETag(o.ETag),
			LastModified: o.LastModified,
		}
	}
	return out, lr.Truncated, lr.NextStartAfter, nil
}

func (h *Hub) Delete(ctx context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, h.repoAPI("/objects/"+escapeKeyPath(key)), nil)
	if err != nil {
		return err
	}
	h.setAuth(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return nil
	}
	return decodeHubError(resp)
}

func sizedSeekableBody(r io.Reader) (io.Reader, int64, func(), error) {
	switch v := r.(type) {
	case *bytes.Reader:
		return v, int64(v.Len()), func() {}, nil
	case *bytes.Buffer:
		b := v.Bytes()
		return bytes.NewReader(b), int64(len(b)), func() {}, nil
	case *strings.Reader:
		return v, int64(v.Len()), func() {}, nil
	case *os.File:
		cur, err := v.Seek(0, io.SeekCurrent)
		if err == nil {
			if fi, serr := v.Stat(); serr == nil {
				return v, fi.Size() - cur, func() {}, nil
			}
		}
	}
	tmp, err := os.CreateTemp("", "furl-hub-body-*")
	if err != nil {
		return nil, 0, nil, err
	}
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
	n, err := io.Copy(tmp, r)
	if err != nil {
		cleanup()
		return nil, 0, nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, 0, nil, err
	}
	return tmp, n, cleanup, nil
}
