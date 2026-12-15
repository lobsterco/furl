package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"golang.org/x/crypto/ssh"
)

const maxSSHPublicKeyBytes = 16 << 10

// parseSSHPublicKey validates an authorized_keys-style SSH public key, restricts
// it to Ed25519 / ECDSA / RSA, and returns its canonical line and SHA256
// fingerprint.
func parseSSHPublicKey(raw string) (ssh.PublicKey, string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", "", errors.New("SSH public key is required")
	}
	if len(raw) > maxSSHPublicKeyBytes {
		return nil, "", "", errors.New("SSH public key is too long")
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(raw))
	if err != nil {
		return nil, "", "", errors.New("invalid SSH public key")
	}
	switch kt := pub.Type(); kt {
	case "ssh-ed25519", "ssh-rsa", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521":
	default:
		return nil, "", "", fmt.Errorf("unsupported SSH key type %q (allowed: Ed25519, ECDSA, RSA)", kt)
	}
	canonical := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	return pub, canonical, ssh.FingerprintSHA256(pub), nil
}

// allowedSignersForRepo loads every trusted signing key for the repo owner and
// write/admin collaborators (excluding suspended users) and converts them into
// furlcrypto.AllowedSigner entries whose principals include the user's lowercase
// email and handle.
func allowedSignersForRepo(ctx context.Context, hubDB *db.Store, rp *db.Repo) []furlcrypto.AllowedSigner {
	if hubDB == nil || rp == nil {
		return nil
	}
	rows, err := hubDB.ListAllowedSigningKeysForRepo(ctx, rp.ID)
	if err != nil {
		log.Printf("hub: list allowed signing keys for repo %s: %v", rp.ID, err)
		return nil
	}
	out := make([]furlcrypto.AllowedSigner, 0, len(rows))
	for _, rk := range rows {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(rk.PublicKey)))
		if err != nil {
			continue
		}
		var principals []string
		if email := strings.ToLower(strings.TrimSpace(rk.UserEmail)); email != "" {
			principals = append(principals, email)
		}
		if handle := strings.ToLower(strings.TrimSpace(rk.UserHandle)); handle != "" {
			principals = append(principals, handle)
		}
		if len(principals) == 0 {
			continue
		}
		out = append(out, furlcrypto.AllowedSigner{
			Principals: principals,
			PublicKey:  pub,
			KeyLine:    strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		})
	}
	return out
}

// verifyCommitSignature reports whether a snapshot has a cryptographically
// valid, trusted signature. Corrupt/invalid signatures report neither signed
// nor unverified so they never render a green badge.
func verifyCommitSignature(snap *manifest.Snapshot, allowed []furlcrypto.AllowedSigner) (signed, unverified bool) {
	if snap == nil || snap.Signature == nil {
		return false, false
	}
	vr := snap.Verify(allowed)
	switch {
	case vr.Signed && vr.Valid && vr.Trusted:
		return true, false
	case vr.Signed && vr.Valid && !vr.Trusted:
		return false, true
	default:
		return false, false
	}
}

func (s *Server) invalidateSignatureDependentCaches() {
	if s.compareCache != nil {
		s.compareCache.Clear()
	}
}

// --- Account SSH Signing Keys Web UI ---

func (s *Server) renderSSHKeysPage(w http.ResponseWriter, r *http.Request, status int, errMsg, title, publicKey string) {
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/settings/keys", http.StatusSeeOther)
		return
	}
	keys, _ := s.db.ListUserSSHKeys(r.Context(), u.ID)
	if errMsg == "" {
		errMsg = r.URL.Query().Get("err")
	}
	if status != 0 {
		w.WriteHeader(status)
	}
	s.render(w, r, "account_keys.html", map[string]any{
		"Title":         "SSH signing keys · furl hub",
		"Keys":          keys,
		"Flash":         r.URL.Query().Get("msg"),
		"Error":         errMsg,
		"FormTitle":     title,
		"FormPublicKey": publicKey,
	})
}

func (s *Server) handleSSHKeysPage(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/settings/keys", http.StatusSeeOther)
		return
	}
	s.renderSSHKeysPage(w, r, 0, "", "", "")
}

func (s *Server) handleSSHKeyCreate(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/settings/keys", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSSHPublicKeyBytes+4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		title = "SSH signing key"
	}
	rawKey := strings.TrimSpace(r.FormValue("public_key"))
	_, canonical, fp, err := parseSSHPublicKey(rawKey)
	if err != nil {
		s.renderSSHKeysPage(w, r, http.StatusBadRequest, err.Error(), title, rawKey)
		return
	}
	key, err := s.db.CreateUserSSHKey(r.Context(), db.UserSSHKey{
		UserID:      u.ID,
		Title:       title,
		PublicKey:   canonical,
		Fingerprint: fp,
	})
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			s.renderSSHKeysPage(w, r, http.StatusConflict, "That SSH key is already registered.", title, rawKey)
			return
		}
		s.renderSSHKeysPage(w, r, http.StatusInternalServerError, "Could not save SSH key.", title, rawKey)
		return
	}
	s.invalidateSignatureDependentCaches()
	http.Redirect(w, r, "/settings/keys?msg="+url.QueryEscape("Added SSH key "+key.Title), http.StatusSeeOther)
}

func (s *Server) handleSSHKeyDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/settings/keys", http.StatusSeeOther)
		return
	}
	keyID := strings.TrimSpace(r.PathValue("id"))
	if err := s.db.DeleteUserSSHKey(r.Context(), u.ID, keyID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Redirect(w, r, "/settings/keys?err="+url.QueryEscape("SSH key not found"), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/settings/keys?err="+url.QueryEscape("Could not delete SSH key"), http.StatusSeeOther)
		return
	}
	s.invalidateSignatureDependentCaches()
	http.Redirect(w, r, "/settings/keys?msg=SSH+key+removed", http.StatusSeeOther)
}

// --- Account SSH Signing Keys JSON API ---

func (s *Server) handleAPIListUserKeys(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	keys, err := s.db.ListUserSSHKeys(r.Context(), u.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list SSH keys")
		return
	}
	if keys == nil {
		keys = []db.UserSSHKey{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (s *Server) handleAPIAddUserKey(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var body struct {
		Title     string `json:"title"`
		PublicKey string `json:"public_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxSSHPublicKeyBytes+4096)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		title = "SSH signing key"
	}
	_, canonical, fp, err := parseSSHPublicKey(body.PublicKey)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	key, err := s.db.CreateUserSSHKey(r.Context(), db.UserSSHKey{
		UserID:      u.ID,
		Title:       title,
		PublicKey:   canonical,
		Fingerprint: fp,
	})
	if err != nil {
		switch {
		case errors.Is(err, db.ErrConflict):
			writeJSONError(w, http.StatusConflict, "SSH key is already registered")
		case errors.Is(err, db.ErrInvalidInput):
			writeJSONError(w, http.StatusBadRequest, "invalid SSH key")
		default:
			writeJSONError(w, http.StatusInternalServerError, "could not save SSH key")
		}
		return
	}
	s.invalidateSignatureDependentCaches()
	writeJSON(w, http.StatusCreated, key)
}

func (s *Server) handleAPIDeleteUserKey(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	keyID := strings.TrimSpace(r.PathValue("id"))
	if keyID == "" {
		writeJSONError(w, http.StatusBadRequest, "SSH key id is required")
		return
	}
	if err := s.db.DeleteUserSSHKey(r.Context(), u.ID, keyID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "SSH key not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not delete SSH key")
		return
	}
	s.invalidateSignatureDependentCaches()
	w.WriteHeader(http.StatusNoContent)
}
