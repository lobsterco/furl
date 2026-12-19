package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

// DirIndexVersion is the legacy v1 directory index sidecar format version.
// DirIndexV2Version adds optional README preview content cached inside the
// sidecar so repo root pages avoid separate locs/ + pack range round trips.
const (
	DirIndexVersion   = 1
	DirIndexV2Version = 2
)

// DirChild is one immediate child of a directory in a DirIndex.
type DirChild struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Kind  string `json:"kind"` // "dir", "file", "symlink"
	Size  int64  `json:"size,omitempty"`
	Files int    `json:"files,omitempty"`
}

// DirIndex is an immutable, content-addressed summary of a manifest's
// directory tree. It never participates in the manifest hash.
type DirIndex struct {
	Version        int                   `json:"version"`
	ManifestHash   string                `json:"manifest_hash"`
	TotalFiles     int                   `json:"total_files"`
	TotalBytes     int64                 `json:"total_bytes"`
	Views          []string              `json:"views,omitempty"`
	ReadmePath     string                `json:"readme_path,omitempty"`
	ReadmeLeafHash string                `json:"readme_leaf_hash,omitempty"`
	ReadmeEntry    *Entry                `json:"readme_entry,omitempty"`
	ReadmeContent  string                `json:"readme_content,omitempty"`
	Dirs           map[string][]DirChild `json:"dirs"`
}

// SetReadmeLeafFromPages records the Prolly leaf hash containing ReadmePath (if
// any) so repo-root README previews can read the leaf accelerator directly
// without touching manifests/ or indexes/.
func (d *DirIndex) SetReadmeLeafFromPages(pages []PageRef) {
	if d == nil || d.ReadmePath == "" || len(pages) == 0 {
		return
	}
	i := sort.Search(len(pages), func(i int) bool { return pages[i].FirstPath > d.ReadmePath }) - 1
	if i < 0 || i >= len(pages) {
		return
	}
	if d.ReadmePath >= pages[i].FirstPath && d.ReadmePath <= pages[i].LastPath {
		d.ReadmeLeafHash = pages[i].Hash
	}
}

// BuildDirIndex summarizes entries into a DirIndex keyed by manifestHash.
func BuildDirIndex(manifestHash string, entries []Entry) *DirIndex {
	idx := &DirIndex{
		Version:      DirIndexVersion,
		ManifestHash: manifestHash,
		Dirs:         map[string][]DirChild{},
	}
	type dirAgg struct {
		path  string
		size  int64
		files int
	}
	dirAggs := map[string]map[string]*dirAgg{}
	filesByDir := map[string]map[string]DirChild{}
	ensureDir := func(dir string) {
		if _, ok := dirAggs[dir]; ok {
			return
		}
		dirAggs[dir] = map[string]*dirAgg{}
		filesByDir[dir] = map[string]DirChild{}
	}
	ensureDir("")

	readmeRank := func(name string) int {
		switch strings.ToLower(name) {
		case "readme.md":
			return 0
		case "readme":
			return 1
		case "readme.txt":
			return 2
		}
		return -1
	}
	bestReadmeRank := -1
	var bestReadme Entry

	for _, e := range entries {
		idx.TotalFiles++
		idx.TotalBytes += e.Size

		if strings.HasPrefix(e.Path, ".furl/views/") && strings.HasSuffix(e.Path, ".view") {
			rest := strings.TrimPrefix(e.Path, ".furl/views/")
			if rest != "" && !strings.Contains(rest, "/") {
				idx.Views = append(idx.Views, e.Path)
			}
		}

		segs := strings.Split(e.Path, "/")
		last := len(segs) - 1
		dir := strings.Join(segs[:last], "/")
		name := segs[last]
		ensureDir(dir)
		filesByDir[dir][name] = DirChild{
			Name: name,
			Path: e.Path,
			Kind: e.NormalizedKind(),
			Size: e.Size,
		}
		for i := 0; i < last; i++ {
			ancestor := strings.Join(segs[:i], "/")
			childName := segs[i]
			childPath := strings.Join(segs[:i+1], "/")
			ensureDir(ancestor)
			agg, ok := dirAggs[ancestor][childName]
			if !ok {
				agg = &dirAgg{path: childPath}
				dirAggs[ancestor][childName] = agg
			}
			agg.size += e.Size
			agg.files++
		}

		if last == 0 && !e.IsSymlink() {
			if rank := readmeRank(name); rank >= 0 {
				if bestReadmeRank < 0 || rank < bestReadmeRank || (rank == bestReadmeRank && e.Path < bestReadme.Path) {
					bestReadmeRank = rank
					bestReadme = e
				}
			}
		}
	}
	if len(idx.Views) > 0 {
		sort.Strings(idx.Views)
		idx.Views = dedupeSorted(idx.Views)
	}
	if bestReadmeRank >= 0 {
		idx.ReadmePath = bestReadme.Path
		re := bestReadme
		idx.ReadmeEntry = &re
	}

	dirNames := make([]string, 0, len(dirAggs))
	for d := range dirAggs {
		dirNames = append(dirNames, d)
	}
	sort.Strings(dirNames)
	for _, d := range dirNames {
		var dirsOut []DirChild
		for name, agg := range dirAggs[d] {
			dirsOut = append(dirsOut, DirChild{
				Name:  name + "/",
				Path:  agg.path,
				Kind:  "dir",
				Size:  agg.size,
				Files: agg.files,
			})
		}
		var filesOut []DirChild
		for _, child := range filesByDir[d] {
			filesOut = append(filesOut, child)
		}
		sort.Slice(dirsOut, func(i, j int) bool { return dirsOut[i].Name < dirsOut[j].Name })
		sort.Slice(filesOut, func(i, j int) bool { return filesOut[i].Name < filesOut[j].Name })
		children := make([]DirChild, 0, len(dirsOut)+len(filesOut))
		children = append(children, dirsOut...)
		children = append(children, filesOut...)
		idx.Dirs[d] = children
	}
	return idx
}

