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

// DirIndexVersion is the current directory index sidecar format version.
const DirIndexVersion = 1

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
	Dirs           map[string][]DirChild `json:"dirs"`
}

// SetReadmeLeafFromPages records the Prolly leaf hash containing ReadmePath (if
// any) so repo-root README previews can read locs/<ReadmeLeafHash>.zst directly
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
// Path segmentation uses substrings/views so the common case allocates no
// per-segment strings; only the final directory/child containers are built.
// Returned DirIndex keys/names may alias entries' Path strings, and duplicate
// input paths are preserved as separate file children; manifests passed by the
// commit path are unique and already sorted.
func BuildDirIndex(manifestHash string, entries []Entry) *DirIndex {
	type dirChildAgg struct {
		name  string // segment name with trailing slash
		path  string
		size  int64
		files int
	}
	type dirNode struct {
		dirs  map[string]*dirChildAgg
		files []DirChild
	}
	idx := &DirIndex{
		Version:      DirIndexVersion,
		ManifestHash: manifestHash,
		Dirs:         make(map[string][]DirChild, 16),
	}
	nodes := make(map[string]*dirNode, 16)
	ensureNode := func(dir string) *dirNode {
		n := nodes[dir]
		if n == nil {
			n = &dirNode{}
			nodes[dir] = n
		}
		return n
	}
	ensureNode("")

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

	for i := range entries {
		e := &entries[i]
		idx.TotalFiles++
		idx.TotalBytes += e.Size

		if strings.HasPrefix(e.Path, ".furl/views/") && strings.HasSuffix(e.Path, ".view") {
			rest := e.Path[len(".furl/views/"):]
			if rest != "" && !strings.Contains(rest, "/") {
				idx.Views = append(idx.Views, e.Path)
			}
		}

		last := strings.LastIndexByte(e.Path, '/')
		var dirName, fileName string
		if last < 0 {
			dirName = ""
			fileName = e.Path
		} else {
			dirName = e.Path[:last]
			fileName = e.Path[last+1:]
		}
		// Sorted manifest order means each directory's immediate files arrive
		// in name order; still sort below to keep unsorted direct callers exact.
		dn := ensureNode(dirName)
		dn.files = append(dn.files, DirChild{
			Name: fileName,
			Path: e.Path,
			Kind: e.NormalizedKind(),
			Size: e.Size,
		})

		// Walk ancestor directory segments, using path substrings as keys.
		prev := 0
		for last >= 0 {
			cut := strings.IndexByte(e.Path[prev:], '/')
			if cut < 0 {
				break
			}
			end := prev + cut
			if end > last {
				break
			}
			childName := e.Path[prev:end]
			childPath := e.Path[:end]
			ancestor := ""
			if prev > 0 {
				ancestor = e.Path[:prev-1]
			}
			an := ensureNode(ancestor)
			if an.dirs == nil {
				an.dirs = make(map[string]*dirChildAgg, 4)
			}
			agg := an.dirs[childName]
			if agg == nil {
				agg = &dirChildAgg{
					name: e.Path[prev : end+1],
					path: childPath,
				}
				an.dirs[childName] = agg
			}
			agg.size += e.Size
			agg.files++
			if end == last {
				break
			}
			prev = end + 1
		}

		if last < 0 && !e.IsSymlink() {
			if rank := readmeRank(fileName); rank >= 0 {
				if bestReadmeRank < 0 || rank < bestReadmeRank || (rank == bestReadmeRank && e.Path < bestReadme.Path) {
					bestReadmeRank = rank
					bestReadme = *e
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

	dirNames := make([]string, 0, len(nodes))
	for d := range nodes {
		dirNames = append(dirNames, d)
	}
	sort.Strings(dirNames)
	for _, d := range dirNames {
		n := nodes[d]
		var dirsOut []DirChild
		for _, agg := range n.dirs {
			dirsOut = append(dirsOut, DirChild{
				Name:  agg.name,
				Path:  agg.path,
				Kind:  "dir",
				Size:  agg.size,
				Files: agg.files,
			})
		}
		sort.Slice(dirsOut, func(i, j int) bool { return dirsOut[i].Name < dirsOut[j].Name })
		files := n.files
		sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
		children := make([]DirChild, 0, len(dirsOut)+len(files))
		children = append(children, dirsOut...)
		children = append(children, files...)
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

// DirIndexKey returns the content-addressed store key for a manifest's dir index.
func DirIndexKey(manifestHash string) string { return "dirs/" + manifestHash + ".zst" }

// WriteDirIndex persists an unencrypted directory summary sidecar.
func WriteDirIndex(ctx context.Context, st store.Store, idx *DirIndex) error {
	return WriteDirIndexSealed(ctx, st, idx, nil)
}

// WriteDirIndexSealed persists an optionally encrypted directory summary sidecar.
func WriteDirIndexSealed(ctx context.Context, st store.Store, idx *DirIndex, cipher *furlcrypto.Cipher) error {
	plain, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	blob, err := compress(plain)
	if err != nil {
		return err
	}
	if cipher != nil {
		blob, err = cipher.Seal(furlcrypto.DomainMeta, "dirs:"+idx.ManifestHash, blob)
		if err != nil {
			return err
		}
	}
	if _, err := st.PutIfAbsent(ctx, DirIndexKey(idx.ManifestHash), bytes.NewReader(blob)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

// ReadDirIndex loads an unencrypted directory summary sidecar.
func ReadDirIndex(ctx context.Context, st store.Store, manifestHash string) (*DirIndex, error) {
	return ReadDirIndexSealed(ctx, st, manifestHash, nil)
}

// ReadDirIndexSealed loads and validates an optionally encrypted dir sidecar.
func ReadDirIndexSealed(ctx context.Context, st store.Store, manifestHash string, cipher *furlcrypto.Cipher) (*DirIndex, error) {
	rc, _, err := st.Get(ctx, DirIndexKey(manifestHash))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	blob, err := readAll(rc)
	if err != nil {
		return nil, err
	}
	blob, err = cipher.Open(furlcrypto.DomainMeta, "dirs:"+manifestHash, blob)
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
	if idx.Version != DirIndexVersion {
		return nil, fmt.Errorf("manifest: dirs %s unsupported version %d", manifestHash, idx.Version)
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
