package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

const (
	maxShareJSONBytes  = 8 << 20
	maxShareAssets     = 64
	maxShareAssetBytes = 2 << 20
	minShareTTL        = time.Hour
	maxShareTTL        = 30 * 24 * time.Hour
	defaultShareTTL    = maxShareTTL
	shareIDLength      = 10
)

const shareIDAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

var shareAssetNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

type sharedDiffAssetInput struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	DataBase64  string `json:"data_base64"`
}

type sharedDiffUpload struct {
	Title  string                 `json:"title,omitempty"`
	TTL    string                 `json:"ttl,omitempty"`
	Report diff.Report            `json:"report"`
	Assets []sharedDiffAssetInput `json:"assets,omitempty"`
}

type sharedDiffAssetMeta struct {
	Name string
	Data []byte
}

type shareRateLimiter struct {
	mu           sync.Mutex
	buckets      map[string]*shareBucket
	capacity     float64
	refillPerSec float64
	lastSweep    time.Time
}

type shareBucket struct {
	tokens float64
	last   time.Time
}

func newShareRateLimiter(capacity float64, window time.Duration) *shareRateLimiter {
	if capacity <= 0 {
		capacity = 20
	}
	if window <= 0 {
		window = time.Hour
	}
	return &shareRateLimiter{
		buckets:      make(map[string]*shareBucket),
		capacity:     capacity,
		refillPerSec: capacity / window.Seconds(),
	}
}

func (l *shareRateLimiter) allow(key string, now time.Time) bool {
	if l == nil {
		return true
	}
	const maxBuckets = 8192
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) > 4096 && now.Sub(l.lastSweep) >= time.Minute {
		l.lastSweep = now
		for k, b := range l.buckets {
			if now.Sub(b.last) > 3*time.Hour {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxBuckets {
			// Hard cap: evict stale/oldest entries so memory stays strictly bounded.
			var oldestKey string
			var oldestTime time.Time
			for k, v := range l.buckets {
				if now.Sub(v.last) > 3*time.Hour {
					delete(l.buckets, k)
					continue
				}
				if oldestKey == "" || v.last.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.last
				}
			}
			if len(l.buckets) >= maxBuckets && oldestKey != "" {
				delete(l.buckets, oldestKey)
			}
		}
		b = &shareBucket{tokens: l.capacity, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * l.refillPerSec
		if b.tokens > l.capacity {
			b.tokens = l.capacity
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func shareRequestIP(r *http.Request) string {
	addr := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
		return host
	}
	if addr != "" {
		return addr
	}
	return "unknown"
}

func parseShareTTL(raw string) (time.Duration, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return defaultShareTTL, nil
	}
	var d time.Duration
	if len(s) > 1 && (strings.HasSuffix(s, "d") || strings.HasSuffix(s, "w")) {
		unit := 24 * time.Hour
		if strings.HasSuffix(s, "w") {
			unit = 7 * 24 * time.Hour
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-1]), 64)
		if err != nil {
			return 0, fmt.Errorf("invalid ttl %q", raw)
		}
		d = time.Duration(n * float64(unit))
	} else {
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("invalid ttl %q (examples: 24h, 7d, 30d)", raw)
		}
		d = parsed
	}
	if d < minShareTTL {
		return 0, fmt.Errorf("ttl must be at least 1h")
	}
	if d > maxShareTTL {
		return 0, fmt.Errorf("ttl must be at most 30d")
	}
	return d, nil
}

func validShareAssetName(name string) bool {
	if !shareAssetNameRE.MatchString(name) {
		return false
	}
	return !strings.Contains(name, "..")
}

func shareAssetContentType(name string) (string, bool) {
	switch strings.ToLower(path.Ext(name)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".webp":
		return "image/webp", true
	default:
		return "", false
	}
}

