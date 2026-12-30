package manifest

// Canonical binary commit record (snapshot) encoding.
//
// Commit records were previously canonical JSON. They are small but extremely
// high frequency: every history walk, log page, merge, checkout, and import
// reads them, and each record embeds up to 49 first-parent ancestor hashes
// (64-char hex strings in JSON). v2 stores commit records as deterministic
// little-endian binary with an explicit 8-byte magic and u32 format version:
//
//	offset size  field
//	0      8     magic "FURLSNPS"
//	8      4     format version (u32 = SnapshotFormatVersion = 2)
//	12     4     flags (bit 0 = signature present; other bits must be zero)
//	16     4     schema version (Snapshot.Version)
//	20     4     reserved (must be zero)
//	24     ...   hash-string manifest
//	...          u32 parent_count | parent_count hash-strings
//	...          u32 meta_count | meta_count (string key, string value) pairs
//	             sorted by key ascending (duplicate keys rejected)
//	...          u32 ancestor_count | ancestor_count hash-strings
//	...          i64 created_unix_seconds | u32 created_nanoseconds (UTC)
//	...          string author | string author_name | string author_email |
//	             string message
//	...          (only when flags bit 0 is set)
//	             string signature.format | string signature.public_key |
//	             string signature.signature
//
// Strings are u32 length + UTF-8 bytes. Hash strings follow the manifest codec
// convention (tag 0 empty, tag 1 = 32 raw digest bytes for a canonical
// lowercase 64-char hex digest, tag 2 = non-canonical UTF-8 string). Ancestor
// hashes therefore shrink from 64 bytes of hex to 32 raw bytes each.
//
// The commit hash is BLAKE3 (keyed when the repository has a cipher) over
// these exact uncompressed bytes. SSHSIG signatures cover the same canonical
// bytes with the signature fields omitted (flags bit 0 clear). Encryption AAD
// remains "snapshot:<hash>" with DomainMeta.
//
// refs, tags, and event records remain JSON; only commit records (and the
// derived commit-log chunks / accelerators that embed them) are binary. Go
// structs keep their JSON tags for CLI/Hub JSON views via EncodeSnapshotJSON.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/lobsterco/furl/pkg/crypto"
)

const (
	snapshotMagic         = "FURLSNPS"
	SnapshotFormatVersion = 2
	snapshotHeaderSize    = 24
	snapshotFlagSigned    = 1 << 0
	// Bounds count fields against remaining input before allocation.
	minSnapshotStringBytes = 4
	minHashStringBytes     = 1 // hash-string tag 0 (empty) is one byte
)

type snapshotEncoder struct {
	bw binaryWriter
}

func (e *snapshotEncoder) stringField(s string) error {
	if len(s) > math.MaxUint32 || !validUTF8(s) {
		return fmt.Errorf("manifest: snapshot field is not valid UTF-8 or too large")
	}
	e.bw.str(s)
	return nil
}

func encodeSnapshotRecord(s Snapshot, includeSignature bool) ([]byte, error) {
	w := &snapshotEncoder{bw: binaryWriter{buf: make([]byte, 0, snapshotHeaderSize+256)}}
	flags := uint32(0)
	hasSig := includeSignature && s.Signature != nil
	if hasSig {
		flags |= snapshotFlagSigned
	}
	w.bw.buf = append(w.bw.buf, snapshotMagic...)
	w.bw.u32(SnapshotFormatVersion)
	w.bw.u32(flags)
	w.bw.u32(uint32(s.Version))
	w.bw.u32(0) // reserved
	if err := w.bw.hashString(s.Manifest); err != nil {
		return nil, err
	}
	if len(s.Parents) > math.MaxUint32 {
		return nil, fmt.Errorf("manifest: snapshot has too many parents")
	}
	w.bw.u32(uint32(len(s.Parents)))
	for _, p := range s.Parents {
		if err := w.bw.hashString(p); err != nil {
			return nil, err
		}
	}
	if len(s.Meta) > math.MaxUint32 {
		return nil, fmt.Errorf("manifest: snapshot has too much metadata")
	}
	metaKeys := make([]string, 0, len(s.Meta))
	for k := range s.Meta {
		metaKeys = append(metaKeys, k)
	}
	sort.Strings(metaKeys)
	w.bw.u32(uint32(len(metaKeys)))
	for _, k := range metaKeys {
		if err := w.stringField(k); err != nil {
			return nil, err
		}
		if err := w.stringField(s.Meta[k]); err != nil {
			return nil, err
		}
	}
	if len(s.Ancestors) > math.MaxUint32 {
		return nil, fmt.Errorf("manifest: snapshot has too many ancestors")
	}
	w.bw.u32(uint32(len(s.Ancestors)))
	for _, a := range s.Ancestors {
		if err := w.bw.hashString(a); err != nil {
			return nil, err
		}
	}
	sec, nsec := s.CreatedAt.Unix(), s.CreatedAt.Nanosecond()
	w.bw.i64(sec)
	w.bw.u32(uint32(nsec))
	if err := w.stringField(s.Author); err != nil {
		return nil, err
	}
	if err := w.stringField(s.AuthorName); err != nil {
		return nil, err
	}
	if err := w.stringField(s.AuthorEmail); err != nil {
		return nil, err
	}
	if err := w.stringField(s.Message); err != nil {
		return nil, err
	}
	if hasSig {
		if err := w.stringField(s.Signature.Format); err != nil {
			return nil, err
		}
		if err := w.stringField(s.Signature.PublicKey); err != nil {
			return nil, err
		}
		if err := w.stringField(s.Signature.Signature); err != nil {
			return nil, err
		}
	}
	return w.bw.buf, nil
}

