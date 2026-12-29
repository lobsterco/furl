package manifest

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// Chunk-list recipe objects store long per-file chunk hash lists once, under
// manifests/<recipeHash>.rcp (history kind "recipe"). They are canonical
// binary (FURLRCPE, see codec.go), content-addressed by BLAKE3 of the
// uncompressed bytes (keyed BLAKE3 when encrypted), and sealed with AAD
// "recipe:<hash>" on encrypted repositories. Manifests reference them by
// digest instead of repeating the chunk list inline.
type recipeObject struct {
	hash  string
	plain []byte
}

// RecipeKey returns the content-addressed logical store key for a chunk-list
// recipe. It lives in the manifest metadata namespace so history packing,
// Hub caches/allowlists, and clean/backfill prefix handling cover it without a
// new top-level prefix.
func RecipeKey(hash string) string { return "manifests/" + hash + ".rcp" }

// resolveRecipesSealed loads recipe objects referenced by m and populates the
// entries' Chunks. Recipe references are deduplicated per manifest leaf.
func resolveRecipesSealed(ctx context.Context, st store.Store, m *Manifest, cipher *furlcrypto.Cipher) error {
	refs := m.recipeRefs()
	if len(refs) == 0 {
		return nil
	}
	if pf := store.AsGetPrefetcher(st); pf != nil && len(refs) > 1 {
		keys := make([]string, len(refs))
		for i, ref := range refs {
			keys[i] = RecipeKey(ref)
		}
		_ = pf.PrefetchGetURLs(ctx, keys)
	}
	loaded := make(map[string][]string, len(refs))
	if len(refs) == 1 {
		chunks, err := loadRecipeSealed(ctx, st, refs[0], cipher)
		if err != nil {
			return err
		}
		loaded[refs[0]] = chunks
	} else {
		chunks := make([][]string, len(refs))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for i, ref := range refs {
			i, ref := i, ref
			g.Go(func() error {
				c, err := loadRecipeSealed(gctx, st, ref, cipher)
				if err != nil {
					return err
				}
				chunks[i] = c
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
		for i, ref := range refs {
			loaded[ref] = chunks[i]
		}
	}
	for i := range m.Entries {
		ref := m.Entries[i].recipeHash
		if ref == "" {
			continue
		}
		chunks, ok := loaded[ref]
		if !ok {
			return fmt.Errorf("manifest: missing resolved recipe %s", ref)
		}
		m.Entries[i].Chunks = chunks
	}
	return nil
}

func (m *Manifest) recipeRefs() []string {
	if m == nil || len(m.Entries) == 0 {
		return nil
	}
	var refs []string
	for i := range m.Entries {
		ref := m.Entries[i].recipeHash
		if ref == "" {
			continue
		}
		refs = append(refs, ref)
	}
	if len(refs) < 2 {
		return refs
	}
	sort.Strings(refs)
	out := refs[:1]
	for _, r := range refs[1:] {
		if r != out[len(out)-1] {
			out = append(out, r)
		}
	}
	return out
}

func loadRecipeSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) ([]string, error) {
	plain, err := readLogicalPlain(ctx, st, RecipeKey(hash), store.CodecRaw, canonicalAAD(cipher, "recipe:", hash), cipher)
	if err != nil {
		if errors.Is(err, furlcrypto.ErrCorruptCipher) {
			return nil, fmt.Errorf("manifest: decrypt recipe %s: %w", hash, err)
		}
		return nil, fmt.Errorf("manifest: load recipe %s: %w", hash, err)
	}
	if got := chunk.Hex(cipher.ChunkID(plain)); got != hash {
		return nil, fmt.Errorf("manifest: recipe %s hash mismatch (%s)", hash, got)
	}
	chunks, err := decodeRecipeBinary(plain)
	if err != nil {
		return nil, fmt.Errorf("manifest: decode recipe %s: %w", hash, err)
	}
	return chunks, nil
}

func writeRecipeSealed(ctx context.Context, st store.Store, ro recipeObject, cipher *furlcrypto.Cipher) error {
	// Recipe objects are stored uncompressed: chunk-digest payloads are
	// incompressible, so zstd would only add framing CPU/bytes.
	return putLogicalPlain(ctx, st, RecipeKey(ro.hash), ro.plain, store.CodecRaw, canonicalAAD(cipher, "recipe:", ro.hash), cipher)
}

// ManifestPlainRecipeRefs returns the sorted unique chunk-list recipe digests
// referenced by a manifest's canonical plaintext bytes.
func ManifestPlainRecipeRefs(plain []byte) ([]string, error) {
	m, err := decodeManifestBinary(plain)
	if err != nil {
		return nil, err
	}
	return m.recipeRefs(), nil
}

// ManifestObjectRecipeRefs returns the sorted unique chunk-list recipe
// digests referenced by the encoded manifest object bytes for hash (the
// sealed/compressed bytes stored under manifests/<hash>.zst). Copy paths use
// it to bring referenced recipes along with the manifest.
func ManifestObjectRecipeRefs(hash string, blob []byte, cipher *furlcrypto.Cipher) ([]string, error) {
	m, _, err := decodeManifestObject(hash, blob, cipher)
	if err != nil {
		return nil, err
	}
	return m.recipeRefs(), nil
}
