package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// File-content records map a file Merkle root (BLAKE3 over the concatenated
// ordered 32-byte chunk digests) to that file's ordered chunk hash list. They
// are canonical core metadata (not a rebuildable accelerator): stored at
// files/<fileHash>.flc as canonical binary (FURLFLST, see codec.go),
// content-addressed by the file hash, and sealed with AAD "file:<hash>" on
// encrypted repositories. One record exists per unique file content and is
// shared across paths/commits. Record bytes are stored uncompressed
// (store.CodecRaw) because chunk digest lists are incompressible.
//
// In manifest v3 entries still embed their chunk lists/recipes; slice 5 drops
// them and resolves chunks through these records. EntryHasFileContent is the
// shared predicate for "this entry has a file-content record".
const (
	// FileContentKeyPrefix is the logical object-key prefix for file-content
	// records (files/<fileHash>.flc).
	FileContentKeyPrefix = "files/"
	fileContentKeySuffix = ".flc"
)

// FileContent is the ordered chunk composition of one unique file content.
type FileContent struct {
	FileHash string   `json:"file_hash"`
	Chunks   []string `json:"chunks"`
}

// FileContentKey returns the content-addressed logical store key for a
// file-content record.
func FileContentKey(fileHash string) string {
	return FileContentKeyPrefix + fileHash + fileContentKeySuffix
}

// EntryHasFileContent reports whether an entry has a file-content record:
// non-symlink, non-empty file content with a non-empty file hash. Empty files
// have no chunks (and hash the empty link target); symlinks hash their target.
func EntryHasFileContent(e Entry) bool {
	return !e.IsSymlink() && e.FileHash != "" && e.Size > 0
}

