// Boundary contract (docs/07-hub-and-store-boundary.md): server-side PR diffs
// and manifest-only 3-way web merges MUST reuse internal/manifest, internal/chunk,
// and internal/diff so Hub semantics never drift from the furl CLI.

package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
	"golang.org/x/sync/errgroup"
)

const (
	maxDiffFiles        = 40
	maxDiffFileBytes    = 8 << 20  // 8 MiB per file side on Cloud Run
	maxDiffTotalBytes   = 64 << 20 // 64 MiB total materialized diff bytes per request on Cloud Run
	maxDiffChunks       = 512
	maxPRPrefetchBytes  = 24 << 20 // 24 MiB cap on coalesced in-memory chunk prefetch per PR diff
	maxInlineImageBytes = 2 << 20
	maxMentionEmails    = 10
	maxMentionsParsed   = 30
	maxPRFormBytes      = 128 << 10
	maxConcurrentDiffs  = 3
)

// diffSem bounds concurrent server-side diff materializations so public PR and
// compare requests cannot exhaust Cloud Run's RAM-backed /tmp.
var diffSem = make(chan struct{}, maxConcurrentDiffs)

// acquireDiffSem waits for a diff slot or returns ctx.Err() if the request is
// canceled/expires while queued.
func acquireDiffSem(ctx context.Context) (func(), error) {
	select {
	case diffSem <- struct{}{}:
		return func() { <-diffSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// diffByteBudget tracks the total bytes materialized to disk for one diff
// request across all files and both old/new sides.
type diffByteBudget struct {
	mu        sync.Mutex
	remaining int64
}

func newDiffByteBudget(limit int64) *diffByteBudget {
	return &diffByteBudget{remaining: limit}
}

func (b *diffByteBudget) reserve(n int64) bool {
	if b == nil {
		return true
	}
	if n < 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.remaining {
		return false
	}
	b.remaining -= n
	return true
}

// --- @Mention Parsing, Safe Rendering & Authorized Email Delivery ---

var mentionTokenRE = regexp.MustCompile(`(^|[^a-zA-Z0-9_./-])@([a-zA-Z0-9][a-zA-Z0-9_-]{1,38})\b`)

// extractMentions returns up to maxMentionsParsed unique lowercase handles
// referenced with @handle so crafted comments cannot trigger unbounded DB lookups.
func extractMentions(text string) []string {
	matches := mentionTokenRE.FindAllStringSubmatch(text, -1)
	seen := map[string]struct{}{}
	var out []string
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		h := strings.ToLower(m[2])
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
		if len(out) >= maxMentionsParsed {
			break
		}
	}
	return out
}

// renderMentionsHTML HTML-escapes text first (preventing XSS) and wraps valid
// @handle tokens in styled mention badges.
func renderMentionsHTML(text string) template.HTML {
	escaped := template.HTMLEscapeString(text)
	highlighted := mentionTokenRE.ReplaceAllString(escaped, `${1}<span class="mention">@${2}</span>`)
	return template.HTML(highlighted)
}

func (s *Server) notifyPRParticipants(ctx context.Context, baseURL string, rp *db.Repo, pr *db.PullRequest, actor *db.User, text, reason, anchor string, includeAuthor bool, skipHandles map[string]struct{}) {
	if s.mailer == nil || actor == nil {
		return
	}
	type target struct {
		user   *db.User
		reason string
	}
	targets := map[string]target{}
	for _, handle := range extractMentions(text) {
		if _, skip := skipHandles[handle]; skip {
			continue
		}
		u, err := s.db.GetUserByHandle(ctx, handle)
		if err != nil || u.ID == actor.ID {
			continue
		}
		targets[u.ID] = target{user: u, reason: "mentioned you"}
	}
	if includeAuthor && pr.AuthorID != "" && pr.AuthorID != actor.ID {
		if _, already := targets[pr.AuthorID]; !already {
			if author, err := s.db.GetUserByID(ctx, pr.AuthorID); err == nil {
				targets[author.ID] = target{user: author, reason: reason}
			}
		}
	}

	sent := 0
	for _, t := range targets {
		if sent >= maxMentionEmails {
			break
		}
		if strings.TrimSpace(t.user.Email) == "" {
			continue
		}
		if s.cfg.RequireVerifiedEmail && !t.user.IsEmailVerified() {
			continue
		}
		// Never leak private repository PR titles/comments to users without read access.
		role, err := s.db.EffectiveRole(ctx, rp, t.user)
		if err != nil || !roleAtLeast(role, "read") {
			continue
		}
		if err := s.sendPRNotificationEmail(ctx, baseURL, t.user.Email, rp.OwnerHandle, rp.Name, pr.Number, pr.Title, actor.Handle, t.reason, text, anchor); err != nil {
			log.Printf("hub: send PR notification to %s: %v", t.user.Email, err)
			continue
		}
		sent++
	}
}

// --- Compare & Semantic Diff Computation ---

type MetricDelta struct {
	Key  string
	Old  string
	New  string
	Kind string // "added" | "removed" | "changed" | "same"
}

type WebDiffFile struct {
	Path                string
	Slug                string
	Status              string // "added" | "deleted" | "modified"
	Adapter             string
	Summary             string
	OldSize             int64
	NewSize             int64
	Sections            []WebDiffSection
	RawTextHunks        []WebDiffHunk // optional unified text diff toggle for text-backed structured adapters (json/csv/svg)
	RawLineCommentCount int
	Truncated           bool
	InlineComments      map[string][]db.PRComment
	CommentedRanges     map[string][]string
	degraded            bool
}

type WebDiffHunk struct {
	OldStart int
	OldLines int
	NewStart int
	NewLines int
	Lines    []WebDiffLine
}

type WebDiffLine struct {
	OldNum    int
	NewNum    int
	Side      string // "old" | "new"
	SecKey    string // "" for single-section files, "s0"/"s1"/... for multi-section files (e.g. .ipynb cells)
	LineNum   int
	Class     string // "diff-add" | "diff-del" | "diff-ctx"
	Text      string
	HTML      template.HTML `json:",omitempty"`
	AnchorKey string        // e.g. "line:new:12" or "line:new:s1:2"
	AnchorID  string        // e.g. "diff-a1b2c3d4-R12" or "diff-a1b2c3d4-s1-R2"
}

type WebDiffRow struct {
	RowNum    int // 1-based row number in the rendered diff table
	Cells     []string
	RowClass  string
	AnchorKey string // e.g. "row:2"
	AnchorID  string // e.g. "diff-a1b2c3d4-row-2"
	Quote     string
}

type WebDiffKVRow struct {
	RowNum    int // 1-based row number in the rendered structured diff table
	Item      diff.KVItem
	RowClass  string
	AnchorKey string // e.g. "row:2"
	AnchorID  string // e.g. "diff-a1b2c3d4-row-2"
	Quote     string
}

type WebDiffSection struct {
	Kind        string
	Title       string
	SecKey      string // non-empty ("s0", "s1", ...) when a file contains multiple text sections (e.g. .ipynb)
	Hunks       []diff.TextHunk
	TextHunks   []WebDiffHunk
	Items       []diff.KVItem
	KVRows      []WebDiffKVRow
	Columns     []string
	Rows        [][]string
	TableRows   []WebDiffRow
	Truncated   bool
	OldImgURL   template.URL // safe /raw/... URL or data:image/... URI
	NewImgURL   template.URL // safe /raw/... URL or data:image/... URI
	DiffImgData template.URL // safe data:image/png;base64,... generated by ImageAdapter
	DiffPct     string
	OldAudioURL template.URL // safe /raw/... URL or data:audio/... URI
	NewAudioURL template.URL // safe /raw/... URL or data:audio/... URI
	Body        string
}

func diffFileSlug(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:4])
}

var lineSideRE = regexp.MustCompile(`^(old|new)(:s[0-9]{1,4})?$`)

func normalizeLineSide(raw string) string {
	s := strings.TrimSpace(raw)
	if lineSideRE.MatchString(s) {
		return s
	}
	if strings.HasPrefix(s, "old") {
		return "old"
	}
	return "new"
}

func commentAnchorKey(c db.PRComment) string {
	if !c.IsInline() {
		return ""
	}
	if c.AnchorKind == "file" {
		return "file"
	}
	start := c.LineStart
	if start <= 0 {
		start = c.LineEnd
	}
	if c.AnchorKind == "row" {
		return fmt.Sprintf("row:%d", start)
	}
	return fmt.Sprintf("line:%s:%d", normalizeLineSide(c.Side), start)
}

func commentAnchorFragment(c db.PRComment) string {
	if !c.IsInline() {
		return "comment-" + c.ID
	}
	slug := diffFileSlug(c.FilePath)
	if c.AnchorKind == "row" && c.LineStart > 0 {
		if c.LineEnd > c.LineStart {
			return fmt.Sprintf("diff-%s-row-%d-%d", slug, c.LineStart, c.LineEnd)
		}
		return fmt.Sprintf("diff-%s-row-%d", slug, c.LineStart)
	}
	if c.AnchorKind == "line" && c.LineStart > 0 {
		side := normalizeLineSide(c.Side)
		baseSide, secKey, _ := strings.Cut(side, ":")
		prefix := "R"
		if baseSide == "old" {
			prefix = "L"
		}
		secPart := ""
		if secKey != "" {
			secPart = "-" + secKey
		}
		if c.LineEnd > c.LineStart {
			return fmt.Sprintf("diff-%s%s-%s%d-%s%d", slug, secPart, prefix, c.LineStart, prefix, c.LineEnd)
		}
		return fmt.Sprintf("diff-%s%s-%s%d", slug, secPart, prefix, c.LineStart)
	}
	return "diff-" + slug
}

func commentDiffPermalink(rp *db.Repo, pr *db.PullRequest, c db.PRComment) string {
	base := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	if c.SnapshotHash != "" {
		base += "/commits/" + url.PathEscape(c.SnapshotHash) + "?scope=all"
	}
	return base + "#" + commentAnchorFragment(c)
}

type CompareResult struct {
	Encrypted     bool
	BaseRef       string
	HeadRef       string
	BaseSnapshot  string
	HeadSnapshot  string
	LCASnapshot   string
	Commits       []BrowseCommit
	MetricDeltas  []MetricDelta
	Changes       []manifest.FileChange
	Files         []WebDiffFile
	TotalChanged  int
	DiffTruncated bool
	MergeStatus   string // "fast-forward" | "clean-3way" | "conflict" | "up-to-date" | "encrypted" | "missing-branch"
	ConflictPaths []string
	degraded      bool // true when any transient error or context cancellation occurred; never cache
}

func resolveRefOrHash(ctx context.Context, st store.Store, ref string) (string, error) {
	if rf, _, err := manifest.ReadRef(ctx, st, ref); err == nil {
		return rf.Snapshot, nil
	}
	if tg, _, err := manifest.ReadTag(ctx, st, ref); err == nil {
		return tg.Snapshot, nil
	}
	// Try directly as a snapshot hash.
	if _, err := manifest.ReadSnapshot(ctx, st, ref); err == nil {
		return ref, nil
	}
	return "", store.ErrNotFound
}

func computeMetricDeltas(oldMeta, newMeta map[string]string) []MetricDelta {
	keysSet := map[string]struct{}{}
	for k := range oldMeta {
		keysSet[k] = struct{}{}
	}
	for k := range newMeta {
		keysSet[k] = struct{}{}
	}
	if len(keysSet) == 0 {
		return nil
	}
	keys := make([]string, 0, len(keysSet))
	for k := range keysSet {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]MetricDelta, 0, len(keys))
	for _, k := range keys {
		ov, hasOld := oldMeta[k]
		nv, hasNew := newMeta[k]
		kind := "same"
		switch {
		case !hasOld && hasNew:
			kind = "added"
		case hasOld && !hasNew:
			kind = "removed"
		case ov != nv:
			kind = "changed"
		}
		out = append(out, MetricDelta{Key: k, Old: ov, New: nv, Kind: kind})
	}
	return out
}

// computeCompareCached resolves the immutable (baseSnap, headSnap) pair, serves
// rendered semantic diffs from the server's bounded compareLRU on hit (with
// fresh Postgres commit statuses and live repo tags hydrated), and falls back
// to parallel coalesced diff computation on miss.
func (s *Server) computeCompareCached(ctx context.Context, st store.Store, rp *db.Repo, baseRef, headRef, baseSnapOverride, headSnapOverride string) (*CompareResult, error) {
	meta, merr := s.getRepoMeta(ctx, st, rp)
	if merr == nil && meta.Encrypted {
		return &CompareResult{
			BaseRef:     baseRef,
			HeadRef:     headRef,
			Encrypted:   true,
			MergeStatus: "encrypted",
		}, nil
	}
	if merr != nil && isRepoEncrypted(ctx, st) {
		return &CompareResult{
			BaseRef:     baseRef,
			HeadRef:     headRef,
			Encrypted:   true,
			MergeStatus: "encrypted",
		}, nil
	}
	resolveSnap := func(ref string) (string, error) {
		if merr == nil {
			if b, ok := meta.Branches[ref]; ok {
				return b.Snapshot, nil
			}
			if tg, ok := meta.Tags[ref]; ok {
				return tg.Snapshot, nil
			}
		}
		return resolveRefOrHash(ctx, st, ref)
	}
	baseSnap := baseSnapOverride
	if baseSnap == "" {
		var err error
		baseSnap, err = resolveSnap(baseRef)
		if err != nil {
			return &CompareResult{BaseRef: baseRef, HeadRef: headRef, MergeStatus: "missing-branch"}, nil
		}
	}
	headSnap := headSnapOverride
	if headSnap == "" {
		var err error
		headSnap, err = resolveSnap(headRef)
		if err != nil {
			return &CompareResult{BaseRef: baseRef, HeadRef: headRef, MergeStatus: "missing-branch"}, nil
		}
	}
	var tagsBySnap map[string][]string
	if merr == nil {
		_, tagsBySnap = tagsFromRefs(meta.Tags)
	}
	cacheKey := rp.ID + ":" + rp.OwnerHandle + "/" + rp.Name + ":" + baseSnap + ":" + headSnap
	if s.compareCache != nil {
		if hit, ok := s.compareCache.Get(cacheKey, baseRef, headRef); ok {
			hydrateCompareMutableState(ctx, tagsBySnap, s.db, rp.ID, hit)
			return hit, nil
		}
	}
	if hit, ok := s.getCompareStoreCache(ctx, rp, baseSnap, headSnap, baseRef, headRef, tagsBySnap); ok {
		return hit, nil
	}
	res, err := computeCompareInner(ctx, st, s.db, rp, baseRef, headRef, baseSnap, headSnap, true, tagsBySnap)
	if err != nil {
		return nil, err
	}
	if s.compareCache != nil && ctx.Err() == nil && !res.degraded {
		s.compareCache.Put(cacheKey, res)
	}
	if ctx.Err() == nil {
		s.putCompareStoreCache(ctx, rp, baseSnap, headSnap, res)
	}
	return res, nil
}

func computeCompare(ctx context.Context, st store.Store, hubDB *db.Store, rp *db.Repo, baseRef, headRef, baseSnapOverride, headSnapOverride string) (*CompareResult, error) {
	return computeCompareInner(ctx, st, hubDB, rp, baseRef, headRef, baseSnapOverride, headSnapOverride, false, nil)
}

