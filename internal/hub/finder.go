// Boundary contract (docs/07-hub-and-store-boundary.md): the Hub file finder
// MUST reuse internal/manifest for ref resolution and manifest traversal rather
// than re-implementing snapshot/manifest parsing. Encrypted repositories are
// opaque to the zero-knowledge Hub and are reported explicitly.

package hub

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

const finderMaxEntries = 20000

type FinderFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Kind string `json:"kind"`
}

type FinderResponse struct {
	Ref       string       `json:"ref,omitempty"`
	Snapshot  string       `json:"snapshot,omitempty"`
	Truncated bool         `json:"truncated"`
	Encrypted bool         `json:"encrypted,omitempty"`
	Files     []FinderFile `json:"files"`
}

// resolveFinderSnapshot resolves a branch, tag, or direct snapshot hash the
// same way the web browsers do.
func resolveFinderSnapshot(ctx context.Context, st store.Store, ref string) string {
	if r, _, err := manifest.ReadRef(ctx, st, ref); err == nil {
		return r.Snapshot
	}
	if tg, _, err := manifest.ReadTag(ctx, st, ref); err == nil {
		return tg.Snapshot
	}
	return ref
}

// handleAPIRepoFiles returns the tracked file list for a repository ref using
// internal/manifest, capped at finderMaxEntries with a truncation flag. Auth
// accepts both session cookies (browser) and Bearer tokens (CLI/API) and always
// answers with JSON errors rather than HTML redirects.
func (s *Server) handleAPIRepoFiles(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}

	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	if ref == "" {
		ref = rp.DefaultBranch
	}

	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if isRepoEncrypted(r.Context(), st) {
		writeJSON(w, http.StatusOK, FinderResponse{
			Ref:       ref,
			Encrypted: true,
			Files:     []FinderFile{},
		})
		return
	}

	snapHash := resolveFinderSnapshot(r.Context(), st, ref)
	snap, err := manifest.ReadSnapshot(r.Context(), st, snapHash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "ref or snapshot not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not read snapshot")
		return
	}
	m, err := manifest.Load(r.Context(), st, snap.Manifest)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not load manifest")
		return
	}
	entries, err := manifest.Entries(r.Context(), st, m)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list manifest entries")
		return
	}

	truncated := false
	if len(entries) > finderMaxEntries {
		entries = entries[:finderMaxEntries]
		truncated = true
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })

	files := make([]FinderFile, 0, len(entries))
	for _, e := range entries {
		kind := "file"
		if e.IsSymlink() {
			kind = "symlink"
		}
		files = append(files, FinderFile{
			Path: e.Path,
			Size: e.Size,
			Kind: kind,
		})
	}

	writeJSON(w, http.StatusOK, FinderResponse{
		Ref:       ref,
		Snapshot:  snapHash,
		Truncated: truncated,
		Files:     files,
	})
}