// FileContentRefs returns the sorted unique file-content hashes referenced by
// entries that carry file content.
func FileContentRefs(entries []Entry) []string {
	var refs []string
	for i := range entries {
		if EntryHasFileContent(entries[i]) {
			refs = append(refs, entries[i].FileHash)
		}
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

func (m *Manifest) fileRefs() []string {
	if m == nil || len(m.Entries) == 0 {
		return nil
	}
	return FileContentRefs(m.Entries)
}

func validateFileContent(fc FileContent) error {
	if _, ok := decodeCanonicalHash(fc.FileHash); !ok {
		return fmt.Errorf("manifest: file content hash must be a canonical digest")
	}
	if len(fc.Chunks) == 0 {
		return fmt.Errorf("manifest: file content requires at least one chunk")
	}
	got, ok := derivedFileHash(fc.Chunks)
	if !ok {
		return fmt.Errorf("manifest: file content %s has a non-canonical chunk hash", fc.FileHash)
	}
	if chunk.Hex(got) != fc.FileHash {
		return fmt.Errorf("manifest: file content %s does not match its chunk list (%s)", fc.FileHash, chunk.Hex(got))
	}
	return nil
}

// EncodeFileContent renders a file-content record in the canonical FURLFLST
// binary layout and verifies the chunk list derives FileHash.
func EncodeFileContent(fc FileContent) ([]byte, error) {
	if err := validateFileContent(fc); err != nil {
		return nil, err
	}
	return encodeFileContent(fc.Chunks)
}

// DecodeFileContent parses a canonical FURLFLST record. The returned FileHash
// is derived from the chunk list. Decoded strings are independent of data.
func DecodeFileContent(data []byte) (FileContent, error) {
	chunks, err := decodeFileContentBinary(bytes.Clone(data))
	if err != nil {
		return FileContent{}, err
	}
	got, ok := derivedFileHash(chunks)
	if !ok {
		return FileContent{}, fmt.Errorf("manifest: invalid file content chunk list")
	}
	return FileContent{FileHash: chunk.Hex(got), Chunks: chunks}, nil
}

// WriteFileContent stores an unencrypted file-content record.
func WriteFileContent(ctx context.Context, st store.Store, fc FileContent) error {
	return WriteFileContentSealed(ctx, st, fc, nil)
}

// WriteFileContentSealed stores and optionally encrypts a file-content record.
// Writing an existing record is a no-op (content-addressed, idempotent):
// stores that expose Has skip the encode/put entirely for present records.
func WriteFileContentSealed(ctx context.Context, st store.Store, fc FileContent, cipher *furlcrypto.Cipher) error {
	if err := validateFileContent(fc); err != nil {
		return err
	}
	key := FileContentKey(fc.FileHash)
	if h, ok := st.(interface{ Has(string) bool }); ok && h.Has(key) {
		return nil
	}
	plain, err := encodeFileContent(fc.Chunks)
	if err != nil {
		return err
	}
	return putLogicalPlain(ctx, st, key, plain, store.CodecRaw, canonicalAAD(cipher, "file:", fc.FileHash), cipher)
}

// ReadFileContent loads an unencrypted file-content record and verifies the
// decoded chunk list derives the requested file hash.
func ReadFileContent(ctx context.Context, st store.Store, fileHash string) (FileContent, error) {
	return ReadFileContentSealed(ctx, st, fileHash, nil)
}

// ReadFileContentSealed loads and optionally decrypts a file-content record,
// verifying BLAKE3 over the concatenated raw chunk digests equals fileHash.
func ReadFileContentSealed(ctx context.Context, st store.Store, fileHash string, cipher *furlcrypto.Cipher) (FileContent, error) {
	plain, err := readLogicalPlain(ctx, st, FileContentKey(fileHash), store.CodecRaw, canonicalAAD(cipher, "file:", fileHash), cipher)
	if err != nil {
		if errors.Is(err, furlcrypto.ErrCorruptCipher) {
			return FileContent{}, fmt.Errorf("manifest: decrypt file content %s: %w", fileHash, err)
		}
		return FileContent{}, fmt.Errorf("manifest: load file content %s: %w", fileHash, err)
	}
	chunks, err := decodeFileContentBinary(plain)
	if err != nil {
		return FileContent{}, fmt.Errorf("manifest: decode file content %s: %w", fileHash, err)
	}
	got, ok := derivedFileHash(chunks)
	if !ok || chunk.Hex(got) != fileHash {
		return FileContent{}, fmt.Errorf("manifest: file content %s hash mismatch", fileHash)
	}
	return FileContent{FileHash: fileHash, Chunks: chunks}, nil
}

// WriteFileContentsSealed writes the file-content records for entries,
// deduplicating by FileHash and skipping hashes already present in skip
// (typically the parent manifest's file hashes, so unchanged content is not
// re-encoded or rewritten). Entries without content (symlinks, empty files) or
// without chunks are skipped; before writing, each candidate entry's FileHash
// is verified against its chunk list. The record is written with AAD
// "file:<fileHash>" and stored uncompressed.
func WriteFileContentsSealed(ctx context.Context, st store.Store, entries []Entry, skip map[string]struct{}, cipher *furlcrypto.Cipher) error {
	type pending struct {
		hash   string
		chunks []string
	}
	seen := make(map[string]int, len(entries))
	var batch []pending
	for i := range entries {
		e := &entries[i]
		if !EntryHasFileContent(*e) || len(e.Chunks) == 0 {
			continue
		}
		if _, ok := skip[e.FileHash]; ok {
			continue
		}
		if idx, dup := seen[e.FileHash]; dup {
			if !slices.Equal(batch[idx].chunks, e.Chunks) {
				return fmt.Errorf("manifest: conflicting chunk lists for file content %s", e.FileHash)
			}
			continue
		}
		got, ok := derivedFileHash(e.Chunks)
		if !ok {
			return fmt.Errorf("manifest: entry %q file content %s has a non-canonical chunk hash", e.Path, e.FileHash)
		}
		if chunk.Hex(got) != e.FileHash {
			return fmt.Errorf("manifest: entry %q file hash %s does not match its chunk list (%s)", e.Path, e.FileHash, chunk.Hex(got))
		}
		seen[e.FileHash] = len(batch)
		batch = append(batch, pending{hash: e.FileHash, chunks: e.Chunks})
	}
	for _, p := range batch {
		if err := WriteFileContentSealed(ctx, st, FileContent{FileHash: p.hash, Chunks: p.chunks}, cipher); err != nil {
			return err
		}
	}
	return nil
}

// ResolveEntryChunksSealed populates Entry.Chunks for entries whose chunks
// were omitted (nil) from a future/lean manifest by loading the file-content
// record for each unique FileHash, deduplicated and prefetched/parallelized
// like resolveRecipesSealed. Entries that already carry chunks are kept and
// validated against their FileHash; a conflicting chunk list is an error, as
// is a missing or corrupt record. Empty files and symlinks are left untouched.
func ResolveEntryChunksSealed(ctx context.Context, st store.Store, entries []Entry, cipher *furlcrypto.Cipher) error {
	hashes := make([]string, 0)
	seen := make(map[string]struct{})
	for i := range entries {
		e := &entries[i]
		if !EntryHasFileContent(*e) {
			continue
		}
		if e.Chunks != nil {
			got, ok := derivedFileHash(e.Chunks)
			if !ok || chunk.Hex(got) != e.FileHash {
				return fmt.Errorf("manifest: entry %q chunks do not match file hash %s", e.Path, e.FileHash)
			}
			continue
		}
		if _, dup := seen[e.FileHash]; dup {
			continue
		}
		seen[e.FileHash] = struct{}{}
		hashes = append(hashes, e.FileHash)
	}
	if len(hashes) == 0 {
		return nil
	}
	sort.Strings(hashes)
	if pf := store.AsGetPrefetcher(st); pf != nil && len(hashes) > 1 {
		keys := make([]string, len(hashes))
		for i, h := range hashes {
			keys[i] = FileContentKey(h)
		}
		_ = pf.PrefetchGetURLs(ctx, keys)
	}
	loaded := make(map[string][]string, len(hashes))
	if len(hashes) == 1 {
		fc, err := ReadFileContentSealed(ctx, st, hashes[0], cipher)
		if err != nil {
			return err
		}
		loaded[hashes[0]] = fc.Chunks
	} else {
		chunks := make([][]string, len(hashes))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for i, h := range hashes {
			i, h := i, h
			g.Go(func() error {
				fc, err := ReadFileContentSealed(gctx, st, h, cipher)
				if err != nil {
					return err
				}
				chunks[i] = fc.Chunks
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
		for i, h := range hashes {
			loaded[h] = chunks[i]
		}
	}
	for i := range entries {
		e := &entries[i]
		if !EntryHasFileContent(*e) || e.Chunks != nil {
			continue
		}
		chunks, ok := loaded[e.FileHash]
		if !ok {
			return fmt.Errorf("manifest: missing resolved file content %s for %s", e.FileHash, e.Path)
		}
		e.Chunks = chunks
	}
	return nil
}

// ManifestPlainFileRefs returns the sorted unique file-content record hashes
// referenced by a manifest's canonical plaintext bytes.
func ManifestPlainFileRefs(plain []byte) ([]string, error) {
	m, err := decodeManifestBinary(plain)
	if err != nil {
		return nil, err
	}
	return m.fileRefs(), nil
}

// ManifestObjectFileRefs returns the sorted unique file-content record hashes
// referenced by the encoded manifest object bytes for hash (the
// sealed/compressed bytes stored under manifests/<hash>.zst). Copy paths use
// it to bring referenced file-content records along with the manifest.
func ManifestObjectFileRefs(hash string, blob []byte, cipher *furlcrypto.Cipher) ([]string, error) {
	m, _, err := decodeManifestObject(hash, blob, cipher)
	if err != nil {
		return nil, err
	}
	return m.fileRefs(), nil
}