func normalizeContentType(ct string) string {
	ct = strings.TrimSpace(ct)
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func shareAssetMagicOK(contentType string, data []byte) bool {
	switch contentType {
	case "image/png":
		return bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	case "image/jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case "image/webp":
		return len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	default:
		return false
	}
}

func newShareID() (string, error) {
	var raw [shareIDLength]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	out := make([]byte, shareIDLength)
	for i, b := range raw {
		out[i] = shareIDAlphabet[int(b)%len(shareIDAlphabet)]
	}
	return string(out), nil
}

func sanitizeShareTitle(raw string, report *diff.Report) string {
	t := strings.TrimSpace(raw)
	t = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, t)
	t = strings.Join(strings.Fields(t), " ")
	if t == "" {
		t = defaultShareTitle(report)
	}
	if r := []rune(t); len(r) > 200 {
		t = string(r[:200])
	}
	return t
}

func defaultShareTitle(report *diff.Report) string {
	if report != nil {
		from := strings.TrimSpace(report.From)
		to := strings.TrimSpace(report.To)
		if from != "" || to != "" {
			if from == "" {
				from = "?"
			}
			if to == "" {
				to = "?"
			}
			return fmt.Sprintf("furl diff %s -> %s", from, to)
		}
		if len(report.Files) > 0 {
			return "furl diff: " + report.Files[0].Path
		}
	}
	return "Shared furl diff"
}

func sanitizeSharedReport(in *diff.Report, allowedAssets map[string]bool) diff.Report {
	keep := func(name string) string {
		name = strings.TrimSpace(name)
		if name != "" && allowedAssets[name] {
			return name
		}
		return ""
	}
	out := diff.Report{Version: 1, From: in.From, To: in.To, Files: make([]diff.FileDiff, len(in.Files))}
	for i, f := range in.Files {
		fc := f
		switch fc.Status {
		case diff.StatusAdded, diff.StatusDeleted, diff.StatusModified:
		default:
			if fc.Status == "" {
				fc.Status = diff.StatusModified
			}
		}
		if len(f.Sections) > 0 {
			fc.Sections = make([]diff.Section, len(f.Sections))
			for j, sec := range f.Sections {
				sc := sec
				sc.OldFile = keep(sc.OldFile)
				sc.NewFile = keep(sc.NewFile)
				sc.DiffFile = keep(sc.DiffFile)
				fc.Sections[j] = sc
			}
		}
		out.Files[i] = fc
	}
	return out
}

// --- POST /api/v1/diffs/share ---