func computeCompareInner(ctx context.Context, st store.Store, hubDB *db.Store, rp *db.Repo, baseRef, headRef, baseSnapOverride, headSnapOverride string, alreadyCheckedEncrypted bool, tagsBySnap map[string][]string) (*CompareResult, error) {
	res := &CompareResult{
		BaseRef: baseRef,
		HeadRef: headRef,
	}
	if !alreadyCheckedEncrypted && isRepoEncrypted(ctx, st) {
		res.Encrypted = true
		res.MergeStatus = "encrypted"
		return res, nil
	}

	var err error
	baseSnap := baseSnapOverride
	if baseSnap == "" {
		baseSnap, err = resolveRefOrHash(ctx, st, baseRef)
		if err != nil {
			res.MergeStatus = "missing-branch"
			return res, nil
		}
	}
	headSnap := headSnapOverride
	if headSnap == "" {
		headSnap, err = resolveRefOrHash(ctx, st, headRef)
		if err != nil {
			res.MergeStatus = "missing-branch"
			return res, nil
		}
	}
	res.BaseSnapshot = baseSnap
	res.HeadSnapshot = headSnap

	baseSnapObj, err := manifest.ReadSnapshot(ctx, st, baseSnap)
	if err != nil {
		return nil, err
	}
	headSnapObj, err := manifest.ReadSnapshot(ctx, st, headSnap)
	if err != nil {
		return nil, err
	}
	res.MetricDeltas = computeMetricDeltas(baseSnapObj.Meta, headSnapObj.Meta)

	// Determine mergeability & LCA.
	if baseSnap == headSnap {
		res.MergeStatus = "up-to-date"
		res.LCASnapshot = baseSnap
	} else {
		baseAnc, err1 := manifest.IsAncestor(ctx, st, baseSnap, headSnap)
		if err1 != nil {
			res.degraded = true
		}
		if err1 == nil && baseAnc {
			res.MergeStatus = "fast-forward"
			res.LCASnapshot = baseSnap
		} else {
			headAnc, err2 := manifest.IsAncestor(ctx, st, headSnap, baseSnap)
			if err2 != nil {
				res.degraded = true
			}
			if err2 == nil && headAnc {
				res.MergeStatus = "up-to-date"
				res.LCASnapshot = headSnap
			} else if lca, lerr := manifest.FindLCA(ctx, st, baseSnap, headSnap); lerr == nil && lca != "" {
				res.LCASnapshot = lca
				conflicts, cerr := findThreeWayConflicts(ctx, st, lca, baseSnap, headSnap)
				if cerr != nil {
					res.degraded = true
					res.MergeStatus = "conflict"
				} else if len(conflicts) == 0 {
					res.MergeStatus = "clean-3way"
				} else {
					res.MergeStatus = "conflict"
					res.ConflictPaths = conflicts
				}
			} else {
				if lerr != nil {
					res.degraded = true
				}
				res.MergeStatus = "conflict"
			}
		}
	}

	// Collect commits unique to head (walking head -> LCA/base, max 50).
	stopSnap := res.LCASnapshot
	if stopSnap == "" {
		stopSnap = baseSnap
	}
	commits, walkDegraded := walkCommitsUntil(ctx, st, hubDB, rp, headSnap, stopSnap, baseSnap, 50, tagsBySnap)
	res.Commits = commits
	if walkDegraded {
		res.degraded = true
	}

	// Diff base (or LCA for 3-dot PR diff) against head.
	diffFromHash := baseSnap
	if res.LCASnapshot != "" && res.MergeStatus != "up-to-date" {
		diffFromHash = res.LCASnapshot
	}
	fromSnapObj, err := manifest.ReadSnapshot(ctx, st, diffFromHash)
	if err != nil {
		return nil, err
	}
	fromManifest, err := manifest.Load(ctx, st, fromSnapObj.Manifest)
	if err != nil {
		return nil, err
	}
	headManifest, err := manifest.Load(ctx, st, headSnapObj.Manifest)
	if err != nil {
		return nil, err
	}
	changes, err := manifest.DiffManifests(ctx, st, fromManifest, headManifest, fromSnapObj.Manifest, headSnapObj.Manifest)
	if err != nil {
		return nil, err
	}
	res.Changes = changes
	res.TotalChanged = len(changes)

	// Run bounded built-in semantic diff adapters in parallel with coalesced
	// pack range prefetching on up to maxDiffFiles files.
	release, aerr := acquireDiffSem(ctx)
	if aerr != nil {
		return nil, aerr
	}
	defer release()
	files, truncated, filesDegraded, err := buildDiffFilesFromChangesDetailed(ctx, st, rp, diffFromHash, headSnap, changes)
	if err != nil {
		return nil, err
	}
	res.Files = files
	res.DiffTruncated = truncated
	if filesDegraded || ctx.Err() != nil {
		res.degraded = true
	}
	return res, nil
}

// maxBaseAncestors bounds the BFS over base-branch ancestry used to stop PR
// commit walks at any ancestor of the base (e.g. a merge-forward sync parent)
// instead of only Parents[0].
const maxBaseAncestors = 1024

// collectBaseAncestors returns the set of snapshots reachable from seeds
// (inclusive), bounded to max nodes.
func collectBaseAncestors(ctx context.Context, st store.Store, seeds []string, max int) map[string]struct{} {
	out := map[string]struct{}{}
	var queue []string
	for _, s := range seeds {
		if s == "" {
			continue
		}
		if _, ok := out[s]; ok {
			continue
		}
		out[s] = struct{}{}
		queue = append(queue, s)
	}
	read := 0
	for len(queue) > 0 && read < max {
		cur := queue[0]
		queue = queue[1:]
		read++
		snap, err := manifest.ReadSnapshot(ctx, st, cur)
		if err != nil {
			continue
		}
		for _, p := range snap.Parents {
			if p == "" {
				continue
			}
			if _, ok := out[p]; ok {
				continue
			}
			if len(out) >= max {
				continue
			}
			out[p] = struct{}{}
			queue = append(queue, p)
		}
	}
	return out
}

func walkCommitsUntil(ctx context.Context, st store.Store, hubDB *db.Store, rp *db.Repo, headHash, stopHash, baseHash string, limit int, tagsBySnap map[string][]string) ([]BrowseCommit, bool) {
	cur := headHash
	seen := map[string]struct{}{}
	if tagsBySnap == nil {
		_, tagsBySnap, _ = listRepoTags(ctx, st)
	}
	baseAncestors := collectBaseAncestors(ctx, st, []string{stopHash, baseHash}, maxBaseAncestors)
	var out []BrowseCommit
	var hashes []string
	degraded := false
	allowed := allowedSignersForRepo(ctx, hubDB, rp)
	for cur != "" && len(out) < limit {
		if _, dup := seen[cur]; dup {
			break
		}
		if _, inBase := baseAncestors[cur]; inBase {
			break
		}
		seen[cur] = struct{}{}
		snap, err := manifest.ReadSnapshot(ctx, st, cur)
		if err != nil {
			degraded = true
			break
		}
		hashes = append(hashes, cur)
		signed, unverified := verifyCommitSignature(snap, allowed)
		isSyncMerge := false
		if len(snap.Parents) > 1 {
			for _, p := range snap.Parents[1:] {
				if _, ok := baseAncestors[p]; ok {
					isSyncMerge = true
					break
				}
			}
		}
		out = append(out, BrowseCommit{
			Hash:             cur,
			ShortHash:        shortHash(cur),
			Parents:          snap.Parents,
			Message:          snap.Message,
			Author:           snap.DisplayAuthor(),
			CreatedAt:        snap.CreatedAt,
			Signed:           signed,
			SignedUnverified: unverified,
			IsSyncMerge:      isSyncMerge,
			Tags:             tagsBySnap[cur],
			Meta:             snap.Meta,
		})
		if len(snap.Parents) == 0 {
			break
		}
		cur = snap.Parents[0]
	}
	if hubDB != nil && rp != nil && len(hashes) > 0 {
		if statusMap, serr := hubDB.ListCommitStatusesForSnapshots(ctx, rp.ID, hashes); serr == nil {
			for i := range out {
				out[i].Statuses = statusMap[out[i].Hash]
			}
		}
	}
	return out, degraded
}

func hubBuiltinAdapter(name string) diff.AdapterFunc {
	switch name {
	case "text":
		return diff.TextAdapter
	case "csv":
		return diff.CSVAdapter
	case "ipynb":
		return diff.IPYNBAdapter
	case "parquet":
		return diff.ParquetAdapter
	case "sqlite":
		return diff.SQLiteAdapter
	case "image":
		return diff.ImageAdapter
	case "safetensors":
		return diff.SafetensorsAdapter
	case "json":
		return diff.JSONAdapter
	case "svg":
		return diff.SVGAdapter
	case "audio":
		return diff.AudioAdapter
	case "archive":
		return diff.ArchiveAdapter
	case "pdf":
		return diff.PDFAdapter
	case "npy":
		return diff.NPYAdapter
	default:
		return diff.BinaryAdapter
	}
}