func decodeSnapshotBinary(data []byte) (*Snapshot, error) {
	if len(data) < snapshotHeaderSize {
		return nil, fmt.Errorf("manifest: snapshot record too small")
	}
	if string(data[:8]) != snapshotMagic {
		return nil, fmt.Errorf("manifest: bad snapshot record magic")
	}
	r := binaryReader{data: data, pos: 8}
	version, ok1 := r.u32()
	flags, ok2 := r.u32()
	schemaVersion, ok3 := r.u32()
	reserved, ok4 := r.u32()
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, fmt.Errorf("manifest: truncated snapshot header")
	}
	if version != SnapshotFormatVersion {
		return nil, fmt.Errorf("manifest: unsupported snapshot record version %d", version)
	}
	if flags&^uint32(snapshotFlagSigned) != 0 {
		return nil, fmt.Errorf("manifest: unsupported snapshot flags %d", flags)
	}
	if reserved != 0 {
		return nil, fmt.Errorf("manifest: snapshot reserved field set")
	}
	arena := &manifestStringArena{hexSize: snapshotArenaSize(len(data))}
	manifestHash, ok := r.hashString(arena)
	if !ok {
		return nil, fmt.Errorf("manifest: invalid snapshot manifest hash")
	}
	parentCount, ok := r.u32()
	if !ok || int64(parentCount) > int64(r.remaining()/minHashStringBytes) {
		return nil, fmt.Errorf("manifest: invalid snapshot parent count")
	}
	var parents []string
	if parentCount > 0 {
		parents = make([]string, parentCount)
		for i := range parents {
			p, ok := r.hashString(arena)
			if !ok {
				return nil, fmt.Errorf("manifest: invalid snapshot parent hash")
			}
			parents[i] = p
		}
	}
	metaCount, ok := r.u32()
	if !ok || int64(metaCount) > int64(r.remaining()/(2*minSnapshotStringBytes)) {
		return nil, fmt.Errorf("manifest: invalid snapshot meta count")
	}
	var meta map[string]string
	if metaCount > 0 {
		meta = make(map[string]string, metaCount)
		prevKey := ""
		for i := uint32(0); i < metaCount; i++ {
			k, ok := r.str()
			if !ok {
				return nil, fmt.Errorf("manifest: invalid snapshot meta key")
			}
			v, ok := r.str()
			if !ok {
				return nil, fmt.Errorf("manifest: invalid snapshot meta value")
			}
			if i > 0 && k <= prevKey {
				return nil, fmt.Errorf("manifest: snapshot meta keys not sorted")
			}
			prevKey = k
			meta[k] = v
		}
	}
	ancestorCount, ok := r.u32()
	if !ok || int64(ancestorCount) > int64(r.remaining()/minHashStringBytes) {
		return nil, fmt.Errorf("manifest: invalid snapshot ancestor count")
	}
	var ancestors []string
	if ancestorCount > 0 {
		ancestors = make([]string, ancestorCount)
		for i := range ancestors {
			a, ok := r.hashString(arena)
			if !ok {
				return nil, fmt.Errorf("manifest: invalid snapshot ancestor hash")
			}
			ancestors[i] = a
		}
	}
	sec, ok1 := r.i64()
	nsec, ok2 := r.u32()
	if !ok1 || !ok2 || nsec > 999999999 {
		return nil, fmt.Errorf("manifest: invalid snapshot timestamp")
	}
	author, ok1 := r.str()
	authorName, ok2 := r.str()
	authorEmail, ok3 := r.str()
	message, ok4 := r.str()
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, fmt.Errorf("manifest: invalid snapshot string field")
	}
	var sig *crypto.Signature
	if flags&uint32(snapshotFlagSigned) != 0 {
		format, ok1 := r.str()
		key, ok2 := r.str()
		sigBody, ok3 := r.str()
		if !ok1 || !ok2 || !ok3 || format == "" || key == "" || sigBody == "" {
			return nil, fmt.Errorf("manifest: invalid snapshot signature")
		}
		sig = &crypto.Signature{Format: format, PublicKey: key, Signature: sigBody}
	}
	if r.remaining() != 0 {
		return nil, fmt.Errorf("manifest: trailing snapshot record bytes (%d)", r.remaining())
	}
	return &Snapshot{
		Version:     int(schemaVersion),
		Parents:     parents,
		Manifest:    manifestHash,
		CreatedAt:   time.Unix(sec, int64(nsec)).UTC(),
		Author:      author,
		AuthorName:  authorName,
		AuthorEmail: authorEmail,
		Message:     message,
		Meta:        meta,
		Signature:   sig,
		Ancestors:   ancestors,
	}, nil
}

// snapshotArenaSize bounds the per-decode hex-string arena to roughly the
// record's hash payload (2x the input length, since a 32-byte digest expands
// to 64 hex chars) so small commit records do not allocate a 64 KiB block.
func snapshotArenaSize(inputLen int) int {
	size := 2*inputLen + 64
	if size < 512 {
		size = 512
	}
	if size > 64<<10 {
		size = 64 << 10
	}
	return size
}

// DecodeSnapshot parses a canonical binary commit record from a standalone
// copy of data (the returned strings do not alias the caller's buffer).
func DecodeSnapshot(data []byte) (Snapshot, error) {
	snap, err := decodeSnapshotBinary(bytes.Clone(data))
	if err != nil {
		return Snapshot{}, err
	}
	return *snap, nil
}

// EncodeSnapshotJSON renders the JSON view of a commit record for CLI/Hub JSON
// output. Stored commit records are canonical binary (EncodeSnapshot).
func EncodeSnapshotJSON(s Snapshot) ([]byte, error) { return json.Marshal(s) }

// DecodeSnapshotJSON parses the JSON view of a commit record.
func DecodeSnapshotJSON(data []byte) (Snapshot, error) {
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}
