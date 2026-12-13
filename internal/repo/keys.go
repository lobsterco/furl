package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
)

// EncryptionConfig is the "encryption" block in remote/local config.json.
type EncryptionConfig struct {
	Version int    `json:"version"`
	Cipher  string `json:"cipher"`
	ChunkID string `json:"chunk_id"`
	KeyWrap string `json:"key_wrap"`
}

type remoteConfigDoc struct {
	FormatVersion int               `json:"format_version"`
	Encryption    *EncryptionConfig `json:"encryption"`
}

func defaultEncryptionConfig() *EncryptionConfig {
	return &EncryptionConfig{
		Version: 1,
		Cipher:  "xchacha20poly1305",
		ChunkID: "blake3-keyed",
		KeyWrap: "age",
	}
}

// loadRepoCipher inspects config.json in st. If encryption is disabled (or
// config.json does not exist yet during init), returns (nil, nil). Otherwise
// loads keys/*.age and unwraps the 32-byte repo master key using local age/SSH
// identities.
func loadRepoCipher(ctx context.Context, st store.Store, extraKeyFile string) (*furlcrypto.Cipher, error) {
	rc, _, err := st.Get(ctx, "config.json")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	raw, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	var doc remoteConfigDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("repo: decode config.json: %w", err)
	}
	if doc.Encryption == nil {
		return nil, nil
	}

	keyFiles, err := loadKeyFiles(ctx, st)
	if err != nil {
		return nil, err
	}
	if len(keyFiles) == 0 {
		return nil, fmt.Errorf("repo: encrypted repository has no key files under keys/")
	}
	identities := furlcrypto.DiscoverIdentities(extraKeyFile)
	master, _, err := furlcrypto.UnwrapMasterKey(keyFiles, identities)
	if err != nil {
		return nil, fmt.Errorf("repo: unlock encrypted repository: %w (set FURL_KEY_FILE or add your key)", err)
	}
	return furlcrypto.NewCipher(master)
}

func loadKeyFiles(ctx context.Context, st store.Store) ([]furlcrypto.KeyFile, error) {
	infos, err := st.List(ctx, "keys/")
	if err != nil {
		return nil, err
	}
	var out []furlcrypto.KeyFile
	for _, info := range infos {
		if !strings.HasSuffix(info.Key, ".age") {
			continue
		}
		rc, _, err := st.Get(ctx, info.Key)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			return nil, readErr
		}
		kf, err := furlcrypto.DecodeKeyFile(data)
		if err != nil {
			return nil, fmt.Errorf("repo: %s: %w", info.Key, err)
		}
		out = append(out, *kf)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func writeKeyFile(ctx context.Context, st store.Store, kf *furlcrypto.KeyFile) error {
	data, err := furlcrypto.EncodeKeyFile(*kf)
	if err != nil {
		return err
	}
	key := "keys/" + kf.ID + ".age"
	if _, err := st.PutIfAbsent(ctx, key, bytes.NewReader(data)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

// KeyAdd wraps this encrypted repository's master key to recipientInput (an
// age1... key, ssh-ed25519/ssh-rsa key, or .pub file path) and writes
// keys/<id>.age locally and (when configured) to the remote.
func (r *Repo) KeyAdd(ctx context.Context, recipientInput, label string) (*furlcrypto.KeyFile, error) {
	if r.Cipher == nil {
		return nil, fmt.Errorf("repo: repository is not encrypted (initialize with `furl init --encrypt`)")
	}
	kf, err := furlcrypto.WrapMasterKey(r.Cipher.MasterKey(), recipientInput, label)
	if err != nil {
		return nil, err
	}
	if err := writeKeyFile(ctx, r.Local, kf); err != nil {
		return nil, err
	}
	if r.Remote != nil {
		if err := writeKeyFile(ctx, r.Remote, kf); err != nil {
			return nil, err
		}
	}
	return kf, nil
}

// KeyList returns every authorized recipient key file in the repository.
func (r *Repo) KeyList(ctx context.Context) ([]furlcrypto.KeyFile, error) {
	return loadKeyFiles(ctx, r.Content)
}

// ResolveKeyRemoval validates encryption, resolves idOrPrefix (exact ID, ID
// prefix, or label), checks for ambiguity, and enforces the last-key guard
// without mutating storage. Used by CLI confirmation prompts and KeyRemove.
func (r *Repo) ResolveKeyRemoval(ctx context.Context, idOrPrefix string, force bool) (*furlcrypto.KeyFile, error) {
	if r.Cipher == nil {
		return nil, fmt.Errorf("repo: repository is not encrypted")
	}
	needle := strings.Trim(idOrPrefix, " \t\r\n\v\f")
	if needle == "" {
		return nil, fmt.Errorf("repo: key ID or label is required")
	}
	keys, err := loadKeyFiles(ctx, r.Content)
	if err != nil {
		return nil, err
	}
	var matches []furlcrypto.KeyFile
	for _, k := range keys {
		if k.ID == needle || strings.HasPrefix(k.ID, needle) || (k.Label != "" && k.Label == needle) {
			matches = append(matches, k)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("repo: no key matching %q", needle)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("repo: %q matches %d keys; use a longer ID prefix", needle, len(matches))
	}
	if len(keys) <= 1 && !force {
		return nil, fmt.Errorf("repo: refusing to remove the last remaining key (pass --force to override)")
	}
	target := matches[0]
	return &target, nil
}

// KeyRemove deletes one authorized recipient key by ID or prefix. Refuses to
// delete the last remaining key unless force is set.
func (r *Repo) KeyRemove(ctx context.Context, idOrPrefix string, force bool) (*furlcrypto.KeyFile, error) {
	target, err := r.ResolveKeyRemoval(ctx, idOrPrefix, force)
	if err != nil {
		return nil, err
	}
	keyPath := "keys/" + target.ID + ".age"
	if err := r.Local.Delete(ctx, keyPath); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if r.Remote != nil {
		if err := r.Remote.Delete(ctx, keyPath); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	return target, nil
}