func dedupeSorted(in []string) []string {
	if len(in) < 2 {
		return in
	}
	out := in[:1]
	for _, s := range in[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

// DirIndexKey returns the content-addressed v1 store key for a manifest's dir index.
func DirIndexKey(manifestHash string) string { return "dirs/" + manifestHash + ".zst" }

// DirIndexV2Key returns the namespace key for the v2 directory index sidecar.
func DirIndexV2Key(manifestHash string) string { return "dirs/v2-" + manifestHash + ".zst" }

// WriteDirIndexV2Sealed persists a v2 directory summary sidecar (optionally
// including a README preview).
func WriteDirIndexV2Sealed(ctx context.Context, st store.Store, idx *DirIndex, cipher *furlcrypto.Cipher) error {
	if idx == nil {
		return nil
	}
	v2 := *idx
	v2.Version = DirIndexV2Version
	plain, err := json.Marshal(v2)
	if err != nil {
		return err
	}
	blob, err := compress(plain)
	if err != nil {
		return err
	}
	if cipher != nil {
		blob, err = cipher.Seal(furlcrypto.DomainMeta, "dirs:v2:"+v2.ManifestHash, blob)
		if err != nil {
			return err
		}
	}
	if _, err := st.PutIfAbsent(ctx, DirIndexV2Key(v2.ManifestHash), bytes.NewReader(blob)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

// WriteDirIndex persists an unencrypted directory summary sidecar.
func WriteDirIndex(ctx context.Context, st store.Store, idx *DirIndex) error {
	return WriteDirIndexSealed(ctx, st, idx, nil)
}

// WriteDirIndexSealed persists an optionally encrypted v1 directory summary
// sidecar (README content is v2-only and stripped here).
func WriteDirIndexSealed(ctx context.Context, st store.Store, idx *DirIndex, cipher *furlcrypto.Cipher) error {
	v1 := *idx
	v1.Version = DirIndexVersion
	v1.ReadmeContent = ""
	plain, err := json.Marshal(v1)
	if err != nil {
		return err
	}
	blob, err := compress(plain)
	if err != nil {
		return err
	}
	if cipher != nil {
		blob, err = cipher.Seal(furlcrypto.DomainMeta, "dirs:"+v1.ManifestHash, blob)
		if err != nil {
			return err
		}
	}
	if _, err := st.PutIfAbsent(ctx, DirIndexKey(v1.ManifestHash), bytes.NewReader(blob)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

// ReadDirIndex loads an unencrypted directory summary sidecar.
func ReadDirIndex(ctx context.Context, st store.Store, manifestHash string) (*DirIndex, error) {
	return ReadDirIndexSealed(ctx, st, manifestHash, nil)
}

// ReadDirIndexSealed loads and validates an optionally encrypted dir sidecar,
// preferring v2 when present and falling back to legacy v1.
func ReadDirIndexSealed(ctx context.Context, st store.Store, manifestHash string, cipher *furlcrypto.Cipher) (*DirIndex, error) {
	idx, v2Err := readDirIndexAt(ctx, st, DirIndexV2Key(manifestHash), manifestHash, "dirs:v2:"+manifestHash, DirIndexV2Version, cipher)
	if v2Err == nil {
		return idx, nil
	}
	idx, v1Err := readDirIndexAt(ctx, st, DirIndexKey(manifestHash), manifestHash, "dirs:"+manifestHash, DirIndexVersion, cipher)
	if v1Err == nil {
		return idx, nil
	}
	if !errors.Is(v2Err, store.ErrNotFound) {
		return nil, v2Err
	}
	return nil, v1Err
}

func readDirIndexAt(ctx context.Context, st store.Store, key, manifestHash, aad string, wantVersion int, cipher *furlcrypto.Cipher) (*DirIndex, error) {
	rc, _, err := st.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	blob, err := readAll(rc)
	if err != nil {
		return nil, err
	}
	blob, err = cipher.Open(furlcrypto.DomainMeta, aad, blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decrypt dirs %s: %w", manifestHash, err)
	}
	plain, err := decompress(blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decompress dirs %s: %w", manifestHash, err)
	}
	var idx DirIndex
	if err := json.Unmarshal(plain, &idx); err != nil {
		return nil, fmt.Errorf("manifest: decode dirs %s: %w", manifestHash, err)
	}
	if idx.Version != wantVersion {
		return nil, fmt.Errorf("manifest: dirs %s unsupported version %d (want %d)", manifestHash, idx.Version, wantVersion)
	}
	if idx.ManifestHash != manifestHash {
		return nil, fmt.Errorf("manifest: dirs %s manifest hash mismatch %q", manifestHash, idx.ManifestHash)
	}
	if idx.Dirs == nil {
		return nil, fmt.Errorf("manifest: dirs %s missing directories", manifestHash)
	}
	if _, ok := idx.Dirs[""]; !ok {
		return nil, fmt.Errorf("manifest: dirs %s missing root directory", manifestHash)
	}
	return &idx, nil
}
