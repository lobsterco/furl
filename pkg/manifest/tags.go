package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

const (
	// TagPackVersion is the current packed tag ref format version.
	TagPackVersion = 1
	// TagPackKey stores every tag ref in one zstd-compressed JSON object.
	TagPackKey = "refs/tags.pack"

	legacyTagPrefix   = "refs/tags/"
	maxTagPackRetries = 256
)

// tagPackWire is the compact on-object encoding of all tags. UpdatedAt is a
// pointer so an absent value means the zero time while an explicit 0 preserves
// time.Unix(0, 0).
type tagPackWire struct {
	Version int                `json:"version"`
	Tags    map[string]tagWire `json:"tags"`
}

type tagWire struct {
	Snapshot  string `json:"s"`
	Manifest  string `json:"m,omitempty"`
	UpdatedAt *int64 `json:"t,omitempty"`
	UpdatedBy string `json:"u,omitempty"`
}

// tagState is the effective tag map plus the storage version needed for CAS.
// When the packed object does not exist yet, tags may have come from legacy
// loose refs/tags/<name> objects. Those are read once and merged into the
// pack; they are intentionally not deleted because removing N loose objects
// would add N object-store round trips to a one-GET/one-PUT migration.
type tagState struct {
	tags        map[string]Ref
	etag        string
	packed      bool
	legacyETags map[string]string
}

func encodeTagPack(tags map[string]Ref) ([]byte, error) {
	doc := tagPackWire{Version: TagPackVersion, Tags: make(map[string]tagWire, len(tags))}
	for name, ref := range tags {
		if err := store.ValidateRefName(name); err != nil {
			return nil, fmt.Errorf("manifest: invalid tag name %q: %w", name, err)
		}
		w := tagWire{Snapshot: ref.Snapshot, Manifest: ref.Manifest, UpdatedBy: ref.UpdatedBy}
		if !ref.UpdatedAt.IsZero() {
			ns := ref.UpdatedAt.UnixNano()
			w.UpdatedAt = &ns
		}
		doc.Tags[name] = w
	}
	plain, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return compress(plain)
}

func decodeTagPack(data []byte) (map[string]Ref, error) {
	plain, err := decompress(data)
	if err != nil {
		return nil, fmt.Errorf("manifest: decompress tags pack: %w", err)
	}
	var doc tagPackWire
	if err := json.Unmarshal(plain, &doc); err != nil {
		return nil, fmt.Errorf("manifest: decode tags pack: %w", err)
	}
	if doc.Version != TagPackVersion {
		return nil, fmt.Errorf("manifest: tags pack unsupported version %d", doc.Version)
	}
	tags := make(map[string]Ref, len(doc.Tags))
	for name, w := range doc.Tags {
		if err := store.ValidateRefName(name); err != nil {
			return nil, fmt.Errorf("manifest: invalid tag %q in tags pack: %w", name, err)
		}
		ref := Ref{Snapshot: w.Snapshot, Manifest: w.Manifest, UpdatedBy: w.UpdatedBy}
		if w.UpdatedAt != nil {
			ref.UpdatedAt = time.Unix(0, *w.UpdatedAt).UTC()
		}
		tags[name] = ref
	}
	return tags, nil
}