func (s *Server) handleAPIShareDiff(w http.ResponseWriter, r *http.Request) {
	if s.shareLimiter != nil && !s.shareLimiter.allow(shareRequestIP(r), time.Now()) {
		w.Header().Set("Retry-After", "3600")
		writeJSONError(w, http.StatusTooManyRequests, "rate limit exceeded: too many shared diffs from this IP")
		return
	}
	if s.managedStore == nil {
		writeJSONError(w, http.StatusInternalServerError, "managed blob store is not configured")
		return
	}

	if r.ContentLength > maxShareJSONBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "shared diff payload exceeds 8 MiB limit")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxShareJSONBytes)
	var up sharedDiffUpload
	if err := json.NewDecoder(r.Body).Decode(&up); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "shared diff payload exceeds 8 MiB limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	ttl, err := parseShareTTL(up.TTL)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if up.Report.Version == 0 {
		up.Report.Version = 1
	}
	if up.Report.Version != 1 {
		writeJSONError(w, http.StatusBadRequest, "unsupported diff report version (want v1)")
		return
	}
	if len(up.Assets) > maxShareAssets {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("too many image assets (max %d)", maxShareAssets))
		return
	}

	assetNames := make(map[string]bool, len(up.Assets))
	assets := make([]sharedDiffAssetMeta, 0, len(up.Assets))
	for _, in := range up.Assets {
		name := strings.TrimSpace(in.Name)
		if !validShareAssetName(name) {
			writeJSONError(w, http.StatusBadRequest, "invalid asset name")
			return
		}
		if assetNames[name] {
			writeJSONError(w, http.StatusBadRequest, "duplicate asset name: "+name)
			return
		}
		wantCT, ok := shareAssetContentType(name)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "unsupported image asset type (allowed: png, jpeg, webp)")
			return
		}
		gotCT := normalizeContentType(in.ContentType)
		if gotCT != wantCT {
			writeJSONError(w, http.StatusBadRequest, "asset content_type must match allowlisted image type: "+wantCT)
			return
		}
		encoded := strings.TrimSpace(in.DataBase64)
		if encoded == "" {
			writeJSONError(w, http.StatusBadRequest, "asset data_base64 is required")
			return
		}
		if len(encoded) > base64.StdEncoding.EncodedLen(maxShareAssetBytes)+8 {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "image asset exceeds 2 MiB limit")
			return
		}
		data, decErr := base64.StdEncoding.DecodeString(encoded)
		if decErr != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid base64 image asset")
			return
		}
		if len(data) == 0 {
			writeJSONError(w, http.StatusBadRequest, "image asset is empty")
			return
		}
		if len(data) > maxShareAssetBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "image asset exceeds 2 MiB limit")
			return
		}
		if !shareAssetMagicOK(wantCT, data) {
			writeJSONError(w, http.StatusBadRequest, "image asset bytes do not match its content type")
			return
		}
		assetNames[name] = true
		assets = append(assets, sharedDiffAssetMeta{Name: name, Data: data})
	}

	title := sanitizeShareTitle(up.Title, &up.Report)
	report := sanitizeSharedReport(&up.Report, assetNames)
	reportJSON, err := json.Marshal(report)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not encode diff report")
		return
	}
	if len(reportJSON) > maxShareJSONBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "shared diff report exceeds 8 MiB limit")
		return
	}

	createdBy := ""
	if u := userFromContext(r.Context()); u != nil {
		createdBy = u.ID
	}
	expiresAt := time.Now().UTC().Add(ttl)
	base := s.baseURL(r)

	var shortID string
	for attempt := 0; attempt < 5 && shortID == ""; attempt++ {
		id, idErr := newShareID()
		if idErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not allocate share id")
			return
		}
		prefix := "shared-diffs/" + id + "/"
		reportKey := prefix + "report.json"
		written := make([]string, 0, len(assets)+1)
		cleanup := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, key := range written {
				_ = s.managedStore.Delete(ctx, key)
			}
		}
		conflict := false
		for _, asset := range assets {
			key := prefix + "assets/" + asset.Name
			if _, putErr := s.managedStore.PutIfAbsent(r.Context(), key, bytes.NewReader(asset.Data)); putErr != nil {
				cleanup()
				if errors.Is(putErr, store.ErrAlreadyExists) {
					conflict = true
					break
				}
				writeJSONError(w, http.StatusInternalServerError, "could not store diff asset")
				return
			}
			written = append(written, key)
		}
		if conflict {
			continue
		}
		if _, putErr := s.managedStore.PutIfAbsent(r.Context(), reportKey, bytes.NewReader(reportJSON)); putErr != nil {
			cleanup()
			if errors.Is(putErr, store.ErrAlreadyExists) {
				continue
			}
			writeJSONError(w, http.StatusInternalServerError, "could not store diff report")
			return
		}
		written = append(written, reportKey)
		exp := expiresAt
		if _, dbErr := s.db.CreateSharedDiff(r.Context(), db.SharedDiff{
			ShortID:   id,
			BlobKey:   reportKey,
			Title:     title,
			CreatedBy: createdBy,
			ExpiresAt: &exp,
		}); dbErr != nil {
			cleanup()
			if errors.Is(dbErr, db.ErrConflict) {
				continue
			}
			writeJSONError(w, http.StatusInternalServerError, "could not save shared diff metadata")
			return
		}
		shortID = id
	}

	if shortID == "" {
		writeJSONError(w, http.StatusInternalServerError, "could not allocate a unique share id")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         shortID,
		"url":        base + "/d/" + shortID,
		"og_image":   base + "/og/d/" + shortID + ".png",
		"expires_at": expiresAt.UTC().Format(time.RFC3339),
	})
}

