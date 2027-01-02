package repo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

const (
	eventTimeFormat = "20060102T150405.000Z"
	defaultSkewLook = 30 * time.Second
	watchMetaKey    = "watch_cursor"
)

// Event is one immutable append-only record written under events/<id>.json
// whenever a push lands on the remote. Sealed with meta_aead_key on encrypted
// repositories.
type Event struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	Type      string    `json:"type"` // "push"
	Branch    string    `json:"branch"`
	Before    string    `json:"before,omitempty"`
	After     string    `json:"after"`
	Author    string    `json:"author,omitempty"`
	Message   string    `json:"message,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// WatchCursor tracks the highest observed event ID plus recently delivered IDs
// within the clock-skew lookback window so restarted watchers neither miss
// slightly clock-skewed pushes nor emit duplicates.
type WatchCursor struct {
	Watermark string   `json:"watermark"`
	RecentIDs []string `json:"recent_ids,omitempty"`
}

// WatchOptions configures `PollEvents`.
type WatchOptions struct {
	RemoteName  string        // optional named remote ("" uses default remote)
	Since       string        // explicit starting event ID (overrides persisted cursor on first poll)
	CursorFile  string        // optional file path to persist WatchCursor (defaults to local state cache)
	SkewWindow  time.Duration // clock-skew lookback window (default 30s; negative disables lookback)
	UseLocal    bool          // poll local-store instead of remote (for local-only testing)
	Branches    []string      // optional branch glob filters (empty matches all branches)
	DeferCursor bool          // return the advanced cursor without saving it; caller saves after handling events
}

func matchEventBranch(pattern, branch string) bool {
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

func eventMatchesBranches(patterns []string, branch string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if matchEventBranch(p, branch) {
			return true
		}
	}
	return false
}

func newEventID(ts time.Time) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return ts.UTC().Format(eventTimeFormat) + "_" + hex.EncodeToString(b[:])
}

func parseEventTime(id string) (time.Time, bool) {
	if len(id) < len(eventTimeFormat) {
		return time.Time{}, false
	}
	t, err := time.Parse(eventTimeFormat, id[:len(eventTimeFormat)])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func (r *Repo) emitPushEvent(ctx context.Context, branch, before, after string) error {
	return r.emitPushEventTo(ctx, r.Remote, branch, before, after)
}

func (r *Repo) emitPushEventTo(ctx context.Context, st store.Store, branch, before, after string) error {
	if st == nil {
		return nil
	}
	now := time.Now().UTC()
	msg := ""
	auth := r.Config().AuthorDisplay()
	if commit, err := manifest.ReadCommitSealed(ctx, r.Content, after, r.Cipher); err == nil {
		msg = commit.Message
		if da := commit.DisplayAuthor(); da != "" {
			auth = da
		}
	}
	ev := Event{
		Version:   1,
		ID:        newEventID(now),
		Type:      "push",
		Branch:    branch,
		Before:    before,
		After:     after,
		Author:    auth,
		Message:   msg,
		Timestamp: now,
	}
	return r.writeEvent(ctx, st, ev)
}

func (r *Repo) writeEvent(ctx context.Context, st store.Store, ev Event) error {
	plain, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	wire := plain
	if r.Cipher != nil {
		wire, err = r.Cipher.Seal(furlcrypto.DomainMeta, "event:"+ev.ID, plain)
		if err != nil {
			return err
		}
	}
	key := "events/" + ev.ID + ".json"
	if _, err := st.PutIfAbsent(ctx, key, bytes.NewReader(wire)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

func (r *Repo) readEvent(ctx context.Context, st store.Store, key string) (*Event, error) {
	id := strings.TrimSuffix(strings.TrimPrefix(key, "events/"), ".json")
	rc, _, err := st.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	wire, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	plain, err := r.Cipher.Open(furlcrypto.DomainMeta, "event:"+id, wire)
	if err != nil {
		return nil, fmt.Errorf("events: decrypt %s: %w", key, err)
	}
	var ev Event
	if err := json.Unmarshal(plain, &ev); err != nil {
		return nil, fmt.Errorf("events: decode %s: %w", key, err)
	}
	return &ev, nil
}

func (r *Repo) watchCursorMetaKey(remoteName string) string {
	if remoteName == "" {
		return watchMetaKey
	}
	return watchMetaKey + ":" + remoteName
}

// LoadWatchCursor loads the persisted watermark from cursorFile or .furl/state/.
func (r *Repo) LoadWatchCursor(cursorFile string) (WatchCursor, error) {
	return r.loadWatchCursorFor(cursorFile, "")
}

func (r *Repo) loadWatchCursorFor(cursorFile, remoteName string) (WatchCursor, error) {
	var raw string
	if cursorFile != "" {
		b, err := os.ReadFile(cursorFile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return WatchCursor{}, nil
			}
			return WatchCursor{}, err
		}
		raw = string(b)
	} else {
		key := r.watchCursorMetaKey(remoteName)
		v, ok, err := r.DB.GetMeta(key)
		if err != nil {
			return WatchCursor{}, err
		}
		// Migrate/read legacy unscoped `watch_cursor` when reading the default remote.
		if !ok && remoteName != "" && remoteName == r.Cfg.DefaultRemote {
			v, ok, err = r.DB.GetMeta(watchMetaKey)
			if err != nil {
				return WatchCursor{}, err
			}
		}
		if !ok {
			return WatchCursor{}, nil
		}
		raw = v
	}
	var cur WatchCursor
	if err := json.Unmarshal([]byte(raw), &cur); err != nil {
		// Allow plain watermark ID in a hand-edited cursor file.
		cur.Watermark = strings.Trim(raw, " \t\r\n\v\f")
	}
	return cur, nil
}

// SaveWatchCursor persists the watermark to cursorFile or .furl/state/.
func (r *Repo) SaveWatchCursor(cursorFile string, cur WatchCursor) error {
	return r.saveWatchCursorFor(cursorFile, "", cur)
}

// SaveWatchCursorFor persists cur for remoteName (""/"remote" means the default
// remote). Use with WatchOptions.DeferCursor after event hooks succeed.
func (r *Repo) SaveWatchCursorFor(cursorFile, remoteName string, cur WatchCursor) error {
	name := strings.Trim(remoteName, " \t\r\n\v\f")
	if name == "" || name == "remote" {
		name = r.defaultRemoteName()
	}
	return r.saveWatchCursorFor(cursorFile, name, cur)
}

func (r *Repo) saveWatchCursorFor(cursorFile, remoteName string, cur WatchCursor) error {
	b, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if cursorFile != "" {
		if err := os.MkdirAll(filepath.Dir(cursorFile), 0o755); err != nil {
			return err
		}
		return os.WriteFile(cursorFile, b, 0o644)
	}
	return r.DB.PutMeta(r.watchCursorMetaKey(remoteName), string(b))
}

// PollEvents fetches unseen events from the remote (or local store) using
// cursor-based ListAfter with a clock-skew lookback window, deduplicates
// already-delivered IDs, and persists the advanced watermark.
func (r *Repo) PollEvents(ctx context.Context, opts WatchOptions) ([]Event, WatchCursor, error) {
	var (
		st        store.Store
		canonical string
		err       error
	)
	if opts.UseLocal {
		st = r.Local
	} else {
		st, canonical, err = r.openRemoteByName(ctx, opts.RemoteName)
		if err != nil {
			return nil, WatchCursor{}, err
		}
	}
	if st == nil {
		return nil, WatchCursor{}, fmt.Errorf("repo: no remote configured")
	}

	skew := opts.SkewWindow
	if skew == 0 {
		skew = defaultSkewLook
	}

	cur, err := r.loadWatchCursorFor(opts.CursorFile, canonical)
	if err != nil {
		return nil, WatchCursor{}, err
	}
	if opts.Since != "" && cur.Watermark == "" {
		cur.Watermark = opts.Since
		cur.RecentIDs = []string{opts.Since}
	}

	startAfter := ""
	if cur.Watermark != "" {
		if skew > 0 {
			if ts, ok := parseEventTime(cur.Watermark); ok {
				startAfter = "events/" + ts.Add(-skew).UTC().Format(eventTimeFormat)
			} else {
				startAfter = "events/" + cur.Watermark + ".json"
			}
		} else {
			startAfter = "events/" + cur.Watermark + ".json"
		}
	}

	objs, err := st.ListAfter(ctx, "events/", startAfter)
	if err != nil {
		return nil, cur, err
	}

	seen := make(map[string]struct{}, len(cur.RecentIDs)+1)
	for _, id := range cur.RecentIDs {
		seen[id] = struct{}{}
	}
	if cur.Watermark != "" {
		seen[cur.Watermark] = struct{}{}
	}

	var out []Event
	newWatermark := cur.Watermark
	processed := 0
	for _, obj := range objs {
		if !strings.HasSuffix(obj.Key, ".json") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(obj.Key, "events/"), ".json")
		if _, dup := seen[id]; dup {
			continue
		}
		// If we started from an explicit --since with no prior recent list,
		// skip anything lexically older than --since.
		if opts.Since != "" && len(cur.RecentIDs) <= 1 && id <= opts.Since {
			continue
		}
		ev, err := r.readEvent(ctx, st, obj.Key)
		if err != nil {
			return nil, cur, err
		}
		processed++
		seen[ev.ID] = struct{}{}
		if ev.ID > newWatermark {
			newWatermark = ev.ID
		}
		if eventMatchesBranches(opts.Branches, ev.Branch) {
			out = append(out, *ev)
		}
	}

	if len(out) > 0 || processed > 0 || (opts.Since != "" && cur.Watermark == opts.Since) {
		cur.Watermark = newWatermark
		// Keep only IDs within 2*skew of the watermark so the cursor stays tiny.
		cutoff, hasCutoff := parseEventTime(newWatermark)
		var kept []string
		for id := range seen {
			if hasCutoff && skew > 0 {
				if ts, ok := parseEventTime(id); ok && cutoff.Sub(ts) > 2*skew {
					continue
				}
			}
			kept = append(kept, id)
		}
		sort.Strings(kept)
		cur.RecentIDs = kept
		if !opts.DeferCursor {
			if err := r.saveWatchCursorFor(opts.CursorFile, canonical, cur); err != nil {
				return out, cur, err
			}
		}
	}

	return out, cur, nil
}
