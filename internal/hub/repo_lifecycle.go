package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

// --- Repo Lifecycle Helpers ---

func (s *Server) invalidateRepoCaches(repoID string) {
	if s.metaCache != nil {
		s.metaCache.Delete(repoID)
	}
	if s.compareCache != nil {
		s.compareCache.Clear()
	}
}

func (s *Server) logWarning(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
		return
	}
	slog.Default().Warn(msg, args...)
}

// purgeManagedRepoObjects best-effort deletes blobs under a managed repository's
// prefix. It is strictly a no-op for BYOBS repositories so a customer bucket is
// never touched on delete.
func (s *Server) purgeManagedRepoObjects(ctx context.Context, rp *db.Repo) {
	if rp == nil || rp.StorageMode != "managed" || s.managedStore == nil {
		return
	}
	prefix := strings.TrimSpace(rp.StoragePrefix)
	if prefix == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sub, err := store.SubStore(s.managedStore, prefix)
	if err != nil {
		s.logWarning("hub: cleanup managed repo: substore", "repo_id", rp.ID, "error", err)
		return
	}
	infos, err := sub.List(ctx, "")
	if err != nil {
		s.logWarning("hub: cleanup managed repo: list", "repo_id", rp.ID, "error", err)
		return
	}
	for _, info := range infos {
		if err := sub.Delete(ctx, info.Key); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.logWarning("hub: cleanup managed repo: delete", "repo_id", rp.ID, "key", info.Key, "error", err)
		}
	}
}