// --- Shared diff lookup/render ---

func (s *Server) getSharedDiffMeta(ctx context.Context, shortID string) (*db.SharedDiff, bool) {
	shortID = strings.TrimSpace(shortID)
	if shortID == "" || len(shortID) > 64 || s.managedStore == nil {
		return nil, false
	}
	sd, err := s.db.GetSharedDiff(ctx, shortID)
	if err != nil {
		return nil, false
	}
	if sd.ExpiresAt != nil && time.Now().UTC().After(*sd.ExpiresAt) {
		return nil, false
	}
	return sd, true
}

func (s *Server) loadSharedDiffReport(ctx context.Context, sd *db.SharedDiff) (*diff.Report, bool) {
	if s.managedStore == nil || sd == nil {
		return nil, false
	}
	rc, _, err := s.managedStore.Get(ctx, sd.BlobKey)
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxShareJSONBytes+1))
	if err != nil || len(data) > maxShareJSONBytes {
		return nil, false
	}
	var report diff.Report
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, false
	}
	if report.Version == 0 {
		report.Version = 1
	}
	return &report, true
}

func (s *Server) listSharedDiffAssets(ctx context.Context, shortID string) map[string]bool {
	out := map[string]bool{}
	if s.managedStore == nil {
		return out
	}
	prefix := "shared-diffs/" + shortID + "/assets/"
	infos, err := s.managedStore.List(ctx, prefix)
	if err != nil {
		return out
	}
	for _, info := range infos {
		name := strings.TrimPrefix(info.Key, prefix)
		if name != "" && validShareAssetName(name) {
			out[name] = true
		}
	}
	return out
}

type sharedFormatCount struct {
	Adapter string
	Count   int
}

type sharedSectionView struct {
	Kind      string
	Title     string
	SecKey    string
	Hunks     []diff.TextHunk
	TextHunks []WebDiffHunk
	Items     []diff.KVItem
	KVRows    []WebDiffKVRow
	Columns   []string
	Rows      [][]string
	TableRows []WebDiffRow
	Truncated bool
	OldURL    string
	NewURL    string
	DiffURL   string
	Width     int
	Height    int
	ImageMeta string
	Body      string
}

type sharedFileView struct {
	Path     string
	Slug     string
	Status   string
	Adapter  string
	Summary  string
	Warning  string
	Sections []sharedSectionView
}

type sharedDiffView struct {
	ShortID        string
	Title          string
	From           string
	To             string
	FileCount      int
	Formats        []sharedFormatCount
	Files          []sharedFileView
	CreatedAt      time.Time
	ExpiresAt      *time.Time
	ExpiresAtLabel string
}

func collectFormatCounts(report *diff.Report) []sharedFormatCount {
	if report == nil {
		return nil
	}
	var out []sharedFormatCount
	idx := map[string]int{}
	for _, f := range report.Files {
		a := strings.TrimSpace(f.Adapter)
		if a == "" {
			a = "file"
		}
		if i, ok := idx[a]; ok {
			out[i].Count++
		} else {
			idx[a] = len(out)
			out = append(out, sharedFormatCount{Adapter: a, Count: 1})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Adapter < out[j].Adapter
	})
	return out
}

func sharedAssetURL(shortID, name string, assetSet map[string]bool) string {
	if name == "" || !assetSet[name] {
		return ""
	}
	return "/d/" + url.PathEscape(shortID) + "/asset/" + url.PathEscape(name)
}