// readTagState returns the effective tags map. The packed object is
// authoritative when present (one Get). Older repositories that only have
// loose refs/tags/<name> objects fall back to listing and reading them.
func readTagState(ctx context.Context, st store.Store) (*tagState, error) {
	rc, etag, err := st.Get(ctx, TagPackKey)
	if err == nil {
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			return nil, readErr
		}
		tags, decErr := decodeTagPack(data)
		if decErr != nil {
			return nil, decErr
		}
		return &tagState{tags: tags, etag: etag, packed: true}, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	infos, err := st.List(ctx, legacyTagPrefix)
	if err != nil {
		return nil, err
	}
	if pf := store.AsGetPrefetcher(st); pf != nil && len(infos) > 1 {
		keys := make([]string, len(infos))
		for i, info := range infos {
			keys[i] = info.Key
		}
		_ = pf.PrefetchGetURLs(ctx, keys)
	}
	state := &tagState{
		tags:        make(map[string]Ref, len(infos)),
		legacyETags: make(map[string]string, len(infos)),
	}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(128)
	for _, info := range infos {
		info := info
		name := info.Key[len(legacyTagPrefix):]
		if err := store.ValidateRefName(name); err != nil {
			return nil, fmt.Errorf("manifest: invalid legacy tag key %q: %w", info.Key, err)
		}
		g.Go(func() error {
			rc, tagETag, err := st.Get(gctx, info.Key)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				return err
			}
			var r Ref
			decErr := json.NewDecoder(rc).Decode(&r)
			_ = rc.Close()
			if decErr != nil {
				return fmt.Errorf("manifest: decode tag %s: %w", name, decErr)
			}
			mu.Lock()
			state.tags[name] = r
			state.legacyETags[name] = tagETag
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return state, nil
}

func (s *tagState) write(ctx context.Context, st store.Store) (string, error) {
	wire, err := encodeTagPack(s.tags)
	if err != nil {
		return "", err
	}
	if s.packed {
		return st.CompareAndSwap(ctx, TagPackKey, s.etag, bytes.NewReader(wire))
	}
	return st.PutIfAbsent(ctx, TagPackKey, bytes.NewReader(wire))
}

// mutateTagPack loads the effective tag map, applies fn, and CAS-writes the
// packed object, retrying when another writer races the pack ETag.
func mutateTagPack(ctx context.Context, st store.Store, fn func(*tagState) (bool, error)) (string, error) {
	for attempt := 0; attempt < maxTagPackRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		state, err := readTagState(ctx, st)
		if err != nil {
			return "", err
		}
		changed, err := fn(state)
		if err != nil {
			return "", err
		}
		if !changed {
			return state.etag, nil
		}
		newETag, err := state.write(ctx, st)
		if err == nil {
			return newETag, nil
		}
		if errors.Is(err, store.ErrPreconditionFailed) || errors.Is(err, store.ErrAlreadyExists) {
			runtime.Gosched()
			continue
		}
		return "", err
	}
	return "", fmt.Errorf("manifest: tags kept changing; retry")
}

// ReadTag loads a tag ref and its storage ETag. With packed tags the ETag is
// the whole pack object's ETag; with legacy loose tags it is the tag object's.
func ReadTag(ctx context.Context, st store.Store, tag string) (*Ref, string, error) {
	if err := store.ValidateRefName(tag); err != nil {
		return nil, "", err
	}
	state, err := readTagState(ctx, st)
	if err != nil {
		return nil, "", err
	}
	ref, ok := state.tags[tag]
	if !ok {
		return nil, "", store.ErrNotFound
	}
	etag := state.etag
	if !state.packed {
		etag = state.legacyETags[tag]
	}
	return &ref, etag, nil
}

// WriteTag atomically updates a tag ref. An empty expectedETag creates the tag
// only if absent. With packed tags, expectedETag must match the pack ETag
// returned by ReadTag; if it does the named tag is upserted (an absent tag is
// created rather than rejected). Callers rewriting one tag after another tag
// changes should use PutTag/DeleteTag, which retry CAS conflicts internally.
func WriteTag(ctx context.Context, st store.Store, tag string, r Ref, expectedETag string) (string, error) {
	if err := store.ValidateRefName(tag); err != nil {
		return "", err
	}
	if expectedETag == "" {
		return mutateTagPack(ctx, st, func(state *tagState) (bool, error) {
			if _, exists := state.tags[tag]; exists {
				return false, store.ErrAlreadyExists
			}
			state.tags[tag] = r
			return true, nil
		})
	}

	state, err := readTagState(ctx, st)
	if err != nil {
		return "", err
	}
	if state.packed {
		if state.etag != expectedETag {
			return "", store.ErrPreconditionFailed
		}
	} else {
		currentETag, exists := state.legacyETags[tag]
		if !exists || currentETag != expectedETag {
			return "", store.ErrPreconditionFailed
		}
	}
	state.tags[tag] = r
	newETag, err := state.write(ctx, st)
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return "", store.ErrPreconditionFailed
		}
		return "", err
	}
	return newETag, nil
}