func redirectRepoSettings(w http.ResponseWriter, r *http.Request, owner, name, msg, errMsg string) {
	target := fmt.Sprintf("/%s/%s/settings", url.PathEscape(owner), url.PathEscape(name))
	if errMsg != "" {
		http.Redirect(w, r, target+"?err="+url.QueryEscape(errMsg), http.StatusSeeOther)
		return
	}
	if msg != "" {
		target += "?msg=" + url.QueryEscape(msg)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func redirectRepoBranches(w http.ResponseWriter, r *http.Request, rp *db.Repo, msg, errMsg string) {
	target := fmt.Sprintf("/%s/%s/branches", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name))
	if errMsg != "" {
		http.Redirect(w, r, target+"?err="+url.QueryEscape(errMsg), http.StatusSeeOther)
		return
	}
	if msg != "" {
		target += "?msg=" + url.QueryEscape(msg)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func sortBranchesDefaultFirst(branches []BrowseBranch, defaultBranch string) {
	sort.SliceStable(branches, func(i, j int) bool {
		di := branches[i].Name == defaultBranch
		dj := branches[j].Name == defaultBranch
		if di != dj {
			return di
		}
		return branches[i].Name < branches[j].Name
	})
}

func branchProtectedByRules(rules []db.BranchRule, name string) bool {
	for _, rule := range rules {
		if matchBranchPattern(rule.Pattern, name) {
			return true
		}
	}
	return false
}

// --- Branches Page (Writer-Accessible) ---

func (s *Server) handleRepoBranchesPage(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
	var branches []BrowseBranch
	var storageErr string
	if st, err := s.repoStoreFor(r.Context(), rp); err != nil {
		storageErr = err.Error()
	} else if meta, merr := s.getRepoMeta(r.Context(), st, rp); merr != nil {
		storageErr = merr.Error()
	} else {
		branches = branchesFromRefs(meta.Branches, rules)
		sortBranchesDefaultFirst(branches, rp.DefaultBranch)
	}
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	openPRs, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	canWrite := roleAtLeast(role, "write")
	s.render(w, r, "repo_branches.html", map[string]any{
		"Title":             fmt.Sprintf("Branches · %s/%s · furl hub", rp.OwnerHandle, rp.Name),
		"Repo":              rp,
		"Role":              role,
		"IsAdmin":           role == "admin",
		"CanWrite":          canWrite,
		"CanMutateBranches": canWrite && rp.StorageMode != "byobs",
		"ReadOnlyBYOBS":     rp.StorageMode == "byobs",
		"Starred":           starred,
		"Branches":          branches,
		"StorageErr":        storageErr,
		"OpenCount":         openPRs,
		"Flash":             r.URL.Query().Get("msg"),
		"Error":             r.URL.Query().Get("err"),
		"ActiveTab":         "branches",
	})
}

func (s *Server) handleRepoBranchCreate(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, u, _, ok := s.lookupRepoWeb(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		redirectRepoBranches(w, r, rp, "", "BYOBS repositories are read-only")
		return
	}
	_ = r.ParseForm()
	newBranch := strings.TrimSpace(r.FormValue("name"))
	fromBranch := strings.TrimSpace(r.FormValue("from"))
	if fromBranch == "" {
		fromBranch = rp.DefaultBranch
	}
	if err := store.ValidateRefName(newBranch); err != nil {
		redirectRepoBranches(w, r, rp, "", "Invalid branch name")
		return
	}
	if err := store.ValidateRefName(fromBranch); err != nil {
		redirectRepoBranches(w, r, rp, "", "Invalid source branch")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		redirectRepoBranches(w, r, rp, "", err.Error())
		return
	}
	srcRef, _, err := manifest.ReadRef(r.Context(), st, fromBranch)
	if err != nil {
		redirectRepoBranches(w, r, rp, "", "Source branch not found")
		return
	}
	manifestHash := srcRef.Manifest
	if manifestHash == "" {
		if srcSnap, serr := manifest.ReadSnapshot(r.Context(), st, srcRef.Snapshot); serr == nil {
			manifestHash = srcSnap.Manifest
		}
	}
	newRef := manifest.Ref{
		Snapshot:  srcRef.Snapshot,
		Manifest:  manifestHash,
		UpdatedAt: time.Now().UTC(),
		UpdatedBy: u.Handle,
	}
	newRefBytes, err := json.Marshal(newRef)
	if err != nil {
		http.Error(w, "encode ref failed", http.StatusInternalServerError)
		return
	}
	if _, perr := s.enforceBranchProtection(r.Context(), rp, st, newBranch, newRefBytes, ""); perr != nil {
		redirectRepoBranches(w, r, rp, "", perr.Error())
		return
	}
	if _, err := manifest.WriteRef(r.Context(), st, newBranch, newRef, ""); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			redirectRepoBranches(w, r, rp, "", "Branch already exists")
			return
		}
		redirectRepoBranches(w, r, rp, "", err.Error())
		return
	}
	s.invalidateRepoCaches(rp.ID)
	redirectRepoBranches(w, r, rp, "Created branch "+newBranch, "")
}

func (s *Server) handleRepoBranchDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		redirectRepoBranches(w, r, rp, "", "BYOBS repositories are read-only")
		return
	}
	_ = r.ParseForm()
	branch := strings.TrimSpace(r.FormValue("name"))
	if err := store.ValidateRefName(branch); err != nil {
		redirectRepoBranches(w, r, rp, "", "Invalid branch name")
		return
	}
	if branch == rp.DefaultBranch {
		redirectRepoBranches(w, r, rp, "", "Cannot delete default branch")
		return
	}
	rules, err := s.db.ListBranchRules(r.Context(), rp.ID)
	if err != nil {
		http.Error(w, "could not verify branch protection rules", http.StatusInternalServerError)
		return
	}
	if branchProtectedByRules(rules, branch) {
		redirectRepoBranches(w, r, rp, "", "Cannot delete protected branch")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		redirectRepoBranches(w, r, rp, "", err.Error())
		return
	}
	if err := st.Delete(r.Context(), "refs/branches/"+branch); err != nil && !errors.Is(err, store.ErrNotFound) {
		redirectRepoBranches(w, r, rp, "", err.Error())
		return
	}
	s.invalidateRepoCaches(rp.ID)
	redirectRepoBranches(w, r, rp, "Deleted branch "+branch, "")
}

// --- Web Rename & Delete ---

func (s *Server) handleRepoSettingsRename(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()
	newName := strings.TrimSpace(r.FormValue("name"))
	if err := s.db.RenameRepo(r.Context(), rp.ID, newName); err != nil {
		switch {
		case errors.Is(err, db.ErrInvalidInput):
			redirectRepoSettings(w, r, rp.OwnerHandle, rp.Name, "", "Invalid repository name")
		case errors.Is(err, db.ErrConflict):
			redirectRepoSettings(w, r, rp.OwnerHandle, rp.Name, "", fmt.Sprintf("A repository named %q already exists", newName))
		case errors.Is(err, db.ErrNotFound):
			redirectRepoSettings(w, r, rp.OwnerHandle, rp.Name, "", "Repository not found")
		default:
			redirectRepoSettings(w, r, rp.OwnerHandle, rp.Name, "", "Could not rename repository")
		}
		return
	}
	s.invalidateRepoCaches(rp.ID)
	redirectRepoSettings(w, r, rp.OwnerHandle, newName, "Repository renamed", "")
}