func buildWebFileDiff(ctx context.Context, st store.Store, rp *db.Repo, fromSnap, toSnap string, ch manifest.FileChange, locs map[string]chunk.Location, prefetched map[string][]byte, workDir string, budget *diffByteBudget) WebDiffFile {
	slug := diffFileSlug(ch.Path)
	wf := WebDiffFile{
		Path:   ch.Path,
		Slug:   slug,
		Status: string(ch.Kind),
	}
	if ch.Old != nil {
		wf.OldSize = ch.Old.Size
	}
	if ch.New != nil {
		wf.NewSize = ch.New.Size
	}

	// Huge files (> 8 MiB per side) stay metadata-only so we never download multi-GB blobs on Cloud Run.
	tooBig := (ch.Old != nil && ch.Old.Size > maxDiffFileBytes) || (ch.New != nil && ch.New.Size > maxDiffFileBytes)
	if tooBig || (ch.Old != nil && ch.Old.IsSymlink()) || (ch.New != nil && ch.New.IsSymlink()) {
		wf.Adapter = "binary"
		wf.Summary = fmt.Sprintf("%s → %s (large/binary artifact; run `furl diff` locally for full inspection)", formatBytes(wf.OldSize), formatBytes(wf.NewSize))
		wf.Truncated = tooBig
		return wf
	}

	if err := os.MkdirAll(workDir, 0o700); err != nil {
		wf.Adapter = "binary"
		wf.Summary = fmt.Sprintf("%s → %s", formatBytes(wf.OldSize), formatBytes(wf.NewSize))
		return wf
	}

	var oldPath, newPath string
	if ch.Old != nil {
		oldPath = filepath.Join(workDir, "old"+filepath.Ext(ch.Path))
		if err := materializeEntryToFile(ctx, st, *ch.Old, locs, prefetched, oldPath, budget); err != nil {
			wf.Adapter = "binary"
			wf.Summary = fmt.Sprintf("%s → %s", formatBytes(wf.OldSize), formatBytes(wf.NewSize))
			wf.degraded = true
			return wf
		}
	}
	if ch.New != nil {
		newPath = filepath.Join(workDir, "new"+filepath.Ext(ch.Path))
		if err := materializeEntryToFile(ctx, st, *ch.New, locs, prefetched, newPath, budget); err != nil {
			wf.Adapter = "binary"
			wf.Summary = fmt.Sprintf("%s → %s", formatBytes(wf.OldSize), formatBytes(wf.NewSize))
			wf.degraded = true
			return wf
		}
	}

	adapterName := diff.Extract(ch.Path)
	if adapterName == "text" && (!fileLooksTextual(oldPath) || !fileLooksTextual(newPath)) {
		adapterName = "binary"
	}
	fn := hubBuiltinAdapter(adapterName)
	scratchDir := filepath.Join(workDir, "scratch")
	_ = os.MkdirAll(scratchDir, 0o700)

	fd, err := fn(ctx, oldPath, newPath, ch.Path, scratchDir)
	if err != nil || fd == nil {
		fd, _ = diff.BinaryAdapter(ctx, oldPath, newPath, ch.Path, scratchDir)
	}
	if fd == nil {
		wf.Adapter = "binary"
		wf.Summary = fmt.Sprintf("%s → %s", formatBytes(wf.OldSize), formatBytes(wf.NewSize))
		return wf
	}
	wf.Adapter = fd.Adapter
	wf.Summary = fd.Summary
	textSecTotal := 0
	for _, sec := range fd.Sections {
		if sec.Kind == diff.KindText {
			textSecTotal++
		}
	}
	textSecIdx := 0
	rowCursor := 1
	for _, sec := range fd.Sections {
		ws := WebDiffSection{
			Kind:      sec.Kind,
			Title:     sec.Title,
			Hunks:     sec.Hunks,
			Items:     sec.Items,
			Columns:   sec.Columns,
			Rows:      sec.Rows,
			Truncated: sec.Truncated,
			Body:      sec.Body,
		}
		if sec.Kind == diff.KindText {
			if textSecTotal > 1 {
				ws.SecKey = fmt.Sprintf("s%d", textSecIdx)
			}
			textSecIdx++
			ws.TextHunks = buildWebTextHunks(slug, ws.SecKey, sec.Hunks)
		}
		if sec.Kind == diff.KindKV {
			ws.KVRows = buildWebKVRows(slug, sec.Items, rowCursor)
			rowCursor += len(ws.KVRows)
		}
		if sec.Kind == diff.KindTable {
			ws.TableRows = buildWebTableRows(slug, sec.Rows, rowCursor)
			rowCursor += len(ws.TableRows)
		}
		if sec.Kind == diff.KindImage {
			if sec.OldFile != "" {
				if sec.OldFile != oldPath {
					ws.OldImgURL = inlineMediaDataURI(sec.OldFile, "image/png")
				} else if ch.Old != nil {
					ws.OldImgURL = template.URL(fmt.Sprintf("/%s/%s/raw/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(fromSnap), escapePathSegments(ch.Path)))
				}
			}
			if sec.NewFile != "" {
				if sec.NewFile != newPath {
					ws.NewImgURL = inlineMediaDataURI(sec.NewFile, "image/png")
				} else if ch.New != nil {
					ws.NewImgURL = template.URL(fmt.Sprintf("/%s/%s/raw/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(toSnap), escapePathSegments(ch.Path)))
				}
			}
			if sec.DiffFile != "" {
				ws.DiffImgData = inlineMediaDataURI(sec.DiffFile, "image/png")
			}
			if sec.DiffPct != nil {
				ws.DiffPct = fmt.Sprintf("%.2f%% pixels changed", *sec.DiffPct)
			}
		}
		if sec.Kind == diff.KindAudio {
			if sec.OldFile != "" {
				if sec.OldFile != oldPath {
					ws.OldAudioURL = inlineMediaDataURI(sec.OldFile, "audio/wav")
				} else if ch.Old != nil {
					ws.OldAudioURL = template.URL(fmt.Sprintf("/%s/%s/raw/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(fromSnap), escapePathSegments(ch.Path)))
				}
			}
			if sec.NewFile != "" {
				if sec.NewFile != newPath {
					ws.NewAudioURL = inlineMediaDataURI(sec.NewFile, "audio/wav")
				} else if ch.New != nil {
					ws.NewAudioURL = template.URL(fmt.Sprintf("/%s/%s/raw/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(toSnap), escapePathSegments(ch.Path)))
				}
			}
			if sec.DiffFile != "" {
				ws.DiffImgData = inlineMediaDataURI(sec.DiffFile, "image/png")
			}
		}
		wf.Sections = append(wf.Sections, ws)
	}
	// For text-backed structured diffs (JSON, CSV/TSV) whose semantic output does
	// not already include a unified text section, also compute a raw text diff so
	// reviewers can toggle between Structured and Raw diff and comment on file lines.
	hasTextSec := false
	for _, s := range wf.Sections {
		if s.Kind == diff.KindText {
			hasTextSec = true
			break
		}
	}
	if !hasTextSec && (adapterName == "json" || adapterName == "csv" || adapterName == "svg") && fileLooksTextual(oldPath) && fileLooksTextual(newPath) {
		if rawFD, rerr := diff.TextAdapter(ctx, oldPath, newPath, ch.Path, scratchDir); rerr == nil && rawFD != nil {
			for _, sec := range rawFD.Sections {
				if sec.Kind == diff.KindText && len(sec.Hunks) > 0 {
					wf.RawTextHunks = buildWebTextHunks(slug, "", sec.Hunks)
					break
				}
			}
		}
	}
	return wf
}

func inlineMediaDataURI(filePath, defaultMIME string) template.URL {
	if filePath == "" {
		return ""
	}
	data, err := os.ReadFile(filePath)
	if err != nil || len(data) == 0 || len(data) > maxInlineImageBytes {
		return ""
	}
	mime := defaultMIME
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".png":
		mime = "image/png"
	case ".jpg", ".jpeg":
		mime = "image/jpeg"
	case ".webp":
		mime = "image/webp"
	case ".gif":
		mime = "image/gif"
	case ".svg":
		mime = "image/svg+xml"
	case ".wav":
		mime = "audio/wav"
	case ".mp3":
		mime = "audio/mpeg"
	case ".ogg":
		mime = "audio/ogg"
	case ".flac":
		mime = "audio/flac"
	}
	return template.URL("data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data))
}

func buildWebTextHunks(slug, secKey string, hunks []diff.TextHunk) []WebDiffHunk {
	secAnchor := ""
	secID := ""
	if secKey != "" {
		secAnchor = ":" + secKey
		secID = "-" + secKey
	}
	out := make([]WebDiffHunk, 0, len(hunks))
	for _, h := range hunks {
		wh := WebDiffHunk{
			OldStart: h.OldStart,
			OldLines: h.OldLines,
			NewStart: h.NewStart,
			NewLines: h.NewLines,
			Lines:    make([]WebDiffLine, 0, len(h.Lines)),
		}
		oldCur := h.OldStart
		newCur := h.NewStart
		for _, line := range h.Lines {
			wl := WebDiffLine{Text: line, SecKey: secKey}
			switch {
			case strings.HasPrefix(line, "+"):
				wl.NewNum = newCur
				wl.LineNum = newCur
				wl.Side = "new"
				wl.Class = "diff-add"
				wl.AnchorKey = fmt.Sprintf("line:new%s:%d", secAnchor, newCur)
				wl.AnchorID = fmt.Sprintf("diff-%s%s-R%d", slug, secID, newCur)
				newCur++
			case strings.HasPrefix(line, "-"):
				wl.OldNum = oldCur
				wl.LineNum = oldCur
				wl.Side = "old"
				wl.Class = "diff-del"
				wl.AnchorKey = fmt.Sprintf("line:old%s:%d", secAnchor, oldCur)
				wl.AnchorID = fmt.Sprintf("diff-%s%s-L%d", slug, secID, oldCur)
				oldCur++
			default:
				wl.OldNum = oldCur
				wl.NewNum = newCur
				wl.LineNum = newCur
				wl.Side = "new"
				wl.Class = "diff-ctx"
				wl.AnchorKey = fmt.Sprintf("line:new%s:%d", secAnchor, newCur)
				wl.AnchorID = fmt.Sprintf("diff-%s%s-R%d", slug, secID, newCur)
				oldCur++
				newCur++
			}
			wh.Lines = append(wh.Lines, wl)
		}
		out = append(out, wh)
	}
	annotateWebDiffHunksInline(out)
	return out
}

// truncateUTF8 trims s to valid UTF-8 of at most maxBytes without splitting
// multi-byte runes (preventing PostgreSQL SQLSTATE 22021 errors on TEXT inserts).
func truncateUTF8(s string, maxBytes int) string {
	s = strings.ToValidUTF8(s, "")
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func inlineCommentsForLine(f WebDiffFile, ln WebDiffLine) []db.PRComment {
	if f.InlineComments == nil {
		return nil
	}
	out := f.InlineComments[ln.AnchorKey]
	if ln.OldNum > 0 && ln.Side == "new" {
		secAnchor := ""
		if ln.SecKey != "" {
			secAnchor = ":" + ln.SecKey
		}
		oldKey := fmt.Sprintf("line:old%s:%d", secAnchor, ln.OldNum)
		if oldKey != ln.AnchorKey {
			if extra := f.InlineComments[oldKey]; len(extra) > 0 {
				combined := make([]db.PRComment, 0, len(out)+len(extra))
				combined = append(combined, out...)
				combined = append(combined, extra...)
				return combined
			}
		}
	}
	return out
}

// lineCommentIDs returns the comma-joined unique comment IDs covering ln,
// checking both the line's own anchor key and the old-side key for context
// lines (matching inlineCommentsForLine), plus any multi-line CommentedRanges
// entries so every line in a commented range is highlighted.
func lineCommentIDs(f WebDiffFile, ln WebDiffLine) string {
	seen := map[string]struct{}{}
	var ids []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, c := range inlineCommentsForLine(f, ln) {
		add(c.ID)
	}
	if len(f.CommentedRanges) > 0 {
		for _, id := range f.CommentedRanges[ln.AnchorKey] {
			add(id)
		}
		if ln.OldNum > 0 && ln.Side == "new" {
			secAnchor := ""
			if ln.SecKey != "" {
				secAnchor = ":" + ln.SecKey
			}
			oldKey := fmt.Sprintf("line:old%s:%d", secAnchor, ln.OldNum)
			if oldKey != ln.AnchorKey {
				for _, id := range f.CommentedRanges[oldKey] {
					add(id)
				}
			}
		}
	}
	return strings.Join(ids, ",")
}

// rowCommentIDs returns the comma-joined unique comment IDs from the
// CommentedRanges map for a structured row anchor key.
func rowCommentIDs(f WebDiffFile, key string) string {
	if len(f.CommentedRanges) == 0 {
		return ""
	}
	seen := map[string]struct{}{}
	var ids []string
	for _, id := range f.CommentedRanges[key] {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return strings.Join(ids, ",")
}

// commentPreview collapses whitespace/newlines to single spaces and trims the
// result to at most 80 bytes (ellipsis included) for compact hover tooltips.
func commentPreview(body string) string {
	s := strings.Join(strings.Fields(body), " ")
	if s == "" {
		return ""
	}
	if len(s) <= 80 {
		return s
	}
	return truncateUTF8(s, 77) + "…"
}

func buildWebKVRows(slug string, items []diff.KVItem, startRow int) []WebDiffKVRow {
	if startRow < 1 {
		startRow = 1
	}
	out := make([]WebDiffKVRow, 0, len(items))
	for i, it := range items {
		num := startRow + i
		rc := ""
		switch it.Op {
		case "add":
			rc = "diff-row-add"
		case "del":
			rc = "diff-row-del"
		case "mod":
			rc = "diff-row-mod"
		}
		var quote string
		if it.OldValue != "" && it.Value != "" {
			quote = fmt.Sprintf("%s %s: %s → %s", it.Op, it.Key, it.OldValue, it.Value)
		} else if it.Value != "" {
			quote = fmt.Sprintf("%s %s: %s", it.Op, it.Key, it.Value)
		} else {
			quote = fmt.Sprintf("%s %s: %s", it.Op, it.Key, it.OldValue)
		}
		if len(quote) > 400 {
			quote = truncateUTF8(quote, 397) + "…"
		}
		out = append(out, WebDiffKVRow{
			RowNum:    num,
			Item:      it,
			RowClass:  rc,
			AnchorKey: fmt.Sprintf("row:%d", num),
			AnchorID:  fmt.Sprintf("diff-%s-row-%d", slug, num),
			Quote:     quote,
		})
	}
	return out
}

func buildWebTableRows(slug string, rows [][]string, startRow int) []WebDiffRow {
	if startRow < 1 {
		startRow = 1
	}
	out := make([]WebDiffRow, 0, len(rows))
	for i, row := range rows {
		num := startRow + i
		rc := ""
		if len(row) > 0 {
			switch row[0] {
			case "+":
				rc = "diff-row-add"
			case "-":
				rc = "diff-row-del"
			case "~":
				rc = "diff-row-mod"
			}
		}
		quote := strings.Join(row, " | ")
		if len(quote) > 400 {
			quote = truncateUTF8(quote, 397) + "…"
		}
		out = append(out, WebDiffRow{
			RowNum:    num,
			Cells:     row,
			RowClass:  rc,
			AnchorKey: fmt.Sprintf("row:%d", num),
			AnchorID:  fmt.Sprintf("diff-%s-row-%d", slug, num),
			Quote:     quote,
		})
	}
	return out
}

func fileLooksTextual(p string) bool {
	if p == "" {
		return true
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 8192)
	n, _ := f.Read(buf)
	for _, b := range buf[:n] {
		if b == 0 {
			return false
		}
	}
	return true
}

// prefetchDiffChunks coalesces nearby chunk byte ranges per pack via
// chunk.Coalesce and downloads + decodes them in parallel under a strict
// maxPRPrefetchBytes memory cap, eliminating sequential per-chunk round-trips.
func prefetchDiffChunks(ctx context.Context, st store.Store, locs map[string]chunk.Location) map[string][]byte {
	if len(locs) == 0 {
		return nil
	}
	capped := make(map[string]chunk.Location, len(locs))
	var budgeted int64
	hashes := make([]string, 0, len(locs))
	for h := range locs {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	for _, h := range hashes {
		loc := locs[h]
		if loc.Offset < 0 || loc.RawLen <= 0 || loc.StoredLen <= 0 || loc.RawLen > maxDiffFileBytes || loc.StoredLen > maxDiffFileBytes {
			continue
		}
		chunkCost := loc.RawLen
		if loc.StoredLen > chunkCost {
			chunkCost = loc.StoredLen
		}
		if budgeted > maxPRPrefetchBytes-chunkCost {
			continue
		}
		budgeted += chunkCost
		capped[h] = loc
	}
	if len(capped) == 0 {
		return nil
	}
	ranges := chunk.Coalesce(capped)
	out := make(map[string][]byte, len(capped))
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)

	for _, rng := range ranges {
		rng := rng
		if rng.Offset < 0 || rng.Length <= 0 || rng.Length > maxPRPrefetchBytes {
			continue
		}
		g.Go(func() error {
			rc, err := st.GetRange(gctx, "packs/"+rng.PackHash+".pack", rng.Offset, rng.Length)
			if err != nil {
				return nil
			}
			buf, rerr := io.ReadAll(io.LimitReader(rc, rng.Length+1))
			_ = rc.Close()
			if rerr != nil || int64(len(buf)) < rng.Length {
				return nil
			}
			local := make(map[string][]byte, len(rng.Hashes))
			for _, h := range rng.Hashes {
				loc := capped[h]
				relOff := loc.Offset - rng.Offset
				if relOff < 0 || relOff > int64(len(buf)) || loc.StoredLen > int64(len(buf))-relOff {
					continue
				}
				decoded, derr := chunk.DecodeChunkBytes(buf[relOff:relOff+loc.StoredLen], chunk.PackEntry{
					Hash:        h,
					Offset:      loc.Offset,
					StoredLen:   loc.StoredLen,
					RawLen:      loc.RawLen,
					Compression: loc.Compression,
				})
				if derr != nil {
					continue
				}
				local[h] = decoded
			}
			if len(local) > 0 {
				mu.Lock()
				for h, b := range local {
					out[h] = b
				}
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	return out
}

func materializeEntryToFile(ctx context.Context, st store.Store, entry manifest.Entry, locs map[string]chunk.Location, prefetched map[string][]byte, dstPath string, budget *diffByteBudget) error {
	if len(entry.Chunks) > maxDiffChunks {
		return fmt.Errorf("file chunk count exceeds diff limit")
	}
	f, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var written int64
	for _, h := range entry.Chunks {
		loc, ok := locs[h]
		if !ok {
			return fmt.Errorf("chunk %s missing", shortHash(h))
		}
		// Enforce byte limit on actual chunk lengths, never trusting client-supplied entry.Size.
		if loc.RawLen < 0 || int64(loc.RawLen) > maxDiffFileBytes || written+int64(loc.RawLen) > maxDiffFileBytes {
			return fmt.Errorf("file exceeds %d byte diff limit", maxDiffFileBytes)
		}
		raw, hit := prefetched[h]
		if !hit {
			var rerr error
			raw, rerr = chunk.ReadChunk(ctx, st, loc.PackHash, chunk.PackEntry{
				Hash:        h,
				Offset:      loc.Offset,
				StoredLen:   loc.StoredLen,
				RawLen:      loc.RawLen,
				Compression: loc.Compression,
			})
			if rerr != nil {
				return rerr
			}
		}
		if written+int64(len(raw)) > maxDiffFileBytes {
			return fmt.Errorf("file exceeds %d byte diff limit", maxDiffFileBytes)
		}
		if budget != nil && !budget.reserve(int64(len(raw))) {
			return fmt.Errorf("diff request exceeds %d byte total materialization budget", maxDiffTotalBytes)
		}
		n, err := f.Write(raw)
		if err != nil {
			return err
		}
		written += int64(n)
	}
	return f.Close()
}

// --- Server-Side Manifest-Only 3-Way Merge Engine ---

type mergeConflictError struct {
	Paths []string
}

func (e *mergeConflictError) Error() string {
	return fmt.Sprintf("merge conflicts in %d file(s): %s", len(e.Paths), strings.Join(e.Paths, ", "))
}

func entriesEqual(a, b *manifest.Entry) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.NormalizedKind() == b.NormalizedKind() &&
		a.Mode == b.Mode &&
		a.Size == b.Size &&
		a.FileHash == b.FileHash &&
		a.LinkTarget == b.LinkTarget
}

// findPathCollisions detects file<->directory collisions in a merged entry map
// (e.g., regular file "foo" coexisting with "foo/bar.txt").
func findPathCollisions(byPath map[string]manifest.Entry) []string {
	colliding := map[string]struct{}{}
	for p := range byPath {
		cur := p
		for {
			slash := strings.LastIndexByte(cur, '/')
			if slash <= 0 {
				break
			}
			cur = cur[:slash]
			if _, exists := byPath[cur]; exists {
				colliding[cur] = struct{}{}
				colliding[p] = struct{}{}
			}
		}
	}
	if len(colliding) == 0 {
		return nil
	}
	out := make([]string, 0, len(colliding))
	for p := range colliding {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func findThreeWayConflicts(ctx context.Context, st store.Store, lcaHash, baseHash, headHash string) ([]string, error) {
	lcaSnap, err := manifest.ReadSnapshot(ctx, st, lcaHash)
	if err != nil {
		return nil, err
	}
	baseSnap, err := manifest.ReadSnapshot(ctx, st, baseHash)
	if err != nil {
		return nil, err
	}
	headSnap, err := manifest.ReadSnapshot(ctx, st, headHash)
	if err != nil {
		return nil, err
	}
	lcaM, err := manifest.Load(ctx, st, lcaSnap.Manifest)
	if err != nil {
		return nil, err
	}
	baseM, err := manifest.Load(ctx, st, baseSnap.Manifest)
	if err != nil {
		return nil, err
	}
	headM, err := manifest.Load(ctx, st, headSnap.Manifest)
	if err != nil {
		return nil, err
	}
	baseChanges, err := manifest.DiffManifests(ctx, st, lcaM, baseM, lcaSnap.Manifest, baseSnap.Manifest)
	if err != nil {
		return nil, err
	}
	headChanges, err := manifest.DiffManifests(ctx, st, lcaM, headM, lcaSnap.Manifest, headSnap.Manifest)
	if err != nil {
		return nil, err
	}
	baseByPath := make(map[string]manifest.FileChange, len(baseChanges))
	for _, bc := range baseChanges {
		baseByPath[bc.Path] = bc
	}
	conflictSet := map[string]struct{}{}
	for _, hc := range headChanges {
		if bc, both := baseByPath[hc.Path]; both {
			if !entriesEqual(bc.New, hc.New) {
				conflictSet[hc.Path] = struct{}{}
			}
		}
	}
	// Check for file<->directory collisions in the tentative merged tree.
	baseEntries, err := manifest.Entries(ctx, st, baseM)
	if err != nil {
		return nil, err
	}
	merged := make(map[string]manifest.Entry, len(baseEntries)+len(headChanges))
	for _, e := range baseEntries {
		merged[e.Path] = e
	}
	for _, hc := range headChanges {
		if hc.Kind == manifest.ChangeDeleted || hc.New == nil {
			delete(merged, hc.Path)
		} else {
			merged[hc.Path] = *hc.New
		}
	}
	for _, cp := range findPathCollisions(merged) {
		conflictSet[cp] = struct{}{}
	}
	conflicts := make([]string, 0, len(conflictSet))
	for p := range conflictSet {
		conflicts = append(conflicts, p)
	}
	sort.Strings(conflicts)
	return conflicts, nil
}

// writeMergedManifestSidecars persists dirs/ and locs/ accelerators for a
// Hub-created merge manifest so subsequent browses/reads stay on the low-RTT
// fast path.
func writeMergedManifestSidecars(ctx context.Context, st store.Store, built *manifest.Built, manifestHash string, entries []manifest.Entry) error {
	idx := manifest.BuildDirIndex(manifestHash, entries)
	if built != nil {
		idx.SetReadmeLeafFromPages(built.Root.Pages)
	}
	if err := manifest.WriteDirIndex(ctx, st, idx); err != nil {
		return err
	}
	needed := map[string]struct{}{}
	for _, e := range entries {
		for _, h := range e.Chunks {
			needed[h] = struct{}{}
		}
	}
	var (
		locs   map[string]chunk.Location
		locErr error
		hasLoc = len(needed) > 0
	)
	if hasLoc {
		locs, locErr = locateChunks(ctx, st, needed)
		if locErr != nil {
			return locErr
		}
	}
	lookup := func(h string) (chunk.Location, bool) {
		loc, ok := locs[h]
		return loc, ok
	}
	if built != nil && len(built.Leaves) > 0 {
		for _, leaf := range built.Leaves {
			sidecar := manifest.BuildLeafChunkLocs(leaf.Hash, leaf.Manifest.Entries, lookup)
			if sidecar == nil {
				continue
			}
			if err := manifest.WriteLeafChunkLocs(ctx, st, sidecar); err != nil {
				return err
			}
		}
		return nil
	}
	if sidecar := manifest.BuildLeafChunkLocs(manifestHash, entries, lookup); sidecar != nil {
		if err := manifest.WriteLeafChunkLocs(ctx, st, sidecar); err != nil {
			return err
		}
	}
	return nil
}

// mergePullRequestInStore executes a fast-forward or manifest-only 3-way merge
// directly against blob storage (0 pack bytes copied!) and atomically
// CAS-updates refs/branches/<base>.
func (s *Server) mergePullRequestInStore(ctx context.Context, rp *db.Repo, pr *db.PullRequest, actor *db.User) (headSnap, baseSnap, mergedSnap string, err error) {
	if rp.StorageMode == "byobs" {
		return "", "", "", errors.New("connected BYOBS repositories are read-only")
	}
	st, err := s.repoStoreFor(ctx, rp)
	if err != nil {
		return "", "", "", err
	}
	if isRepoEncrypted(ctx, st) {
		return "", "", "", errors.New("zero-knowledge encrypted repositories must be merged locally with `furl merge`")
	}

	baseRef, baseETag, err := manifest.ReadRef(ctx, st, pr.BaseBranch)
	if err != nil {
		return "", "", "", fmt.Errorf("base branch %q not found", pr.BaseBranch)
	}
	headRef, _, err := manifest.ReadRef(ctx, st, pr.HeadBranch)
	if err != nil {
		return "", "", "", fmt.Errorf("head branch %q not found", pr.HeadBranch)
	}
	baseSnap = baseRef.Snapshot
	headSnap = headRef.Snapshot

	// Enforce RequireSigned branch rule on base branch if configured (fail-closed).
	rules, err := s.db.ListBranchRules(ctx, rp.ID)
	if err != nil {
		return "", "", "", errors.New("could not verify branch protection rules")
	}
	requireSigned := false
	maxRequiredApprovals := requiredApprovalsForBranch(rules, pr.BaseBranch)
	allowedLoaded := false
	var allowed []furlcrypto.AllowedSigner
	for _, rule := range rules {
		if matchBranchPattern(rule.Pattern, pr.BaseBranch) && rule.RequireSigned {
			requireSigned = true
			if !allowedLoaded {
				allowed = allowedSignersForRepo(ctx, s.db, rp)
				allowedLoaded = true
			}
			hs, serr := manifest.ReadSnapshot(ctx, st, headSnap)
			if serr != nil {
				return "", "", "", errors.New("cannot inspect head snapshot for signature")
			}
			vr := hs.Verify(allowed)
			if !vr.Signed || !vr.Valid {
				return "", "", "", fmt.Errorf("base branch %q requires signed commits (`furl commit -S`)", pr.BaseBranch)
			}
			if !vr.Trusted {
				return "", "", "", fmt.Errorf("base branch %q: commit signature is not trusted; register your SSH signing key at /settings/keys", pr.BaseBranch)
			}
		}
	}

	if maxRequiredApprovals > 0 {
		reviews, rerr := s.db.ListBindingPRReviews(ctx, rp.ID, pr.ID)
		if rerr != nil {
			return "", "", "", errors.New("could not verify pull request reviews")
		}
		summary := summarizePRReviews(reviews)
		if summary.ChangesRequestedCount > 0 {
			return "", "", "", errors.New("cannot merge while changes are requested")
		}
		if summary.ApprovedCount < maxRequiredApprovals {
			return "", "", "", fmt.Errorf("base branch %q requires %d approval(s) (have %d)", pr.BaseBranch, maxRequiredApprovals, summary.ApprovedCount)
		}
	}

	if requireCIForBranch(rules, pr.BaseBranch) {
		statuses, serr := s.db.ListCommitStatuses(ctx, rp.ID, headSnap)
		gate := evaluateCIGate(rules, pr.BaseBranch, statuses, serr)
		if gate.Required && !gate.Passing {
			return "", "", "", &ciGateError{Branch: pr.BaseBranch, State: gate.State, Reason: gate.Reason}
		}
	}

	// Case 1: Already merged or up-to-date.
	if baseSnap == headSnap {
		return headSnap, baseSnap, baseSnap, nil
	}
	if isAnc, aerr := manifest.IsAncestor(ctx, st, headSnap, baseSnap); aerr == nil && isAnc {
		return headSnap, baseSnap, baseSnap, nil
	}

	// Case 2: Clean fast-forward merge (base is ancestor of head) -> 1 atomic ref CAS!
	if isFF, aerr := manifest.IsAncestor(ctx, st, baseSnap, headSnap); aerr == nil && isFF {
		headManifest := headRef.Manifest
		if headManifest == "" {
			if hs, serr := manifest.ReadSnapshot(ctx, st, headSnap); serr == nil {
				headManifest = hs.Manifest
			}
		}
		newRef := manifest.Ref{
			Snapshot:  headSnap,
			Manifest:  headManifest,
			UpdatedAt: time.Now().UTC(),
			UpdatedBy: actor.Handle,
		}
		if _, err := manifest.WriteRef(ctx, st, pr.BaseBranch, newRef, baseETag); err != nil {
			return "", "", "", fmt.Errorf("concurrent push to %q; please retry merge: %w", pr.BaseBranch, err)
		}
		_ = s.db.TouchRepoPush(ctx, rp.ID)
		return headSnap, baseSnap, headSnap, nil
	}

	// Case 3: Manifest-only 3-way merge for non-overlapping changes (0 blob copies!).
	// Refuse creating an unsigned server-side merge commit when the base branch requires signatures.
	if requireSigned {
		return "", "", "", fmt.Errorf("base branch %q requires signed commits; merge %q locally with `furl merge %s && furl commit -S` so this PR can fast-forward", pr.BaseBranch, pr.BaseBranch, pr.BaseBranch)
	}
	lcaHash, err := manifest.FindLCA(ctx, st, baseSnap, headSnap)
	if err != nil || lcaHash == "" {
		return "", "", "", errors.New("branches do not share a common ancestor; merge locally with `furl merge`")
	}
	lcaSnapObj, err := manifest.ReadSnapshot(ctx, st, lcaHash)
	if err != nil {
		return "", "", "", err
	}
	baseSnapObj, err := manifest.ReadSnapshot(ctx, st, baseSnap)
	if err != nil {
		return "", "", "", err
	}
	headSnapObj, err := manifest.ReadSnapshot(ctx, st, headSnap)
	if err != nil {
		return "", "", "", err
	}
	lcaM, err := manifest.Load(ctx, st, lcaSnapObj.Manifest)
	if err != nil {
		return "", "", "", err
	}
	baseM, err := manifest.Load(ctx, st, baseSnapObj.Manifest)
	if err != nil {
		return "", "", "", err
	}
	headM, err := manifest.Load(ctx, st, headSnapObj.Manifest)
	if err != nil {
		return "", "", "", err
	}
	baseChanges, err := manifest.DiffManifests(ctx, st, lcaM, baseM, lcaSnapObj.Manifest, baseSnapObj.Manifest)
	if err != nil {
		return "", "", "", err
	}
	headChanges, err := manifest.DiffManifests(ctx, st, lcaM, headM, lcaSnapObj.Manifest, headSnapObj.Manifest)
	if err != nil {
		return "", "", "", err
	}
	baseByPath := make(map[string]manifest.FileChange, len(baseChanges))
	for _, bc := range baseChanges {
		baseByPath[bc.Path] = bc
	}
	var conflicts []string
	for _, hc := range headChanges {
		if bc, both := baseByPath[hc.Path]; both && !entriesEqual(bc.New, hc.New) {
			conflicts = append(conflicts, hc.Path)
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return "", "", "", &mergeConflictError{Paths: conflicts}
	}

	// Combine base entries + head changes purely at the manifest level.
	baseEntries, err := manifest.Entries(ctx, st, baseM)
	if err != nil {
		return "", "", "", err
	}
	byPath := make(map[string]manifest.Entry, len(baseEntries)+len(headChanges))
	for _, e := range baseEntries {
		byPath[e.Path] = e
	}
	for _, hc := range headChanges {
		if hc.Kind == manifest.ChangeDeleted || hc.New == nil {
			delete(byPath, hc.Path)
		} else {
			byPath[hc.Path] = *hc.New
		}
	}
	if collisions := findPathCollisions(byPath); len(collisions) > 0 {
		return "", "", "", &mergeConflictError{Paths: collisions}
	}
	mergedEntries := make([]manifest.Entry, 0, len(byPath))
	for _, e := range byPath {
		mergedEntries = append(mergedEntries, e)
	}
	built, err := manifest.Build(mergedEntries)
	if err != nil {
		return "", "", "", err
	}
	mergedManifestHash, err := manifest.PersistAll(ctx, st, built)
	if err != nil {
		return "", "", "", err
	}
	authorDisplay := actor.Handle
	if actor.Email != "" {
		authorDisplay = fmt.Sprintf("%s <%s>", actor.Handle, actor.Email)
	}
	mergeAncestors := manifest.BuildAncestors(baseSnap, baseSnapObj)
	mergeSnapshot := manifest.Snapshot{
		Version:     1,
		Parents:     []string{baseSnap, headSnap},
		Manifest:    mergedManifestHash,
		CreatedAt:   time.Now().UTC(),
		Author:      authorDisplay,
		AuthorName:  actor.Handle,
		AuthorEmail: actor.Email,
		Message:     fmt.Sprintf("Merge pull request #%d from %s: %s", pr.Number, pr.HeadBranch, pr.Title),
		Meta:        headSnapObj.Meta,
		Ancestors:   mergeAncestors,
	}
	mergedSnap, err = manifest.WriteSnapshot(ctx, st, mergeSnapshot)
	if err != nil {
		return "", "", "", err
	}
	if err := writeMergedManifestSidecars(ctx, st, built, mergedManifestHash, mergedEntries); err != nil {
		return "", "", "", err
	}
	if len(mergeAncestors) > 0 {
		if err := manifest.WriteAncestors(ctx, st, &manifest.AncestorList{
			Version:   manifest.AncestorListVersion,
			Snapshot:  mergedSnap,
			Ancestors: mergeAncestors,
		}); err != nil {
			return "", "", "", err
		}
	}
	newRef := manifest.Ref{
		Snapshot:  mergedSnap,
		Manifest:  mergedManifestHash,
		UpdatedAt: time.Now().UTC(),
		UpdatedBy: actor.Handle,
	}
	if _, err := manifest.WriteRef(ctx, st, pr.BaseBranch, newRef, baseETag); err != nil {
		return "", "", "", fmt.Errorf("concurrent push to %q; please retry merge: %w", pr.BaseBranch, err)
	}
	_ = s.db.TouchRepoPush(ctx, rp.ID)
	return headSnap, baseSnap, mergedSnap, nil
}

func (s *Server) emitMergePushEvent(ctx context.Context, st store.Store, branch, before, after, actorHandle string) {
	author := actorHandle
	msg := ""
	if snap, err := manifest.ReadSnapshot(ctx, st, after); err == nil {
		msg = snap.Message
		if da := snap.DisplayAuthor(); da != "" {
			author = da
		}
	}
	_ = s.writeWebPushEvent(ctx, st, branch, before, after, author, msg)
}

func (s *Server) executePRMerge(ctx context.Context, rp *db.Repo, pr *db.PullRequest, actor *db.User, deleteHead bool) (headSnap, baseSnap, mergedSnap string, err error) {
	headSnap, baseSnap, mergedSnap, err = s.mergePullRequestInStore(ctx, rp, pr, actor)
	if err != nil {
		return "", "", "", err
	}
	if err := s.db.MarkPullRequestMerged(ctx, pr.ID, headSnap, baseSnap, mergedSnap, actor.ID); err != nil {
		return "", "", "", errors.New("pull request was already merged or closed")
	}
	s.retargetStackedChildPRs(ctx, rp, pr, actor, mergedSnap)
	if deleteHead && pr.HeadBranch != rp.DefaultBranch {
		protected := false
		if rules, rerr := s.db.ListBranchRules(ctx, rp.ID); rerr == nil {
			for _, rule := range rules {
				if matchBranchPattern(rule.Pattern, pr.HeadBranch) {
					protected = true
					break
				}
			}
		} else {
			protected = true
		}
		if !protected {
			if st, serr := s.repoStoreFor(ctx, rp); serr == nil {
				_ = st.Delete(ctx, "refs/branches/"+pr.HeadBranch)
			}
		}
	}
	if st, serr := s.repoStoreFor(ctx, rp); serr == nil {
		s.emitMergePushEvent(ctx, st, pr.BaseBranch, baseSnap, mergedSnap, actor.Handle)
	}
	updated := pr
	if got, gerr := s.db.GetPullRequestByNumber(ctx, rp.ID, pr.Number); gerr == nil {
		updated = got
	}
	fields := pullRequestWebhookFields(updated)
	fields["sender"] = actor.Handle
	s.emitWebhook(rp, "pull_request", "merged", fields)
	s.emitPRLinearSync(rp, updated, "merged")
	return headSnap, baseSnap, mergedSnap, nil
}

func pullRequestWebhookFields(pr *db.PullRequest) map[string]any {
	if pr == nil {
		return map[string]any{}
	}
	return map[string]any{
		"number":      pr.Number,
		"title":       pr.Title,
		"body":        pr.Body,
		"state":       pr.State,
		"author":      pr.AuthorHandle,
		"head_branch": pr.HeadBranch,
		"base_branch": pr.BaseBranch,
		"pull_request": map[string]any{
			"id":              pr.ID,
			"number":          pr.Number,
			"title":           pr.Title,
			"body":            pr.Body,
			"state":           pr.State,
			"author":          pr.AuthorHandle,
			"head_branch":     pr.HeadBranch,
			"base_branch":     pr.BaseBranch,
			"head_snapshot":   pr.HeadSnapshot,
			"base_snapshot":   pr.BaseSnapshot,
			"merged_snapshot": pr.MergedSnapshot,
			"merged_by":       pr.MergedBy,
			"merged_at":       pr.MergedAt,
			"created_at":      pr.CreatedAt,
			"updated_at":      pr.UpdatedAt,
		},
	}
}

func commentWebhookFields(pr *db.PullRequest, c *db.PRComment, sender string) map[string]any {
	fields := pullRequestWebhookFields(pr)
	fields["sender"] = sender
	if c != nil {
		fields["comment"] = map[string]any{
			"id":          c.ID,
			"body":        c.Body,
			"author":      c.AuthorHandle,
			"file_path":   c.FilePath,
			"anchor_kind": c.AnchorKind,
			"side":        c.Side,
			"line_start":  c.LineStart,
			"line_end":    c.LineEnd,
			"quote":       c.Quote,
			"created_at":  c.CreatedAt,
		}
	}
	return fields
}

// --- Pull Request Web Handlers ---

func repoPullsURL(owner, repoName, state, q, author string) string {
	v := url.Values{}
	if state != "" {
		v.Set("state", state)
	}
	if q != "" {
		v.Set("q", q)
	}
	if author != "" {
		v.Set("author", author)
	}
	base := fmt.Sprintf("/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(repoName))
	if enc := v.Encode(); enc != "" {
		return base + "?" + enc
	}
	return base
}

func (s *Server) handleRepoPullsList(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	state := r.URL.Query().Get("state")
	if state != "merged" && state != "closed" && state != "all" {
		state = "open"
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	author := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("author")), "@")
	var prs []db.PullRequest
	if q != "" || author != "" {
		prs, _ = s.db.SearchPullRequests(r.Context(), rp.ID, state, q, author)
	} else {
		prs, _ = s.db.ListPullRequests(r.Context(), rp.ID, state)
	}
	authors, _ := s.db.ListPullRequestAuthors(r.Context(), rp.ID)
	openCnt, mergedCnt, closedCnt, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	openPRs, _ := s.db.ListPullRequests(r.Context(), rp.ID, "open")
	stackParents := stackParentByPRNumber(openPRs)
	s.render(w, r, "pulls.html", map[string]any{
		"Title":          fmt.Sprintf("Pull Requests · %s/%s · furl hub", rp.OwnerHandle, rp.Name),
		"Repo":           rp,
		"Role":           role,
		"IsAdmin":        role == "admin",
		"CanWrite":       roleAtLeast(role, "write"),
		"Starred":        starred,
		"Pulls":          prs,
		"StackParents":   stackParents,
		"State":          state,
		"Query":          q,
		"Author":         author,
		"Authors":        authors,
		"OpenURL":        repoPullsURL(rp.OwnerHandle, rp.Name, "open", q, author),
		"MergedURL":      repoPullsURL(rp.OwnerHandle, rp.Name, "merged", q, author),
		"ClosedURL":      repoPullsURL(rp.OwnerHandle, rp.Name, "closed", q, author),
		"AllURL":         repoPullsURL(rp.OwnerHandle, rp.Name, "all", q, author),
		"ClearQueryURL":  repoPullsURL(rp.OwnerHandle, rp.Name, state, "", author),
		"ClearAuthorURL": repoPullsURL(rp.OwnerHandle, rp.Name, state, q, ""),
		"ClearAllURL":    repoPullsURL(rp.OwnerHandle, rp.Name, state, "", ""),
		"OpenCount":      openCnt,
		"MergedCount":    mergedCnt,
		"ClosedCount":    closedCnt,
		"Linear":         s.linearConfigForRepo(r.Context(), rp.ID),
		"ActiveTab":      "pulls",
	})
}

func (s *Server) handleRepoPullNewPage(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "write")
	if !ok {
		return
	}
	var branches []BrowseBranch
	if st, err := s.repoStoreFor(r.Context(), rp); err == nil {
		rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
		branches, _ = listRepoBranches(r.Context(), st, rules)
	}
	base := strings.TrimSpace(r.URL.Query().Get("base"))
	if base == "" {
		base = rp.DefaultBranch
	}
	head := strings.TrimSpace(r.URL.Query().Get("head"))
	if head == "" {
		for _, b := range branches {
			if b.Name != base {
				head = b.Name
				break
			}
		}
	}
	openCnt, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	s.render(w, r, "pull_new.html", map[string]any{
		"Title":     fmt.Sprintf("New Pull Request · %s/%s · furl hub", rp.OwnerHandle, rp.Name),
		"Repo":      rp,
		"Role":      role,
		"IsAdmin":   role == "admin",
		"CanWrite":  true,
		"Starred":   starred,
		"Branches":  branches,
		"Base":      base,
		"Head":      head,
		"OpenCount": openCnt,
		"ActiveTab": "pulls",
	})
}

func (s *Server) handleRepoPullCreate(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, u, role, ok := s.lookupRepoWeb(w, r, "write")
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPRFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "request body too large or invalid form", http.StatusBadRequest)
		return
	}
	base := strings.TrimSpace(r.FormValue("base_branch"))
	head := strings.TrimSpace(r.FormValue("head_branch"))
	title := strings.TrimSpace(r.FormValue("title"))
	body := strings.TrimSpace(r.FormValue("body"))

	renderErr := func(msg string) {
		var branches []BrowseBranch
		if st, err := s.repoStoreFor(r.Context(), rp); err == nil {
			rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
			branches, _ = listRepoBranches(r.Context(), st, rules)
		}
		openCnt, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "pull_new.html", map[string]any{
			"Title":     fmt.Sprintf("New Pull Request · %s/%s · furl hub", rp.OwnerHandle, rp.Name),
			"Repo":      rp,
			"Role":      role,
			"IsAdmin":   role == "admin",
			"CanWrite":  true,
			"Branches":  branches,
			"Base":      base,
			"Head":      head,
			"PRTitle":   title,
			"PRBody":    body,
			"Error":     msg,
			"OpenCount": openCnt,
			"ActiveTab": "pulls",
		})
	}

	if err := store.ValidateRefName(base); err != nil {
		renderErr("Invalid base branch.")
		return
	}
	if err := store.ValidateRefName(head); err != nil {
		renderErr("Invalid head branch.")
		return
	}
	if base == head {
		renderErr("Base and head branches must be different.")
		return
	}
	if title == "" {
		renderErr("Pull request title is required.")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		renderErr("Could not access repository storage.")
		return
	}
	baseRef, _, err := manifest.ReadRef(r.Context(), st, base)
	if err != nil {
		renderErr(fmt.Sprintf("Base branch %q does not exist.", base))
		return
	}
	headRef, _, err := manifest.ReadRef(r.Context(), st, head)
	if err != nil {
		renderErr(fmt.Sprintf("Head branch %q does not exist.", head))
		return
	}

	pr, err := s.db.CreatePullRequest(r.Context(), db.PullRequest{
		RepoID:       rp.ID,
		Title:        title,
		Body:         body,
		AuthorID:     u.ID,
		HeadBranch:   head,
		BaseBranch:   base,
		HeadSnapshot: headRef.Snapshot,
		BaseSnapshot: baseRef.Snapshot,
	})
	if err != nil {
		renderErr("Could not create pull request.")
		return
	}
	s.notifyPRParticipants(r.Context(), s.baseURL(r), rp, pr, u, body, "opened a pull request", "", false, nil)
	openedFields := pullRequestWebhookFields(pr)
	openedFields["sender"] = u.Handle
	s.emitWebhook(rp, "pull_request", "opened", openedFields)
	s.emitPRLinearSync(rp, pr, "opened")
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number), http.StatusSeeOther)
}

func attachInlineComments(files []WebDiffFile, comments []db.PRComment) {
	byPath := make(map[string]int, len(files))
	for i := range files {
		byPath[files[i].Path] = i
	}
	for _, c := range comments {
		if !c.IsInline() {
			continue
		}
		idx, ok := byPath[c.FilePath]
		if !ok {
			continue
		}
		if files[idx].InlineComments == nil {
			files[idx].InlineComments = map[string][]db.PRComment{}
		}
		key := commentAnchorKey(c)
		files[idx].InlineComments[key] = append(files[idx].InlineComments[key], c)
		if (c.AnchorKind == "line" || c.AnchorKind == "row") && c.LineStart > 0 {
			if files[idx].CommentedRanges == nil {
				files[idx].CommentedRanges = map[string][]string{}
			}
			end := c.LineEnd
			if end < c.LineStart {
				end = c.LineStart
			}
			if maxEnd := c.LineStart + 500; end > maxEnd {
				end = maxEnd
			}
			for n := c.LineStart; n <= end; n++ {
				var rangeKey string
				if c.AnchorKind == "row" {
					rangeKey = fmt.Sprintf("row:%d", n)
				} else {
					rangeKey = fmt.Sprintf("line:%s:%d", normalizeLineSide(c.Side), n)
				}
				files[idx].CommentedRanges[rangeKey] = append(files[idx].CommentedRanges[rangeKey], c.ID)
			}
		}
		if len(files[idx].RawTextHunks) > 0 && c.AnchorKind == "line" {
			files[idx].RawLineCommentCount++
		}
	}
}

// buildDiffFilesFromChanges materializes up to maxDiffFiles changes in one
// parallel coalesced pass over pack indexes and produces WebDiffFile structs
// in deterministic order.
func buildDiffFilesFromChanges(ctx context.Context, st store.Store, rp *db.Repo, fromSnap, toSnap string, changes []manifest.FileChange) ([]WebDiffFile, bool, error) {
	files, truncated, _, err := buildDiffFilesFromChangesDetailed(ctx, st, rp, fromSnap, toSnap, changes)
	return files, truncated, err
}

func buildDiffFilesFromChangesDetailed(ctx context.Context, st store.Store, rp *db.Repo, fromSnap, toSnap string, changes []manifest.FileChange) ([]WebDiffFile, bool, bool, error) {
	limit := len(changes)
	truncated := false
	if limit > maxDiffFiles {
		limit = maxDiffFiles
		truncated = true
	}
	neededChunks := map[string]struct{}{}
	for _, ch := range changes[:limit] {
		if ch.Old != nil && ch.Old.Size > 0 && ch.Old.Size <= maxDiffFileBytes && len(ch.Old.Chunks) <= maxDiffChunks {
			for _, h := range ch.Old.Chunks {
				neededChunks[h] = struct{}{}
			}
		}
		if ch.New != nil && ch.New.Size > 0 && ch.New.Size <= maxDiffFileBytes && len(ch.New.Chunks) <= maxDiffChunks {
			for _, h := range ch.New.Chunks {
				neededChunks[h] = struct{}{}
			}
		}
	}
	var chunkLocs map[string]chunk.Location
	var prefetched map[string][]byte
	degraded := false
	if len(neededChunks) > 0 {
		var lerr error
		chunkLocs, lerr = locateChunks(ctx, st, neededChunks)
		if lerr != nil {
			degraded = true
		}
		prefetched = prefetchDiffChunks(ctx, st, chunkLocs)
	}
	scratchRoot, err := os.MkdirTemp("", "furl-hub-diff-*")
	if err != nil {
		return nil, false, true, err
	}
	defer func() { _ = os.RemoveAll(scratchRoot) }()

	files := make([]WebDiffFile, limit)
	budget := newDiffByteBudget(maxDiffTotalBytes)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, ch := range changes[:limit] {
		i, ch := i, ch
		g.Go(func() error {
			files[i] = buildWebFileDiff(gctx, st, rp, fromSnap, toSnap, ch, chunkLocs, prefetched, filepath.Join(scratchRoot, fmt.Sprintf("f%d", i)), budget)
			return nil
		})
	}
	_ = g.Wait()
	for _, f := range files {
		if f.degraded {
			degraded = true
			break
		}
	}
	if ctx.Err() != nil {
		degraded = true
	}
	return files, truncated, degraded, nil
}

// computePinnedCommitFiles computes the diff files for a specific snapshot:
// either that single commit (parent -> snap) or the full PR diff up to snap
// (fromSnap -> snap) when scopeAll is true.
func computePinnedCommitFiles(ctx context.Context, st store.Store, rp *db.Repo, fromSnap, pinnedSnap string, scopeAll bool) (files []WebDiffFile, totalChanged int, diffTruncated bool, commitMsg string, err error) {
	snapObj, err := manifest.ReadSnapshot(ctx, st, pinnedSnap)
	if err != nil {
		return nil, 0, false, "", err
	}
	commitMsg = snapObj.Message
	headM, err := manifest.Load(ctx, st, snapObj.Manifest)
	if err != nil {
		return nil, 0, false, commitMsg, err
	}

	diffFrom := fromSnap
	if !scopeAll {
		diffFrom = ""
		if len(snapObj.Parents) > 0 {
			diffFrom = snapObj.Parents[0]
		}
	}

	var fromM *manifest.Manifest
	var fromMHash string
	if diffFrom != "" {
		fObj, ferr := manifest.ReadSnapshot(ctx, st, diffFrom)
		if ferr != nil {
			return nil, 0, false, commitMsg, ferr
		}
		fromM, err = manifest.Load(ctx, st, fObj.Manifest)
		if err != nil {
			return nil, 0, false, commitMsg, err
		}
		fromMHash = fObj.Manifest
	} else {
		built, berr := manifest.Build(nil)
		if berr != nil {
			return nil, 0, false, commitMsg, berr
		}
		fromM = &built.Root
	}
	changes, err := manifest.DiffManifests(ctx, st, fromM, headM, fromMHash, snapObj.Manifest)
	if err != nil {
		return nil, 0, false, commitMsg, err
	}
	release, aerr := acquireDiffSem(ctx)
	if aerr != nil {
		return nil, 0, false, commitMsg, aerr
	}
	defer release()
	files, diffTruncated, err = buildDiffFilesFromChanges(ctx, st, rp, diffFrom, pinnedSnap, changes)
	return files, len(changes), diffTruncated, commitMsg, err
}

func snapshotInPR(ctx context.Context, st store.Store, pr *db.PullRequest, cmp *CompareResult, snap string) bool {
	if snap == "" {
		return false
	}
	if snap == pr.HeadSnapshot || snap == pr.MergedSnapshot {
		return true
	}
	if cmp != nil {
		if snap == cmp.HeadSnapshot {
			return true
		}
		for _, c := range cmp.Commits {
			if c.Hash == snap {
				return true
			}
		}
		if cmp.HeadSnapshot != "" {
			if ok, err := manifest.IsAncestor(ctx, st, snap, cmp.HeadSnapshot); err == nil && ok {
				// Exclude base-branch ancestry (e.g. a parent stacked PR's
				// commits) so pinned permalinks stay within this PR's range.
				if cmp.BaseSnapshot != "" && snap != cmp.HeadSnapshot {
					if baseAnc, berr := manifest.IsAncestor(ctx, st, snap, cmp.BaseSnapshot); berr == nil && baseAnc {
						return false
					}
				}
				return true
			}
		}
	}
	return false
}

// PRTimelineItem interleaves PR comments and PR reviews chronologically in the
// Conversation timeline.
type PRTimelineItem struct {
	Kind      string // "comment" | "review"
	CreatedAt time.Time
	Comment   *db.PRComment
	Review    *db.PRReview
}

func buildPRTimeline(comments []db.PRComment, reviews []db.PRReview) []PRTimelineItem {
	out := make([]PRTimelineItem, 0, len(comments)+len(reviews))
	for i := range comments {
		c := comments[i]
		out = append(out, PRTimelineItem{Kind: "comment", CreatedAt: c.CreatedAt, Comment: &c})
	}
	for i := range reviews {
		rv := reviews[i]
		out = append(out, PRTimelineItem{Kind: "review", CreatedAt: rv.CreatedAt, Review: &rv})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// PRCheckSummary summarizes all commit statuses reported for a PR head
// snapshot across any CI provider (GitHub Actions, Blacksmith, Buildkite,
// CircleCI, custom webhooks, or `furl hub status set`).
type PRCheckSummary struct {
	Total        int
	SuccessCount int
	PendingCount int
	FailureCount int
	OverallState string // "failure", "pending", "success", or ""
	Title        string
	Detail       string
}

func prCheckStateRank(state string) int {
	switch state {
	case "success":
		return 2
	case "pending":
		return 1
	default:
		return 0
	}
}

// sortPRCheckStatuses returns a copy of statuses ordered with failures first,
// then pending/in-progress checks, then passing checks (alphabetical within
// each bucket) so high-volume CI suites surface actionable items at the top of
// the scrollable checks list.
func sortPRCheckStatuses(statuses []db.CommitStatus) []db.CommitStatus {
	if len(statuses) <= 1 {
		return statuses
	}
	out := make([]db.CommitStatus, len(statuses))
	copy(out, statuses)
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := prCheckStateRank(out[i].State), prCheckStateRank(out[j].State)
		if ri != rj {
			return ri < rj
		}
		return out[i].Context < out[j].Context
	})
	return out
}

func summarizePRChecks(statuses []db.CommitStatus) PRCheckSummary {
	var out PRCheckSummary
	out.Total = len(statuses)
	if out.Total == 0 {
		return out
	}
	for _, st := range statuses {
		switch st.State {
		case "success":
			out.SuccessCount++
		case "pending":
			out.PendingCount++
		default:
			out.FailureCount++
		}
	}
	var parts []string
	if out.FailureCount > 0 {
		parts = append(parts, fmt.Sprintf("%d failing", out.FailureCount))
	}
	if out.PendingCount > 0 {
		parts = append(parts, fmt.Sprintf("%d in progress", out.PendingCount))
	}
	if out.SuccessCount > 0 {
		if out.FailureCount == 0 && out.PendingCount == 0 {
			parts = append(parts, fmt.Sprintf("%d/%d passing", out.SuccessCount, out.Total))
		} else {
			parts = append(parts, fmt.Sprintf("%d passing", out.SuccessCount))
		}
	}
	out.Detail = strings.Join(parts, " · ")
	switch {
	case out.FailureCount > 0:
		out.OverallState = "failure"
		out.Title = "Some checks failed"
	case out.PendingCount > 0:
		out.OverallState = "pending"
		out.Title = "Checks in progress"
	default:
		out.OverallState = "success"
		out.Title = "All checks passed"
	}
	return out
}

// PRCheckRow is one row in the PR Checks panel: either a reported commit
// status or a required check pattern that has not reported yet.
type PRCheckRow struct {
	Context     string
	State       string // "failure", "error", "pending", "missing", "success"
	Description string
	TargetURL   string
	UpdatedAt   time.Time
	Requirement string // "required", "optional", or ""
	NeverSeen   bool
	IsMissing   bool
}

func buildPRCheckRows(statuses []db.CommitStatus, gate CIGateResult, knownContexts []string) []PRCheckRow {
	rows := make([]PRCheckRow, 0, len(statuses)+len(gate.MissingChecks))
	for _, st := range statuses {
		requirement := ""
		if gate.Required {
			if gate.RequiredContexts[st.Context] {
				requirement = "required"
			} else {
				requirement = "optional"
			}
		}
		rows = append(rows, PRCheckRow{
			Context:     st.Context,
			State:       st.State,
			Description: st.Description,
			TargetURL:   st.TargetURL,
			UpdatedAt:   st.UpdatedAt,
			Requirement: requirement,
		})
	}
	for _, pattern := range gate.MissingChecks {
		rows = append(rows, PRCheckRow{
			Context:     pattern,
			State:       "missing",
			Description: "Expected — waiting for status to be reported",
			Requirement: "required",
			NeverSeen:   countMatchingCheckContexts(pattern, knownContexts) == 0,
			IsMissing:   true,
		})
	}
	sortPRCheckRows(rows)
	return rows
}

func prCheckRowBucket(row PRCheckRow) int {
	required := row.Requirement == "required"
	failing := row.State == "failure" || row.State == "error"
	pending := row.State == "pending"
	missing := row.IsMissing || row.State == "missing"
	switch {
	case required && failing:
		return 0
	case required && pending:
		return 1
	case required && missing:
		return 2
	case !required && failing:
		return 3
	case !required && pending:
		return 4
	case required:
		return 5
	default:
		return 6
	}
}

// sortPRCheckRows orders rows: required failures → required pending → required
// missing/waiting → optional failures → optional pending → required passing →
// optional passing, alphabetical by Context within each bucket.
func sortPRCheckRows(rows []PRCheckRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		bi, bj := prCheckRowBucket(rows[i]), prCheckRowBucket(rows[j])
		if bi != bj {
			return bi < bj
		}
		if rows[i].Context != rows[j].Context {
			return rows[i].Context < rows[j].Context
		}
		return rows[i].State < rows[j].State
	})
}

// summarizePRChecksForGate builds the PR checks panel summary. When ciRequired
// is false it preserves the existing all-checks summary; when true the overall
// state, title, and primary counts reflect required checks, with optional
// checks reported separately in the detail line.
func summarizePRChecksForGate(rows []PRCheckRow, ciRequired bool) PRCheckSummary {
	if !ciRequired {
		statuses := make([]db.CommitStatus, 0, len(rows))
		for _, row := range rows {
			if row.IsMissing {
				continue
			}
			statuses = append(statuses, db.CommitStatus{Context: row.Context, State: row.State})
		}
		return summarizePRChecks(statuses)
	}
	var out PRCheckSummary
	out.Total = len(rows)
	var reqFail, reqPend, reqMiss, reqPass int
	var optFail, optPend, optPass int
	for _, row := range rows {
		required := row.Requirement == "required"
		failing := row.State == "failure" || row.State == "error"
		pending := row.State == "pending"
		missing := row.IsMissing || row.State == "missing"
		switch {
		case required && failing:
			reqFail++
		case required && pending:
			reqPend++
		case required && missing:
			reqMiss++
		case required:
			reqPass++
		case failing:
			optFail++
		case pending:
			optPend++
		default:
			optPass++
		}
	}
	var parts []string
	if reqFail > 0 {
		parts = append(parts, fmt.Sprintf("%d required failing", reqFail))
	}
	if reqPend > 0 {
		parts = append(parts, fmt.Sprintf("%d required in progress", reqPend))
	}
	if reqMiss > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", reqMiss))
	}
	if reqPass > 0 {
		parts = append(parts, fmt.Sprintf("%d required passing", reqPass))
	}
	if optFail > 0 {
		parts = append(parts, fmt.Sprintf("%d optional failing", optFail))
	}
	if optPend > 0 {
		parts = append(parts, fmt.Sprintf("%d optional in progress", optPend))
	}
	if optPass > 0 {
		parts = append(parts, fmt.Sprintf("%d optional passing", optPass))
	}
	out.SuccessCount = reqPass + optPass
	out.PendingCount = reqPend + optPend + reqMiss
	out.FailureCount = reqFail + optFail
	out.Detail = strings.Join(parts, " · ")
	reqTotal := reqFail + reqPend + reqMiss + reqPass
	switch {
	case reqFail > 0:
		out.OverallState = "failure"
		out.Title = "Some required checks failed"
	case reqPend > 0:
		out.OverallState = "pending"
		out.Title = "Required checks in progress"
	case reqMiss > 0 || reqTotal == 0:
		out.OverallState = "pending"
		out.Title = "Waiting for required checks"
	default:
		out.OverallState = "success"
		out.Title = "All required checks passed"
	}
	return out
}

func (s *Server) handleRepoPullDetail(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	comments, _ := s.db.ListPRComments(r.Context(), pr.ID)
	reviews, _ := s.db.ListPRReviews(r.Context(), pr.ID)
	bindingReviews, _ := s.db.ListBindingPRReviews(r.Context(), rp.ID, pr.ID)
	reviewSummary := summarizePRReviews(bindingReviews)
	rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
	requiredApprovals := requiredApprovalsForBranch(rules, pr.BaseBranch)
	ciRequired := requireCIForBranch(rules, pr.BaseBranch)
	openCnt, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)

	pinnedSnap := strings.TrimSpace(r.PathValue("snapshot"))
	pinnedScopeAll := r.URL.Query().Get("scope") == "all"
	var pinnedCommit *BrowseCommit

	var cmp *CompareResult
	var headStatuses []db.CommitStatus
	var activeDiffSnap string
	if st, serr := s.repoStoreFor(r.Context(), rp); serr == nil {
		baseOverride, headOverride := "", ""
		if pr.State != "open" {
			baseOverride = pr.BaseSnapshot
			headOverride = pr.HeadSnapshot
		}
		cmp, _ = s.computeCompareCached(r.Context(), st, rp, pr.BaseBranch, pr.HeadBranch, baseOverride, headOverride)
		if cmp != nil && cmp.HeadSnapshot != "" {
			activeDiffSnap = cmp.HeadSnapshot
			headStatuses, _ = s.db.ListCommitStatuses(r.Context(), rp.ID, cmp.HeadSnapshot)
		}
		if pinnedSnap != "" {
			snapObj, rerr := manifest.ReadSnapshot(r.Context(), st, pinnedSnap)
			if rerr != nil || !snapshotInPR(r.Context(), st, pr, cmp, pinnedSnap) {
				http.NotFound(w, r)
				return
			}
			activeDiffSnap = pinnedSnap
			pinnedSigned, pinnedUnverified := verifyCommitSignature(snapObj, allowedSignersForRepo(r.Context(), s.db, rp))
			pinnedIsSync := false
			if cmp != nil {
				for _, c := range cmp.Commits {
					if c.Hash == pinnedSnap {
						pinnedIsSync = c.IsSyncMerge
						break
					}
				}
			}
			pinnedCommit = &BrowseCommit{
				Hash:             pinnedSnap,
				ShortHash:        shortHash(pinnedSnap),
				Parents:          snapObj.Parents,
				Message:          snapObj.Message,
				Author:           snapObj.DisplayAuthor(),
				CreatedAt:        snapObj.CreatedAt,
				Signed:           pinnedSigned,
				SignedUnverified: pinnedUnverified,
				IsSyncMerge:      pinnedIsSync,
				Meta:             snapObj.Meta,
			}
			if cmp != nil && !cmp.Encrypted {
				diffFrom := cmp.BaseSnapshot
				if cmp.LCASnapshot != "" && cmp.MergeStatus != "up-to-date" {
					diffFrom = cmp.LCASnapshot
				}
				files, total, trunc, _, perr := computePinnedCommitFiles(r.Context(), st, rp, diffFrom, pinnedSnap, pinnedScopeAll)
				if perr == nil {
					cmp.Files = files
					cmp.TotalChanged = total
					cmp.DiffTruncated = trunc
				}
			}
		}
		if cmp != nil {
			attachInlineComments(cmp.Files, comments)
		}
	}

	prBasePath := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	permalinkPath := prBasePath
	if activeDiffSnap != "" {
		permalinkPath = prBasePath + "/commits/" + url.PathEscape(activeDiffSnap)
		if pinnedScopeAll || (pinnedSnap == "" && cmp != nil && len(cmp.Commits) > 1) {
			permalinkPath += "?scope=all"
		}
	}

	ciPassing := true
	ciBlockReason := ""
	var ciGate CIGateResult
	if ciRequired {
		headSnap := pr.HeadSnapshot
		if pr.State == "open" && cmp != nil && cmp.HeadSnapshot != "" {
			headSnap = cmp.HeadSnapshot
		}
		ciStatuses, ciErr := s.db.ListCommitStatuses(r.Context(), rp.ID, headSnap)
		ciGate = evaluateCIGate(rules, pr.BaseBranch, ciStatuses, ciErr)
		if len(ciStatuses) > 0 {
			headStatuses = ciStatuses
		}
		if ciGate.Required && !ciGate.Passing {
			ciPassing = false
			ciBlockReason = (&ciGateError{Branch: pr.BaseBranch, State: ciGate.State, Reason: ciGate.Reason}).Error()
		}
	}
	var knownContexts []string
	if ciGate.Required && len(ciGate.MissingChecks) > 0 {
		knownContexts, _ = s.db.ListRepoStatusContexts(r.Context(), rp.ID)
	}
	checkRows := buildPRCheckRows(headStatuses, ciGate, knownContexts)
	reviewBlocked := false
	reviewBlockReason := ""
	if requiredApprovals > 0 {
		if reviewSummary.ChangesRequestedCount > 0 {
			reviewBlocked = true
			reviewBlockReason = "cannot merge while changes are requested"
		} else if reviewSummary.ApprovedCount < requiredApprovals {
			reviewBlocked = true
			reviewBlockReason = fmt.Sprintf("base branch %q requires %d approval(s) (have %d)", pr.BaseBranch, requiredApprovals, reviewSummary.ApprovedCount)
		}
	}
	mergeBlocked := (ciRequired && !ciPassing) || reviewBlocked
	mergeBlockReason := ""
	if ciRequired && !ciPassing {
		mergeBlockReason = ciBlockReason
	} else if reviewBlocked {
		mergeBlockReason = reviewBlockReason
	}

	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	canEdit := u != nil && (roleAtLeast(role, "write") || (pr.AuthorID != "" && pr.AuthorID == u.ID))
	allPRs, _ := s.db.ListPullRequests(r.Context(), rp.ID, "all")
	stack := buildPRStack(allPRs, pr)
	s.populateStackMetrics(r.Context(), rp, allPRs, pr, stack)
	var stackBranches []BrowseBranch
	if canEdit && pr.State == "open" {
		if st, serr := s.repoStoreFor(r.Context(), rp); serr == nil {
			rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
			stackBranches, _ = listRepoBranches(r.Context(), st, rules)
		}
	}
	data := map[string]any{
		"Title":             fmt.Sprintf("#%d %s · %s/%s · furl hub", pr.Number, pr.Title, rp.OwnerHandle, rp.Name),
		"Repo":              rp,
		"Role":              role,
		"IsAdmin":           role == "admin",
		"CanWrite":          roleAtLeast(role, "write"),
		"CanEdit":           canEdit,
		"Starred":           starred,
		"PR":                pr,
		"Comments":          comments,
		"Reviews":           reviews,
		"Timeline":          buildPRTimeline(comments, reviews),
		"ReviewSummary":     reviewSummary,
		"RequiredApprovals": requiredApprovals,
		"ReviewBlocked":     reviewBlocked,
		"ReviewBlockReason": reviewBlockReason,
		"MergeBlocked":      mergeBlocked,
		"MergeBlockReason":  mergeBlockReason,
		"CIRequired":        ciRequired,
		"CIPassing":         ciPassing,
		"CIBlockReason":     ciBlockReason,
		"Compare":           cmp,
		"Stack":             stack,
		"StackBranches":     stackBranches,
		"HeadStatuses":      sortPRCheckStatuses(headStatuses),
		"CheckRows":         checkRows,
		"CheckSummary":      summarizePRChecksForGate(checkRows, ciGate.Required),
		"OpenCount":         openCnt,
		"PinnedSnapshot":    pinnedSnap,
		"PinnedScopeAll":    pinnedScopeAll,
		"PinnedCommit":      pinnedCommit,
		"ActiveDiffSnap":    activeDiffSnap,
		"PermalinkPath":     permalinkPath,
		"CurrentPath":       r.URL.RequestURI(),
		"Flash":             r.URL.Query().Get("msg"),
		"Error":             r.URL.Query().Get("err"),
		"Linear":            s.linearConfigForRepo(r.Context(), rp.ID),
		"ActiveTab":         "pulls",
	}
	if rp.Visibility == "public" && !s.cfg.PrivateAlpha {
		base := s.baseURL(r)
		prURL := fmt.Sprintf("%s/%s/%s/pull/%d", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
		prDesc := fmt.Sprintf("%s · %s → %s", strings.ToUpper(pr.State), pr.HeadBranch, pr.BaseBranch)
		if cmp != nil && cmp.TotalChanged > 0 {
			prDesc += fmt.Sprintf(" · %d changed file(s)", cmp.TotalChanged)
		}
		data["OGTitle"] = fmt.Sprintf("#%d %s · %s/%s", pr.Number, pr.Title, rp.OwnerHandle, rp.Name)
		data["OGDescription"] = truncateUTF8(prDesc, 200)
		data["OGImage"] = fmt.Sprintf("%s/og/r/%s/%s/pull/%d.png", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
		data["OEmbedURL"] = s.oembedDiscoveryURL(base, prURL)
	}
	s.render(w, r, "pull_detail.html", data)
}

// handleRepoPullFilePage renders a dedicated, linkable full-screen page for one
// file in a PR (full-context unified diff for text files, or full semantic diff
// for CSV/tables/images/etc.) with multi-line/row selection, inline comments,
// commit-pinned permalinks, and direct navigation back to the PR.
func (s *Server) handleRepoPullFilePage(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	filePath := strings.TrimPrefix(strings.TrimSpace(r.PathValue("path")), "/")
	if filePath == "" || len(filePath) > 512 {
		http.NotFound(w, r)
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		http.Error(w, "could not open repo storage", http.StatusInternalServerError)
		return
	}
	if isRepoEncrypted(r.Context(), st) {
		http.Error(w, "encrypted repo", http.StatusBadRequest)
		return
	}

	baseOverride, headOverride := "", ""
	if pr.State != "open" {
		baseOverride = pr.BaseSnapshot
		headOverride = pr.HeadSnapshot
	}
	baseSnap := baseOverride
	if baseSnap == "" {
		baseSnap, err = resolveRefOrHash(r.Context(), st, pr.BaseBranch)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	headSnap := headOverride
	if headSnap == "" {
		headSnap, err = resolveRefOrHash(r.Context(), st, pr.HeadBranch)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}

	pinnedSnap := strings.TrimSpace(r.PathValue("snapshot"))
	scopeAll := r.URL.Query().Get("scope") == "all"
	fromSnap := baseSnap
	if lca, lerr := manifest.FindLCA(r.Context(), st, baseSnap, headSnap); lerr == nil && lca != "" {
		fromSnap = lca
	}
	toSnap := headSnap
	if pinnedSnap != "" {
		if _, rerr := manifest.ReadSnapshot(r.Context(), st, pinnedSnap); rerr != nil {
			http.NotFound(w, r)
			return
		}
		if pinnedSnap != headSnap && pinnedSnap != pr.HeadSnapshot && pinnedSnap != pr.MergedSnapshot {
			if isAnc, aerr := manifest.IsAncestor(r.Context(), st, pinnedSnap, headSnap); aerr != nil || !isAnc {
				http.NotFound(w, r)
				return
			}
		}
		toSnap = pinnedSnap
		if !scopeAll {
			if pObj, perr := manifest.ReadSnapshot(r.Context(), st, pinnedSnap); perr == nil {
				if len(pObj.Parents) > 0 {
					fromSnap = pObj.Parents[0]
				} else {
					fromSnap = ""
				}
			}
		}
	}

	lookupEntry := func(snapHash string) *manifest.Entry {
		if snapHash == "" {
			return nil
		}
		sObj, serr := manifest.ReadSnapshot(r.Context(), st, snapHash)
		if serr != nil {
			return nil
		}
		m, lerr := manifest.Load(r.Context(), st, sObj.Manifest)
		if lerr != nil {
			return nil
		}
		entries, werr := manifest.WalkPrefix(r.Context(), st, m, filePath)
		if werr != nil {
			return nil
		}
		for _, e := range entries {
			if e.Path == filePath {
				ec := e
				return &ec
			}
		}
		return nil
	}
	oldEntry := lookupEntry(fromSnap)
	newEntry := lookupEntry(toSnap)
	if oldEntry == nil && newEntry == nil {
		http.NotFound(w, r)
		return
	}

	ch := manifest.FileChange{
		Path: filePath,
		Kind: manifest.ChangeModified,
		Old:  oldEntry,
		New:  newEntry,
	}
	if oldEntry == nil {
		ch.Kind = manifest.ChangeAdded
	} else if newEntry == nil {
		ch.Kind = manifest.ChangeDeleted
	}

	release, aerr := acquireDiffSem(r.Context())
	if aerr != nil {
		http.Error(w, "request canceled", http.StatusServiceUnavailable)
		return
	}
	defer release()

	needed := map[string]struct{}{}
	if oldEntry != nil && oldEntry.Size <= maxDiffFileBytes && len(oldEntry.Chunks) <= maxDiffChunks {
		for _, h := range oldEntry.Chunks {
			needed[h] = struct{}{}
		}
	}
	if newEntry != nil && newEntry.Size <= maxDiffFileBytes && len(newEntry.Chunks) <= maxDiffChunks {
		for _, h := range newEntry.Chunks {
			needed[h] = struct{}{}
		}
	}
	var locs map[string]chunk.Location
	if len(needed) > 0 {
		locs, _ = locateChunks(r.Context(), st, needed)
	}

	workDir, err := os.MkdirTemp("", "furl-hub-full-*")
	if err != nil {
		http.Error(w, "temp dir error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	// Build full-context diff for text files, or full semantic diff + full-context
	// raw diff toggle for text-backed structured adapters.
	prefetched := prefetchDiffChunks(r.Context(), st, locs)
	budget := newDiffByteBudget(maxDiffTotalBytes)
	wf := buildWebFileDiff(r.Context(), st, rp, fromSnap, toSnap, ch, locs, prefetched, workDir, budget)
	if wf.Adapter == "text" || len(wf.RawTextHunks) > 0 {
		oldP := ""
		if oldEntry != nil {
			oldP = filepath.Join(workDir, "old"+filepath.Ext(filePath))
		}
		newP := ""
		if newEntry != nil {
			newP = filepath.Join(workDir, "new"+filepath.Ext(filePath))
		}
		if fullFD, ferr := diff.TextAdapterWithContext(r.Context(), oldP, newP, filePath, filepath.Join(workDir, "scratch"), -1); ferr == nil && fullFD != nil && len(fullFD.Sections) > 0 {
			fullHunks := buildWebTextHunks(wf.Slug, "", fullFD.Sections[0].Hunks)
			if wf.Adapter == "text" {
				wf.Sections = []WebDiffSection{{
					Kind:      diff.KindText,
					Hunks:     fullFD.Sections[0].Hunks,
					TextHunks: fullHunks,
				}}
			} else {
				wf.RawTextHunks = fullHunks
			}
		}
	}

	comments, _ := s.db.ListPRComments(r.Context(), pr.ID)
	filesSlice := []WebDiffFile{wf}
	attachInlineComments(filesSlice, comments)
	wf = filesSlice[0]

	prBase := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	prBackURL := prBase
	if pinnedSnap != "" {
		prBackURL = prBase + "/commits/" + url.PathEscape(pinnedSnap)
		if scopeAll {
			prBackURL += "?scope=all"
		}
	}
	permalinkPath := fmt.Sprintf("%s/commits/%s/file/%s", prBase, url.PathEscape(toSnap), escapePathSegments(filePath))
	if scopeAll || pinnedSnap == "" {
		permalinkPath += "?scope=all"
	}

	openCnt, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	s.render(w, r, "pull_file.html", map[string]any{
		"Title":          fmt.Sprintf("%s · #%d %s · %s/%s · furl hub", filePath, pr.Number, pr.Title, rp.OwnerHandle, rp.Name),
		"Repo":           rp,
		"Role":           role,
		"IsAdmin":        role == "admin",
		"Starred":        starred,
		"OpenCount":      openCnt,
		"ActiveTab":      "pulls",
		"PR":             pr,
		"File":           wf,
		"ActiveDiffSnap": toSnap,
		"PinnedSnapshot": pinnedSnap,
		"PinnedScopeAll": scopeAll,
		"PRBackURL":      prBackURL,
		"PermalinkPath":  permalinkPath,
		"CurrentPath":    r.URL.RequestURI(),
		"Flash":          r.URL.Query().Get("msg"),
		"Error":          r.URL.Query().Get("err"),
		"Linear":         s.linearConfigForRepo(r.Context(), rp.ID),
	})
}

func (s *Server) handleRepoPullEdit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	if u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !roleAtLeast(role, "write") && (pr.AuthorID == "" || pr.AuthorID != u.ID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPRFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "request body too large or invalid form", http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	body := strings.TrimSpace(r.FormValue("body"))
	prURL := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	if title == "" {
		http.Redirect(w, r, prURL+"?err=Pull+request+title+cannot+be+empty", http.StatusSeeOther)
		return
	}
	prevMentions := map[string]struct{}{}
	for _, h := range extractMentions(pr.Body) {
		prevMentions[h] = struct{}{}
	}
	if err := s.db.UpdatePullRequest(r.Context(), pr.ID, title, body); err != nil {
		http.Redirect(w, r, prURL+"?err=Could+not+update+pull+request", http.StatusSeeOther)
		return
	}
	pr.Title = title
	pr.Body = body
	// Only notify handles newly added in this edit so typo fixes never re-email.
	s.notifyPRParticipants(r.Context(), s.baseURL(r), rp, pr, u, body, "mentioned you in an updated pull request", "", false, prevMentions)
	s.emitPRLinearSync(rp, pr, "edited")
	http.Redirect(w, r, prURL+"?msg=Pull+request+updated", http.StatusSeeOther)
}

func (s *Server) handleRepoPullComment(w http.ResponseWriter, r *http.Request) {
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	if !s.verifySameOrigin(r) {
		if wantsJSON {
			writeJSONError(w, http.StatusForbidden, "invalid origin")
			return
		}
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if userFromContext(r.Context()) == nil {
		if wantsJSON {
			writeJSONError(w, http.StatusUnauthorized, "please sign in to comment")
			return
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	rp, u, _, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPRFormBytes)
	if err := r.ParseForm(); err != nil {
		if wantsJSON {
			writeJSONError(w, http.StatusBadRequest, "comment body too large or invalid form")
			return
		}
		http.Error(w, "comment body too large or invalid form", http.StatusBadRequest)
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	prURL := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	if body == "" {
		if wantsJSON {
			writeJSONError(w, http.StatusBadRequest, "comment cannot be empty")
			return
		}
		http.Redirect(w, r, prURL+"?err=Comment+cannot+be+empty", http.StatusSeeOther)
		return
	}

	cParams := db.PRComment{
		PRID:     pr.ID,
		AuthorID: u.ID,
		Body:     body,
	}
	const maxAnchorLine = 1_000_000
	filePath := truncateUTF8(strings.TrimSpace(r.FormValue("file_path")), 512)
	if filePath != "" {
		cParams.FilePath = filePath
		kind := strings.TrimSpace(r.FormValue("anchor_kind"))
		if kind != "row" && kind != "file" {
			kind = "line"
		}
		cParams.AnchorKind = kind
		if kind == "line" {
			cParams.Side = normalizeLineSide(r.FormValue("side"))
		}
		if kind != "file" {
			if ls, err := strconv.Atoi(strings.TrimSpace(r.FormValue("line_start"))); err == nil && ls > 0 && ls <= maxAnchorLine {
				cParams.LineStart = ls
			}
			if cParams.LineStart > 0 {
				if le, err := strconv.Atoi(strings.TrimSpace(r.FormValue("line_end"))); err == nil && le >= cParams.LineStart && le <= maxAnchorLine {
					cParams.LineEnd = le
				} else {
					cParams.LineEnd = cParams.LineStart
				}
			}
		}
		cParams.Quote = truncateUTF8(strings.Trim(r.FormValue("quote"), "\r\n"), 2000)

		snapHash := strings.TrimSpace(r.FormValue("snapshot_hash"))
		if st, serr := s.repoStoreFor(r.Context(), rp); serr == nil {
			headSnap := pr.HeadSnapshot
			if pr.State == "open" {
				if rf, _, rerr := manifest.ReadRef(r.Context(), st, pr.HeadBranch); rerr == nil {
					headSnap = rf.Snapshot
				}
			}
			if snapHash != "" {
				if _, rerr := manifest.ReadSnapshot(r.Context(), st, snapHash); rerr == nil {
					if snapHash == headSnap || snapHash == pr.HeadSnapshot || snapHash == pr.MergedSnapshot {
						cParams.SnapshotHash = snapHash
					} else if headSnap != "" {
						if isAnc, aerr := manifest.IsAncestor(r.Context(), st, snapHash, headSnap); aerr == nil && isAnc {
							cParams.SnapshotHash = snapHash
						}
					}
				}
			}
			if cParams.SnapshotHash == "" {
				cParams.SnapshotHash = headSnap
			}
		}
	}

	comment, err := s.db.CreatePRCommentAnchored(r.Context(), cParams)
	if err != nil {
		if wantsJSON {
			writeJSONError(w, http.StatusInternalServerError, "could not save comment")
			return
		}
		http.Redirect(w, r, prURL+"?err=Could+not+save+comment", http.StatusSeeOther)
		return
	}
	anchor := "#comment-" + comment.ID
	if comment.IsInline() {
		anchor = "#" + commentAnchorFragment(*comment)
	}
	s.notifyPRParticipants(r.Context(), s.baseURL(r), rp, pr, u, body, "commented", anchor, true, nil)
	s.emitWebhook(rp, "pull_request_comment", "created", commentWebhookFields(pr, comment, u.Handle))

	if wantsJSON {
		writeJSON(w, http.StatusCreated, map[string]any{
			"id":               comment.ID,
			"author_handle":    u.Handle,
			"anchor_label":     comment.AnchorLabel(),
			"body":             comment.Body,
			"body_html":        string(renderMarkdownHTML(comment.Body)),
			"can_edit":         true,
			"file_path":        comment.FilePath,
			"quote":            comment.Quote,
			"quote_html":       string(renderDiffQuote(*comment, nil)),
			"anchor_fragment":  commentAnchorFragment(*comment),
			"conversation_url": prURL + "#comment-" + comment.ID,
		})
		return
	}

	redirectBase := prURL
	retRaw := strings.TrimSpace(r.FormValue("return_to"))
	if hashIdx := strings.IndexByte(retRaw, '#'); hashIdx >= 0 {
		retRaw = retRaw[:hashIdx]
	}
	if ret := safeNextPath(retRaw); ret == prURL || strings.HasPrefix(ret, prURL+"/") || strings.HasPrefix(ret, prURL+"?") {
		redirectBase = ret
	}
	http.Redirect(w, r, redirectBase+anchor, http.StatusSeeOther)
}

func (s *Server) handleRepoPullCommentEdit(w http.ResponseWriter, r *http.Request) {
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	if !s.verifySameOrigin(r) {
		if wantsJSON {
			writeJSONError(w, http.StatusForbidden, "invalid origin")
			return
		}
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if userFromContext(r.Context()) == nil {
		if wantsJSON {
			writeJSONError(w, http.StatusUnauthorized, "please sign in to edit comments")
			return
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	commentID := r.PathValue("commentID")
	comment, err := s.db.GetPRCommentByID(r.Context(), pr.ID, commentID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if role != "admin" && (comment.AuthorID == "" || comment.AuthorID != u.ID) {
		if wantsJSON {
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPRFormBytes)
	if err := r.ParseForm(); err != nil {
		if wantsJSON {
			writeJSONError(w, http.StatusBadRequest, "comment body too large or invalid form")
			return
		}
		http.Error(w, "comment body too large or invalid form", http.StatusBadRequest)
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	prURL := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	if body == "" {
		if wantsJSON {
			writeJSONError(w, http.StatusBadRequest, "comment cannot be empty")
			return
		}
		http.Redirect(w, r, prURL+"?err=Comment+cannot+be+empty#comment-"+comment.ID, http.StatusSeeOther)
		return
	}
	prevMentions := map[string]struct{}{}
	for _, h := range extractMentions(comment.Body) {
		prevMentions[h] = struct{}{}
	}
	if err := s.db.UpdatePRComment(r.Context(), pr.ID, comment.ID, body); err != nil {
		if wantsJSON {
			writeJSONError(w, http.StatusInternalServerError, "could not update comment")
			return
		}
		http.Redirect(w, r, prURL+"?err=Could+not+update+comment#comment-"+comment.ID, http.StatusSeeOther)
		return
	}
	s.notifyPRParticipants(r.Context(), s.baseURL(r), rp, pr, u, body, "mentioned you in an edited comment", "#comment-"+comment.ID, false, prevMentions)
	if wantsJSON {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":        comment.ID,
			"body":      body,
			"body_html": string(renderMarkdownHTML(body)),
		})
		return
	}
	http.Redirect(w, r, prURL+"#comment-"+comment.ID, http.StatusSeeOther)
}

func (s *Server) handleRepoPullCommentDelete(w http.ResponseWriter, r *http.Request) {
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	if !s.verifySameOrigin(r) {
		if wantsJSON {
			writeJSONError(w, http.StatusForbidden, "invalid origin")
			return
		}
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if userFromContext(r.Context()) == nil {
		if wantsJSON {
			writeJSONError(w, http.StatusUnauthorized, "please sign in to delete comments")
			return
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	commentID := r.PathValue("commentID")
	comment, err := s.db.GetPRCommentByID(r.Context(), pr.ID, commentID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if role != "admin" && (comment.AuthorID == "" || comment.AuthorID != u.ID) {
		if wantsJSON {
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	prURL := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	if err := s.db.DeletePRComment(r.Context(), pr.ID, comment.ID); err != nil {
		if wantsJSON {
			writeJSONError(w, http.StatusInternalServerError, "could not delete comment")
			return
		}
		http.Redirect(w, r, prURL+"?err=Could+not+delete+comment#conversation", http.StatusSeeOther)
		return
	}
	if wantsJSON {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      comment.ID,
			"deleted": true,
		})
		return
	}
	http.Redirect(w, r, prURL+"?msg=Comment+deleted#conversation", http.StatusSeeOther)
}

func (s *Server) handleMarkdownPreview(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if userFromContext(r.Context()) == nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPRFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "request body too large or invalid form", http.StatusBadRequest)
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if body == "" {
		_, _ = io.WriteString(w, `<p class="muted" style="font-style:italic;margin:0;">Nothing to preview.</p>`)
		return
	}
	_, _ = io.WriteString(w, string(renderMarkdownHTML(body)))
}

func (s *Server) handleRepoPullMerge(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, u, _, ok := s.lookupRepoWeb(w, r, "write")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	prURL := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	if pr.State != "open" {
		http.Redirect(w, r, prURL+"?err=Pull+request+is+not+open", http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	deleteHead := r.FormValue("delete_branch") == "on"

	if _, _, _, err := s.executePRMerge(r.Context(), rp, pr, u, deleteHead); err != nil {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, prURL+"?msg=Merged+into+"+url.QueryEscape(pr.BaseBranch), http.StatusSeeOther)
}

func (s *Server) handleRepoPullClose(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "write")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.db.SetPullRequestState(r.Context(), pr.ID, "open", "closed"); err == nil {
		pr.State = "closed"
		fields := pullRequestWebhookFields(pr)
		s.emitWebhook(rp, "pull_request", "closed", fields)
		s.emitPRLinearSync(rp, pr, "closed")
	}
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number), http.StatusSeeOther)
}

func (s *Server) handleRepoPullReopen(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "write")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.db.SetPullRequestState(r.Context(), pr.ID, "closed", "open"); err == nil {
		pr.State = "open"
		fields := pullRequestWebhookFields(pr)
		s.emitWebhook(rp, "pull_request", "reopened", fields)
		s.emitPRLinearSync(rp, pr, "reopened")
	}
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number), http.StatusSeeOther)
}

func (s *Server) handleRepoCompare(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	spec := strings.Trim(r.PathValue("spec"), "/")
	baseRef, headRef, hasDots := strings.Cut(spec, "...")
	if !hasDots {
		baseRef, headRef, hasDots = strings.Cut(spec, "..")
	}
	if !hasDots || baseRef == "" || headRef == "" {
		http.Error(w, "invalid compare spec; expected /compare/<base>...<head>", http.StatusBadRequest)
		return
	}
	var cmp *CompareResult
	if st, err := s.repoStoreFor(r.Context(), rp); err == nil {
		cmp, _ = s.computeCompareCached(r.Context(), st, rp, baseRef, headRef, "", "")
	}
	openCnt, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	s.render(w, r, "compare.html", map[string]any{
		"Title":     fmt.Sprintf("Compare %s...%s · %s/%s · furl hub", baseRef, headRef, rp.OwnerHandle, rp.Name),
		"Repo":      rp,
		"Role":      role,
		"IsAdmin":   role == "admin",
		"CanWrite":  roleAtLeast(role, "write"),
		"Starred":   starred,
		"Compare":   cmp,
		"OpenCount": openCnt,
		"ActiveTab": "pulls",
	})
}

// --- Pull Request JSON API (for future `furl pr` CLI & automation) ---

func (s *Server) handleAPICreatePull(w http.ResponseWriter, r *http.Request) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	var body struct {
		Title      string `json:"title"`
		Body       string `json:"body"`
		HeadBranch string `json:"head_branch"`
		BaseBranch string `json:"base_branch"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.BaseBranch == "" {
		body.BaseBranch = rp.DefaultBranch
	}
	if err := store.ValidateRefName(body.BaseBranch); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid base_branch")
		return
	}
	if err := store.ValidateRefName(body.HeadBranch); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid head_branch")
		return
	}
	if body.BaseBranch == body.HeadBranch || strings.TrimSpace(body.Title) == "" {
		writeJSONError(w, http.StatusBadRequest, "title and distinct head_branch/base_branch are required")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	baseRef, _, err := manifest.ReadRef(r.Context(), st, body.BaseBranch)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("base branch %q not found", body.BaseBranch))
		return
	}
	headRef, _, err := manifest.ReadRef(r.Context(), st, body.HeadBranch)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("head branch %q not found", body.HeadBranch))
		return
	}
	pr, err := s.db.CreatePullRequest(r.Context(), db.PullRequest{
		RepoID:       rp.ID,
		Title:        body.Title,
		Body:         body.Body,
		AuthorID:     u.ID,
		HeadBranch:   body.HeadBranch,
		BaseBranch:   body.BaseBranch,
		HeadSnapshot: headRef.Snapshot,
		BaseSnapshot: baseRef.Snapshot,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not create pull request")
		return
	}
	s.notifyPRParticipants(r.Context(), s.baseURL(r), rp, pr, u, body.Body, "opened a pull request", "", false, nil)
	openedFields := pullRequestWebhookFields(pr)
	openedFields["sender"] = u.Handle
	s.emitWebhook(rp, "pull_request", "opened", openedFields)
	s.emitPRLinearSync(rp, pr, "opened")
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":          pr.ID,
		"number":      pr.Number,
		"title":       pr.Title,
		"state":       pr.State,
		"head_branch": pr.HeadBranch,
		"base_branch": pr.BaseBranch,
		"url":         fmt.Sprintf("%s/%s/%s/pull/%d", s.baseURL(r), rp.OwnerHandle, rp.Name, pr.Number),
	})
}

func (s *Server) handleAPIListPulls(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	state := r.URL.Query().Get("state")
	if state == "" {
		state = "open"
	}
	prs, err := s.db.ListPullRequests(r.Context(), rp.ID, state)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list pull requests")
		return
	}
	if prs == nil {
		prs = []db.PullRequest{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"pulls": prs})
}

func (s *Server) handleAPIGetPull(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "pull request not found")
		} else {
			writeJSONError(w, http.StatusInternalServerError, "could not load pull request")
		}
		return
	}
	comments, err := s.db.ListPRComments(r.Context(), pr.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list pull request comments")
		return
	}
	if comments == nil {
		comments = []db.PRComment{}
	}
	mergeStatus := ""
	if st, serr := s.repoStoreFor(r.Context(), rp); serr == nil {
		baseOverride, headOverride := "", ""
		if pr.State != "open" {
			baseOverride = pr.BaseSnapshot
			headOverride = pr.HeadSnapshot
		}
		if cmp, cerr := s.computeCompareCached(r.Context(), st, rp, pr.BaseBranch, pr.HeadBranch, baseOverride, headOverride); cerr == nil && cmp != nil {
			mergeStatus = cmp.MergeStatus
		}
	}
	url := fmt.Sprintf("%s/%s/%s/pull/%d", s.baseURL(r), rp.OwnerHandle, rp.Name, pr.Number)
	writeJSON(w, http.StatusOK, struct {
		*db.PullRequest
		Comments    []db.PRComment `json:"comments"`
		MergeStatus string         `json:"merge_status,omitempty"`
		URL         string         `json:"url"`
	}{
		PullRequest: pr,
		Comments:    comments,
		MergeStatus: mergeStatus,
		URL:         url,
	})
}

func (s *Server) handleAPIAddPullComment(w http.ResponseWriter, r *http.Request) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if allowed, _, reason := tokenAllowsRepoAction(apiTokenFromContext(r.Context()), rp, "write"); !allowed {
		writeJSONError(w, http.StatusForbidden, reason)
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	body.Body = strings.TrimSpace(body.Body)
	if body.Body == "" {
		writeJSONError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	comment, err := s.db.CreatePRComment(r.Context(), pr.ID, u.ID, body.Body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "could not add comment")
		return
	}
	anchor := "#comment-" + comment.ID
	s.notifyPRParticipants(r.Context(), s.baseURL(r), rp, pr, u, body.Body, "commented", anchor, true, nil)
	s.emitWebhook(rp, "pull_request_comment", "created", commentWebhookFields(pr, comment, u.Handle))
	writeJSON(w, http.StatusCreated, comment)
}

func (s *Server) handleAPIMergePull(w http.ResponseWriter, r *http.Request) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	if pr.State != "open" {
		writeJSONError(w, http.StatusConflict, "pull request is not open")
		return
	}
	var body struct {
		DeleteBranch bool `json:"delete_branch"`
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
	}
	headSnap, baseSnap, mergedSnap, err := s.executePRMerge(r.Context(), rp, pr, u, body.DeleteBranch)
	if err != nil {
		var conflict *mergeConflictError
		var ciGate *ciGateError
		switch {
		case errors.As(err, &ciGate):
			writeJSONError(w, http.StatusConflict, err.Error())
		case errors.As(err, &conflict):
			writeJSONError(w, http.StatusConflict, err.Error())
		case strings.Contains(err.Error(), "read-only"):
			writeJSONError(w, http.StatusForbidden, err.Error())
		default:
			writeJSONError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"number":          pr.Number,
		"state":           "merged",
		"head_branch":     pr.HeadBranch,
		"base_branch":     pr.BaseBranch,
		"head_snapshot":   headSnap,
		"base_snapshot":   baseSnap,
		"merged_snapshot": mergedSnap,
		"delete_branch":   body.DeleteBranch,
		"url":             fmt.Sprintf("%s/%s/%s/pull/%d", s.baseURL(r), rp.OwnerHandle, rp.Name, pr.Number),
	})
}

func (s *Server) handleAPIClosePull(w http.ResponseWriter, r *http.Request) {
	s.handleAPIPullStateChange(w, r, "open", "closed", "closed")
}

func (s *Server) handleAPIReopenPull(w http.ResponseWriter, r *http.Request) {
	s.handleAPIPullStateChange(w, r, "closed", "open", "reopened")
}

func (s *Server) handleAPIPullStateChange(w http.ResponseWriter, r *http.Request, expectedState, newState, event string) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "pull request not found")
		} else {
			writeJSONError(w, http.StatusInternalServerError, "could not load pull request")
		}
		return
	}
	if pr.State != expectedState {
		writeJSONError(w, http.StatusConflict, "pull request is not "+expectedState)
		return
	}
	if err := s.db.SetPullRequestState(r.Context(), pr.ID, expectedState, newState); err != nil {
		if errors.Is(err, db.ErrConflict) {
			writeJSONError(w, http.StatusConflict, "pull request is not "+expectedState)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not update pull request")
		return
	}
	pr.State = newState
	fields := pullRequestWebhookFields(pr)
	if u != nil {
		fields["sender"] = u.Handle
	}
	s.emitWebhook(rp, "pull_request", event, fields)
	s.emitPRLinearSync(rp, pr, event)
	writeJSON(w, http.StatusOK, map[string]any{
		"number": pr.Number,
		"state":  pr.State,
		"url":    fmt.Sprintf("%s/%s/%s/pull/%d", s.baseURL(r), rp.OwnerHandle, rp.Name, pr.Number),
	})
}