func buildSharedDiffView(shortID string, sd *db.SharedDiff, report *diff.Report, assetSet map[string]bool) sharedDiffView {
	view := sharedDiffView{
		ShortID:   shortID,
		Title:     sanitizeShareTitle(sd.Title, report),
		From:      report.From,
		To:        report.To,
		FileCount: len(report.Files),
		Formats:   collectFormatCounts(report),
		CreatedAt: sd.CreatedAt,
		ExpiresAt: sd.ExpiresAt,
	}
	if sd.ExpiresAt != nil {
		view.ExpiresAtLabel = "Expires " + sd.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")
	} else {
		view.ExpiresAtLabel = "No expiry"
	}
	for _, f := range report.Files {
		slug := diffFileSlug(f.Path)
		fv := sharedFileView{
			Path:    f.Path,
			Slug:    slug,
			Status:  f.Status,
			Adapter: f.Adapter,
			Summary: f.Summary,
			Warning: f.Warning,
		}
		textSecTotal := 0
		for _, sec := range f.Sections {
			if sec.Kind == diff.KindText {
				textSecTotal++
			}
		}
		textSecIdx := 0
		rowCursor := 1
		for _, sec := range f.Sections {
			sv := sharedSectionView{
				Kind:      sec.Kind,
				Title:     sec.Title,
				Hunks:     sec.Hunks,
				Items:     sec.Items,
				Columns:   sec.Columns,
				Rows:      sec.Rows,
				Truncated: sec.Truncated,
				OldURL:    sharedAssetURL(shortID, sec.OldFile, assetSet),
				NewURL:    sharedAssetURL(shortID, sec.NewFile, assetSet),
				DiffURL:   sharedAssetURL(shortID, sec.DiffFile, assetSet),
				Width:     sec.Width,
				Height:    sec.Height,
				Body:      sec.Body,
			}
			if sec.Kind == diff.KindText {
				if textSecTotal > 1 {
					sv.SecKey = fmt.Sprintf("s%d", textSecIdx)
				}
				textSecIdx++
				sv.TextHunks = buildWebTextHunks(slug, sv.SecKey, sec.Hunks)
			}
			if sec.Kind == diff.KindKV {
				sv.KVRows = buildWebKVRows(slug, sec.Items, rowCursor)
				rowCursor += len(sv.KVRows)
			}
			if sec.Kind == diff.KindTable {
				sv.TableRows = buildWebTableRows(slug, sec.Rows, rowCursor)
				rowCursor += len(sv.TableRows)
			}
			var meta []string
			if sec.Width > 0 && sec.Height > 0 {
				meta = append(meta, fmt.Sprintf("%dx%d", sec.Width, sec.Height))
			}
			if sec.DiffPct != nil {
				meta = append(meta, fmt.Sprintf("%.4f%% pixels changed", *sec.DiffPct))
			}
			sv.ImageMeta = strings.Join(meta, " · ")
			fv.Sections = append(fv.Sections, sv)
		}
		view.Files = append(view.Files, fv)
	}
	return view
}