func (s *Server) handleRepoSettingsDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()
	want := strings.TrimSpace(rp.OwnerHandle + "/" + rp.Name)
	if confirm := strings.TrimSpace(r.FormValue("confirm")); confirm != want {
		redirectRepoSettings(w, r, rp.OwnerHandle, rp.Name, "", "Type "+want+" to confirm deletion")
		return
	}
	if err := s.db.DeleteRepo(r.Context(), rp.ID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			redirectRepoSettings(w, r, rp.OwnerHandle, rp.Name, "", "Repository not found")
		} else {
			redirectRepoSettings(w, r, rp.OwnerHandle, rp.Name, "", "Could not delete repository")
		}
		return
	}
	s.invalidateRepoCaches(rp.ID)
	if rp.StorageMode == "managed" {
		s.purgeManagedRepoObjects(r.Context(), rp)
	}
	http.Redirect(w, r, "/?msg="+url.QueryEscape("Deleted repository "+want), http.StatusSeeOther)
}

// --- Repository REST APIs ---

func repoAPIResponse(s *Server, r *http.Request, rp *db.Repo) map[string]any {
	return map[string]any{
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
	}
}

func (s *Server) handleAPIPatchRepo(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	var body struct {
		Name          *string `json:"name"`
		Description   *string `json:"description"`
		Visibility    *string `json:"visibility"`
		DefaultBranch *string `json:"default_branch"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	newName := rp.Name
	if body.Name != nil {
		newName = strings.TrimSpace(*body.Name)
		if err := db.ValidateRepoName(newName); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid repository name")
			return
		}
	}
	newDescription := rp.Description
	if body.Description != nil {
		newDescription = strings.TrimSpace(*body.Description)
	}
	newVisibility := rp.Visibility
	if body.Visibility != nil {
		v := strings.TrimSpace(*body.Visibility)
		if v != "public" && v != "private" {
			writeJSONError(w, http.StatusBadRequest, "visibility must be 'public' or 'private'")
			return
		}
		newVisibility = v
	}
	newDefaultBranch := rp.DefaultBranch
	if body.DefaultBranch != nil {
		b := strings.TrimSpace(*body.DefaultBranch)
		if b == "" {
			writeJSONError(w, http.StatusBadRequest, "default_branch cannot be empty")
			return
		}
		if err := store.ValidateRefName(b); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid default_branch")
			return
		}
		newDefaultBranch = b
	}

	changed := false
	if body.Name != nil && newName != rp.Name {
		if err := s.db.RenameRepo(r.Context(), rp.ID, newName); err != nil {
			switch {
			case errors.Is(err, db.ErrInvalidInput):
				writeJSONError(w, http.StatusBadRequest, "invalid repository name")
			case errors.Is(err, db.ErrConflict):
				writeJSONError(w, http.StatusConflict, "repository already exists")
			case errors.Is(err, db.ErrNotFound):
				writeJSONError(w, http.StatusNotFound, "repository not found")
			default:
				writeJSONError(w, http.StatusInternalServerError, "could not rename repository")
			}
			return
		}
		changed = true
	}
	if newDescription != rp.Description || newVisibility != rp.Visibility || newDefaultBranch != rp.DefaultBranch {
		if err := s.db.UpdateRepoSettings(r.Context(), rp.ID, newDescription, newVisibility, newDefaultBranch, rp.WebhookURL); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not update repository settings")
			return
		}
		changed = true
	}
	if changed {
		s.invalidateRepoCaches(rp.ID)
	}
	updated, err := s.db.GetRepoByID(r.Context(), rp.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not reload repository")
		return
	}
	writeJSON(w, http.StatusOK, repoAPIResponse(s, r, updated))
}

func (s *Server) handleAPIDeleteRepo(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	label := rp.OwnerHandle + "/" + rp.Name
	if err := s.db.DeleteRepo(r.Context(), rp.ID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "repository not found")
		} else {
			writeJSONError(w, http.StatusInternalServerError, "could not delete repository")
		}
		return
	}
	s.invalidateRepoCaches(rp.ID)
	if rp.StorageMode == "managed" {
		s.purgeManagedRepoObjects(r.Context(), rp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "repo": label})
}

type apiBranch struct {
	Name      string    `json:"name"`
	Snapshot  string    `json:"snapshot"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
	Default   bool      `json:"default"`
	Protected bool      `json:"protected"`
}

func (s *Server) handleAPIListBranches(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	rules, err := s.db.ListBranchRules(r.Context(), rp.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not load branch protection rules")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	meta, err := s.getRepoMeta(r.Context(), st, rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list branches")
		return
	}
	branches := branchesFromRefs(meta.Branches, rules)
	sortBranchesDefaultFirst(branches, rp.DefaultBranch)
	out := make([]apiBranch, 0, len(branches))
	for _, b := range branches {
		out = append(out, apiBranch{
			Name:      b.Name,
			Snapshot:  b.Snapshot,
			UpdatedAt: b.UpdatedAt,
			UpdatedBy: b.UpdatedBy,
			Default:   b.Name == rp.DefaultBranch,
			Protected: b.Protected,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"default_branch": rp.DefaultBranch,
		"branches":       out,
	})
}

func (s *Server) handleAPICreateBranch(w http.ResponseWriter, r *http.Request) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only")
		return
	}
	var body struct {
		Name string `json:"name"`
		From string `json:"from"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	name := strings.TrimSpace(body.Name)
	if err := store.ValidateRefName(name); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid branch name")
		return
	}
	from := strings.TrimSpace(body.From)
	if from == "" {
		from = rp.DefaultBranch
	}
	if err := store.ValidateRefName(from); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid source branch")
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, _, rerr := manifest.ReadRef(r.Context(), st, name); rerr == nil {
		writeJSONError(w, http.StatusConflict, "branch already exists")
		return
	} else if !errors.Is(rerr, store.ErrNotFound) {
		writeJSONError(w, http.StatusInternalServerError, "could not inspect branch")
		return
	}
	srcRef, _, err := manifest.ReadRef(r.Context(), st, from)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("source branch %q not found", from))
		} else {
			writeJSONError(w, http.StatusInternalServerError, "could not read source branch")
		}
		return
	}
	updatedBy := ""
	if u != nil {
		updatedBy = u.Handle
	}
	manifestHash := srcRef.Manifest
	if manifestHash == "" {
		if srcSnap, serr := manifest.ReadSnapshot(r.Context(), st, srcRef.Snapshot); serr == nil {
			manifestHash = srcSnap.Manifest
		}
	}
	newRef := manifest.Ref{
		Snapshot:  srcRef.Snapshot,
		Manifest:  manifestHash,
		UpdatedAt: time.Now().UTC(),
		UpdatedBy: updatedBy,
	}
	newRefBytes, err := json.Marshal(newRef)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "encode ref failed")
		return
	}
	if status, perr := s.enforceBranchProtection(r.Context(), rp, st, name, newRefBytes, ""); perr != nil {
		if status == 0 {
			status = http.StatusForbidden
		}
		if status == http.StatusPreconditionFailed {
			writeJSONError(w, http.StatusConflict, "branch already exists")
			return
		}
		writeJSONError(w, status, perr.Error())
		return
	}
	if _, err := manifest.WriteRef(r.Context(), st, name, newRef, ""); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeJSONError(w, http.StatusConflict, "branch already exists")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.invalidateRepoCaches(rp.ID)
	protected := false
	if rules, rerr := s.db.ListBranchRules(r.Context(), rp.ID); rerr == nil {
		protected = branchProtectedByRules(rules, name)
	}
	writeJSON(w, http.StatusCreated, apiBranch{
		Name:      name,
		Snapshot:  newRef.Snapshot,
		UpdatedAt: newRef.UpdatedAt,
		UpdatedBy: newRef.UpdatedBy,
		Default:   name == rp.DefaultBranch,
		Protected: protected,
	})
}

func (s *Server) handleAPIDeleteBranch(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "write")
	if !ok {
		return
	}
	if rp.StorageMode == "byobs" {
		writeJSONError(w, http.StatusForbidden, "connected BYOBS repositories are read-only")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if err := store.ValidateRefName(name); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid branch name")
		return
	}
	if name == rp.DefaultBranch {
		writeJSONError(w, http.StatusBadRequest, "cannot delete default branch")
		return
	}
	rules, err := s.db.ListBranchRules(r.Context(), rp.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not verify branch protection rules")
		return
	}
	if branchProtectedByRules(rules, name) {
		writeJSONError(w, http.StatusForbidden, fmt.Sprintf("branch %q is protected", name))
		return
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := st.Delete(r.Context(), "refs/branches/"+name); err != nil && !errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusInternalServerError, "could not delete branch")
		return
	}
	s.invalidateRepoCaches(rp.ID)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "branch": name})
}