// PutTag creates or updates one tag. When overwrite is false an existing tag
// returns store.ErrAlreadyExists without modifying the pack.
func PutTag(ctx context.Context, st store.Store, tag string, r Ref, overwrite bool) error {
	return PutTags(ctx, st, map[string]Ref{tag: r}, overwrite)
}

// PutTags atomically creates or updates a batch of tags in one packed write.
// When overwrite is false, any existing tag aborts the whole batch with
// store.ErrAlreadyExists.
func PutTags(ctx context.Context, st store.Store, updates map[string]Ref, overwrite bool) error {
	if len(updates) == 0 {
		return nil
	}
	for name := range updates {
		if err := store.ValidateRefName(name); err != nil {
			return fmt.Errorf("manifest: invalid tag name %q: %w", name, err)
		}
	}
	_, err := mutateTagPack(ctx, st, func(state *tagState) (bool, error) {
		if !overwrite {
			for name := range updates {
				if _, exists := state.tags[name]; exists {
					return false, fmt.Errorf("%w: %q", store.ErrAlreadyExists, name)
				}
			}
		}
		changed := false
		for name, ref := range updates {
			if cur, exists := state.tags[name]; exists && refsEqual(cur, ref) {
				continue
			}
			state.tags[name] = ref
			changed = true
		}
		return changed, nil
	})
	return err
}

func refsEqual(a, b Ref) bool {
	return a.Snapshot == b.Snapshot &&
		a.Manifest == b.Manifest &&
		a.UpdatedBy == b.UpdatedBy &&
		a.UpdatedAt.Equal(b.UpdatedAt)
}

// DeleteTag removes one tag, returning store.ErrNotFound when absent.
func DeleteTag(ctx context.Context, st store.Store, tag string) error {
	if err := store.ValidateRefName(tag); err != nil {
		return err
	}
	_, err := mutateTagPack(ctx, st, func(state *tagState) (bool, error) {
		if _, exists := state.tags[tag]; !exists {
			return false, store.ErrNotFound
		}
		delete(state.tags, tag)
		return true, nil
	})
	return err
}

// ListTagNames returns the sorted names of every tag in the store.
func ListTagNames(ctx context.Context, st store.Store) ([]string, error) {
	tags, err := ListTags(ctx, st)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tags))
	for name := range tags {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// ListTags returns every tag ref in the store, reading the packed object with
// one Get when present or falling back to legacy loose refs.
func ListTags(ctx context.Context, st store.Store) (map[string]Ref, error) {
	state, err := readTagState(ctx, st)
	if err != nil {
		return nil, err
	}
	return state.tags, nil
}

// CopyMissingTags copies tags from src to dst without overwriting existing dst
// tags. One packed write is issued at most, and retried on CAS contention.
func CopyMissingTags(ctx context.Context, src, dst store.Store) error {
	if src == nil || dst == nil || src == dst {
		return nil
	}
	srcTags, err := ListTags(ctx, src)
	if err != nil {
		return err
	}
	if len(srcTags) == 0 {
		return nil
	}
	_, err = mutateTagPack(ctx, dst, func(state *tagState) (bool, error) {
		changed := false
		for name, ref := range srcTags {
			if _, exists := state.tags[name]; !exists {
				state.tags[name] = ref
				changed = true
			}
		}
		// A first write on a legacy destination also compacts its loose tags.
		if !changed && !state.packed && len(state.tags) > 0 {
			return true, nil
		}
		return changed, nil
	})
	return err
}