func (s *Server) handleSharedDiffPage(w http.ResponseWriter, r *http.Request) {
	shortID := strings.TrimSpace(r.PathValue("shortID"))
	sd, ok := s.getSharedDiffMeta(r.Context(), shortID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	report, ok := s.loadSharedDiffReport(r.Context(), sd)
	if !ok {
		http.NotFound(w, r)
		return
	}
	assetSet := s.listSharedDiffAssets(r.Context(), shortID)
	view := buildSharedDiffView(shortID, sd, report, assetSet)
	desc := fmt.Sprintf("%d file", len(report.Files))
	if len(report.Files) != 1 {
		desc += "s"
	}
	if report.From != "" || report.To != "" {
		desc += fmt.Sprintf(" · %s → %s", report.From, report.To)
	}
	if len(view.Formats) > 0 {
		parts := make([]string, 0, len(view.Formats))
		for _, fc := range view.Formats {
			parts = append(parts, fmt.Sprintf("%s ×%d", fc.Adapter, fc.Count))
		}
		desc += " · " + strings.Join(parts, ", ")
	}
	base := s.baseURL(r)
	shareURL := base + "/d/" + url.PathEscape(shortID)
	s.render(w, r, "shared_diff.html", map[string]any{
		"Title":         view.Title + " · furl hub",
		"OGTitle":       view.Title,
		"OGDescription": desc,
		"OGImage":       base + "/og/d/" + url.PathEscape(shortID) + ".png",
		"OEmbedURL":     s.oembedDiscoveryURL(base, shareURL),
		"Shared":        view,
		"ShortID":       shortID,
		"ShareURL":      shareURL,
	})
}

func (s *Server) handleSharedDiffAsset(w http.ResponseWriter, r *http.Request) {
	shortID := strings.TrimSpace(r.PathValue("shortID"))
	name := strings.TrimSpace(r.PathValue("name"))
	if !validShareAssetName(name) {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.getSharedDiffMeta(r.Context(), shortID); !ok {
		http.NotFound(w, r)
		return
	}
	contentType, ok := shareAssetContentType(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	key := fmt.Sprintf("shared-diffs/%s/assets/%s", shortID, name)
	rc, _, err := s.managedStore.Get(r.Context(), key)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = io.Copy(w, rc)
}

// --- OpenGraph PNG cards ---

func displayShareHost(base string) string {
	h := strings.TrimPrefix(base, "https://")
	h = strings.TrimPrefix(h, "http://")
	return strings.TrimRight(h, "/")
}

func writeOGPNG(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) serveOGPath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/og/")
	parts := strings.Split(rest, "/")
	switch {
	case rest == "home.png":
		s.handleOGHome(w, r)
	case len(parts) == 2 && parts[0] == "d":
		s.handleOGSharedDiff(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "r":
		s.handleOGRepo(w, r, parts[1], parts[2])
	case len(parts) == 5 && parts[0] == "r" && parts[3] == "pull":
		s.handleOGPullRequest(w, r, parts[1], parts[2], parts[4])
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleOGHome(w http.ResponseWriter, r *http.Request) {
	host := displayShareHost(s.baseURL(r))
	var (
		data []byte
		err  error
	)
	if host == "" || host == "hub.furl.sh" {
		data, err = renderDefaultHubHomeOGPNG()
	} else {
		data, err = renderOGPNG(hubHomeOGSpec(host))
	}
	if err != nil {
		http.Error(w, "could not render og card", http.StatusInternalServerError)
		return
	}
	writeOGPNG(w, data)
}

func (s *Server) handleOGSharedDiff(w http.ResponseWriter, r *http.Request, file string) {
	file = strings.TrimSpace(file)
	if !strings.HasSuffix(file, ".png") {
		http.NotFound(w, r)
		return
	}
	shortID := strings.TrimSuffix(file, ".png")
	if shortID == "" || strings.Contains(shortID, "/") {
		http.NotFound(w, r)
		return
	}
	sd, ok := s.getSharedDiffMeta(r.Context(), shortID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	report, ok := s.loadSharedDiffReport(r.Context(), sd)
	if !ok {
		http.NotFound(w, r)
		return
	}
	title := sanitizeShareTitle(sd.Title, report)
	desc := ""
	if report.From != "" || report.To != "" {
		desc = fmt.Sprintf("%s → %s", truncateUTF8(report.From, 44), truncateUTF8(report.To, 44))
	}
	fileLabel := fmt.Sprintf("%d files", len(report.Files))
	if len(report.Files) == 1 {
		fileLabel = "1 file"
	}
	pills := []ogPill{{Text: fileLabel, BG: ogSky, FG: ogNavy}}
	formats := collectFormatCounts(report)
	for i, fc := range formats {
		if i >= 3 {
			pills = append(pills, ogPill{Text: fmt.Sprintf("+%d more", len(formats)-i), BG: ogCreamDark, FG: ogNavy})
			break
		}
		pills = append(pills, ogPill{Text: fmt.Sprintf("%s · %d", strings.ToLower(fc.Adapter), fc.Count)})
	}

	var previewRows []ogPreviewRow
	var addedCnt, modCnt, delCnt int
	for i, f := range report.Files {
		switch strings.ToLower(strings.TrimSpace(f.Status)) {
		case "added", "add", "a":
			addedCnt++
		case "deleted", "delete", "removed", "d":
			delCnt++
		default:
			modCnt++
		}
		if i >= 6 {
			continue
		}
		b, bg, fg := ogChangeBadge(f.Status)
		tag := strings.ToUpper(strings.TrimSpace(f.Adapter))
		if tag == "" {
			tag = ogFileFormatTag(f.Path)
		}
		previewRows = append(previewRows, ogPreviewRow{
			Badge:   b,
			BadgeBG: bg,
			BadgeFG: fg,
			Path:    f.Path,
			Meta:    tag,
		})
	}
	previewTitle := ""
	previewMore := ""
	if len(previewRows) > 0 {
		previewTitle = fmt.Sprintf("DIFF FILES (%d)", len(report.Files))
		if len(report.Files) > len(previewRows) {
			previewMore = fmt.Sprintf("+ %d more files", len(report.Files)-len(previewRows))
		} else {
			var parts []string
			if addedCnt > 0 {
				parts = append(parts, fmt.Sprintf("+%d added", addedCnt))
			}
			if modCnt > 0 {
				parts = append(parts, fmt.Sprintf("~%d modified", modCnt))
			}
			if delCnt > 0 {
				parts = append(parts, fmt.Sprintf("-%d deleted", delCnt))
			}
			previewMore = strings.Join(parts, " · ")
		}
	}

	data, err := renderOGPNG(ogCardSpec{
		Kicker:       "SHARED DIFF",
		KickerBG:     ogYellow,
		KickerFG:     ogNavy,
		Eyebrow:      "furl diff --share",
		Title:        title,
		Description:  desc,
		DescMono:     true,
		Pills:        pills,
		PreviewTitle: previewTitle,
		PreviewRows:  previewRows,
		PreviewMore:  previewMore,
		Footer:       displayShareHost(s.baseURL(r)) + "/d/" + shortID,
	})
	if err != nil {
		http.Error(w, "could not render og card", http.StatusInternalServerError)
		return
	}
	writeOGPNG(w, data)
}

func (s *Server) handleOGRepo(w http.ResponseWriter, r *http.Request, owner, file string) {
	if s.cfg.PrivateAlpha {
		http.NotFound(w, r)
		return
	}
	owner = strings.TrimSpace(owner)
	file = strings.TrimSpace(file)
	if !strings.HasSuffix(file, ".png") {
		http.NotFound(w, r)
		return
	}
	repoName := strings.TrimSuffix(file, ".png")
	if owner == "" || repoName == "" {
		http.NotFound(w, r)
		return
	}
	rp, err := s.db.GetRepoByOwnerName(r.Context(), owner, repoName)
	if err != nil || rp.Visibility != "public" {
		http.NotFound(w, r)
		return
	}
	desc := strings.TrimSpace(rp.Description)
	if desc == "" {
		desc = "A public repository on furl Hub"
	}
	starTxt := fmt.Sprintf("%d stars", rp.StarCount)
	if rp.StarCount == 1 {
		starTxt = "1 star"
	}
	pills := []ogPill{
		{Text: rp.DefaultBranch, BG: ogYellow, FG: ogNavy},
		{Text: starTxt, BG: ogCreamDark, FG: ogNavy},
	}
	if openPRs, _, _, perr := s.db.CountPullRequestsByState(r.Context(), rp.ID); perr == nil && openPRs > 0 {
		prTxt := fmt.Sprintf("%d open PRs", openPRs)
		if openPRs == 1 {
			prTxt = "1 open PR"
		}
		pills = append(pills, ogPill{Text: prTxt, BG: ogSky, FG: ogNavy})
	}
	if rp.LastPushAt != nil {
		pills = append(pills, ogPill{Text: "updated " + rp.LastPushAt.UTC().Format("2006-01-02"), BG: ogCreamDark, FG: ogNavy})
	}

	// Cheaply build a top-level tree preview from cached meta + manifest (zero blob reads).
	var previewTitle, previewMore string
	var previewRows []ogPreviewRow
	if st, serr := s.repoStoreFor(r.Context(), rp); serr == nil {
		if meta, merr := s.getRepoMeta(r.Context(), st, rp); merr == nil && !meta.Encrypted {
			branch := strings.TrimSpace(rp.DefaultBranch)
			if branch == "" {
				branch = "main"
			}
			if br, ok := meta.Branches[branch]; ok && br.Snapshot != "" {
				if snap, err1 := manifest.ReadSnapshot(r.Context(), st, br.Snapshot); err1 == nil {
					if m, err2 := manifest.Load(r.Context(), st, snap.Manifest); err2 == nil {
						if rawEntries, err3 := manifest.Entries(r.Context(), st, m); err3 == nil && len(rawEntries) > 0 {
							type topItem struct {
								name  string
								isDir bool
								count int
							}
							dirs := map[string]*topItem{}
							var files []topItem
							for _, e := range rawEntries {
								p := strings.Trim(e.Path, "/")
								if p == "" || strings.HasPrefix(p, ".furl/") {
									continue
								}
								if idx := strings.IndexByte(p, '/'); idx >= 0 {
									d := p[:idx]
									if dirs[d] == nil {
										dirs[d] = &topItem{name: d + "/", isDir: true}
									}
									dirs[d].count++
								} else {
									files = append(files, topItem{name: p})
								}
							}
							var dirList []topItem
							for _, d := range dirs {
								dirList = append(dirList, *d)
							}
							sort.Slice(dirList, func(i, j int) bool { return dirList[i].name < dirList[j].name })
							sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
							ordered := append(dirList, files...)
							for i, it := range ordered {
								if i >= 6 {
									break
								}
								if it.isDir {
									previewRows = append(previewRows, ogPreviewRow{
										Badge:   "DIR",
										BadgeBG: ogSky,
										BadgeFG: ogNavy,
										Path:    it.name,
										Meta:    fmt.Sprintf("%d", it.count),
									})
								} else {
									previewRows = append(previewRows, ogPreviewRow{
										Badge:   "F",
										BadgeBG: ogCreamDark,
										BadgeFG: ogNavy,
										Path:    it.name,
										Meta:    ogFileFormatTag(it.name),
									})
								}
							}
							if len(previewRows) > 0 {
								previewTitle = "REPO SNAPSHOT"
								previewMore = fmt.Sprintf("%d files · %s", m.TotalFiles, formatBytes(m.TotalBytes))
							}
						}
					}
				}
			}
		}
	}

	data, err := renderOGPNG(ogCardSpec{
		Kicker:       "PUBLIC REPOSITORY",
		KickerBG:     ogTeal,
		KickerFG:     ogNavy,
		Eyebrow:      "@" + rp.OwnerHandle,
		Title:        rp.OwnerHandle + "/" + rp.Name,
		Description:  desc,
		Pills:        pills,
		PreviewTitle: previewTitle,
		PreviewRows:  previewRows,
		PreviewMore:  previewMore,
		Footer:       displayShareHost(s.baseURL(r)) + "/" + rp.OwnerHandle + "/" + rp.Name,
	})
	if err != nil {
		http.Error(w, "could not render og card", http.StatusInternalServerError)
		return
	}
	writeOGPNG(w, data)
}
