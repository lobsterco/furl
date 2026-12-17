package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
)

// AncestorListVersion is the current ancestor list sidecar format version.
const AncestorListVersion = 1

// AncestorList is an immutable sidecar holding a snapshot's first-parent
// ancestor hint chain.
type AncestorList struct {
	Version   int      `json:"version"`
	Snapshot  string   `json:"snapshot"`
	Ancestors []string `json:"ancestors"`
}

// AncestorsKey returns the content-addressed store key for a snapshot's ancestor list.
func AncestorsKey(snapHash string) string { return "ancestors/" + snapHash + ".zst" }

// WriteAncestors persists an unencrypted ancestor list sidecar.
func WriteAncestors(ctx context.Context, st store.Store, list *AncestorList) error {
	return WriteAncestorsSealed(ctx, st, list, nil)
}

// WriteAncestorsSealed persists an optionally encrypted ancestor list sidecar.
func WriteAncestorsSealed(ctx context.Context, st store.Store, list *AncestorList, cipher *furlcrypto.Cipher) error {
	plain, err := json.Marshal(list)
	if err != nil {
		return err
	}
	blob, err := compress(plain)
	if err != nil {
		return err
	}
	if cipher != nil {
		blob, err = cipher.Seal(furlcrypto.DomainMeta, "ancestors:"+list.Snapshot, blob)
		if err != nil {
			return err
		}
	}
	if _, err := st.PutIfAbsent(ctx, AncestorsKey(list.Snapshot), bytes.NewReader(blob)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

// ReadAncestors loads an unencrypted ancestor list sidecar.
func ReadAncestors(ctx context.Context, st store.Store, snapHash string) ([]string, error) {
	return ReadAncestorsSealed(ctx, st, snapHash, nil)
}

// ReadAncestorsSealed loads and validates an optionally encrypted ancestor list.
func ReadAncestorsSealed(ctx context.Context, st store.Store, snapHash string, cipher *furlcrypto.Cipher) ([]string, error) {
	rc, _, err := st.Get(ctx, AncestorsKey(snapHash))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	blob, err := readAll(rc)
	if err != nil {
		return nil, err
	}
	blob, err = cipher.Open(furlcrypto.DomainMeta, "ancestors:"+snapHash, blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decrypt ancestors %s: %w", snapHash, err)
	}
	plain, err := decompress(blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decompress ancestors %s: %w", snapHash, err)
	}
	var list AncestorList
	if err := json.Unmarshal(plain, &list); err != nil {
		return nil, fmt.Errorf("manifest: decode ancestors %s: %w", snapHash, err)
	}
	if list.Version != AncestorListVersion {
		return nil, fmt.Errorf("manifest: ancestors %s unsupported version %d", snapHash, list.Version)
	}
	if list.Snapshot != snapHash {
		return nil, fmt.Errorf("manifest: ancestors %s snapshot mismatch %q", snapHash, list.Snapshot)
	}
	return list.Ancestors, nil
}
