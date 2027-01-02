package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func TestCommitKeyMappingAndLegacyRejection(t *testing.T) {
	h := strings.Repeat("ab", 32)
	if got := CommitKey(h); got != "commits/"+h {
		t.Fatalf("CommitKey = %q, want commits/<hash>", got)
	}
	if got, ok := ParseCommitKey(CommitKey(h)); !ok || got != h {
		t.Fatalf("ParseCommitKey(CommitKey) = (%q, %v)", got, ok)
	}
	for _, bad := range []string{
		"commits/" + h + ".json",
		"commits/",
		"commits/a/b",
		"manifests/" + h,
	} {
		if got, ok := ParseCommitKey(bad); ok {
			t.Fatalf("ParseCommitKey(%q) = %q, true; want rejected", bad, got)
		}
	}

	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	commit := Commit{
		Version:   CommitVersion,
		Manifest:  strings.Repeat("cd", 32),
		CreatedAt: time.Unix(1, 0).UTC(),
		Message:   "key test",
	}
	hash, err := WriteCommit(ctx, st, commit)
	if err != nil {
		t.Fatalf("WriteCommit: %v", err)
	}
	infos, err := st.List(ctx, CommitKeyPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Key != CommitKey(hash) {
		t.Fatalf("commits/ objects = %+v, want only %s", infos, CommitKey(hash))
	}
	if strings.HasSuffix(infos[0].Key, ".json") {
		t.Fatalf("commit key %q still has .json suffix", infos[0].Key)
	}

	// A legacy commits/<hash>.json object holding valid canonical commit bytes
	// must not be read as that commit.
	st2, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plain, err := EncodeCommit(commit)
	if err != nil {
		t.Fatal(err)
	}
	legacyHash := chunk.Hex((*furlcrypto.Cipher)(nil).ChunkID(plain))
	if _, err := st2.PutIfAbsent(ctx, "commits/"+legacyHash+".json", bytes.NewReader(plain)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCommit(ctx, st2, legacyHash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ReadCommit read legacy commits/<hash>.json object: err=%v", err)
	}
}

func TestCommitSealedAADUsesCommitPrefix(t *testing.T) {
	ctx := context.Background()
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 5)
	}
	cipher, err := furlcrypto.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	commit := Commit{
		Version:   CommitVersion,
		Manifest:  strings.Repeat("ef", 32),
		CreatedAt: time.Unix(42, 0).UTC(),
		Message:   "sealed aad",
	}
	hash, err := WriteCommitSealed(ctx, st, commit, cipher)
	if err != nil {
		t.Fatalf("WriteCommitSealed: %v", err)
	}
	rc, _, err := st.Get(ctx, CommitKey(hash))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cipher.Open(furlcrypto.DomainMeta, "commit:"+hash, blob); err != nil {
		t.Fatalf("sealed commit does not open with new commit:<hash> AAD: %v", err)
	}
	if _, err := cipher.Open(furlcrypto.DomainMeta, "snapshot:"+hash, blob); !errors.Is(err, furlcrypto.ErrCorruptCipher) {
		t.Fatalf("sealed commit opened with removed snapshot:<hash> AAD: err=%v", err)
	}
	got, err := ReadCommitSealed(ctx, st, hash, cipher)
	if err != nil || got.Message != commit.Message {
		t.Fatalf("ReadCommitSealed = (%+v, %v)", got, err)
	}

	// An object sealed under the removed snapshot:<hash> AAD must not decrypt.
	stOld, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plain, err := EncodeCommit(commit)
	if err != nil {
		t.Fatal(err)
	}
	oldBlob, err := cipher.Seal(furlcrypto.DomainMeta, "snapshot:"+hash, plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stOld.PutIfAbsent(ctx, CommitKey(hash), bytes.NewReader(oldBlob)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCommitSealed(ctx, stOld, hash, cipher); !errors.Is(err, furlcrypto.ErrCorruptCipher) {
		t.Fatalf("ReadCommitSealed accepted old-AAD ciphertext: err=%v", err)
	}
}

func TestCommitSchemaVersionValidation(t *testing.T) {
	ctx := context.Background()
	base := Commit{
		Version:   CommitVersion,
		Manifest:  commitTestHash("schema"),
		CreatedAt: time.Unix(7, 0).UTC(),
		Message:   "schema version",
	}
	valid, err := EncodeCommit(base)
	if err != nil {
		t.Fatalf("EncodeCommit(valid): %v", err)
	}
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{0, 2, 7, math.MaxInt32} {
		bad := base
		bad.Version = version
		if _, err := EncodeCommit(bad); !errors.Is(err, ErrUnsupportedCommitVersion) {
			t.Fatalf("EncodeCommit(version=%d) err=%v, want ErrUnsupportedCommitVersion", version, err)
		}
		if _, err := WriteCommit(ctx, st, bad); !errors.Is(err, ErrUnsupportedCommitVersion) {
			t.Fatalf("WriteCommit(version=%d) err=%v, want ErrUnsupportedCommitVersion", version, err)
		}
		mutated := append([]byte(nil), valid...)
		// Header: 8-byte magic, u32 format version, u32 flags, u32 schema version.
		mutated[16] = byte(version)
		mutated[17] = byte(version >> 8)
		mutated[18] = byte(version >> 16)
		mutated[19] = byte(version >> 24)
		if _, err := DecodeCommit(mutated); !errors.Is(err, ErrUnsupportedCommitVersion) {
			t.Fatalf("DecodeCommit(version=%d) err=%v, want ErrUnsupportedCommitVersion", version, err)
		}
	}
	if got, err := DecodeCommit(valid); err != nil || got.Version != CommitVersion {
		t.Fatalf("DecodeCommit(valid) = (%+v, %v)", got, err)
	}
}

func TestRefJSONUsesCommitFieldAndRejectsLegacy(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref := Ref{Commit: "commit-a", Manifest: "manifest-a", UpdatedAt: time.Unix(10, 0).UTC(), UpdatedBy: "tester"}
	if _, err := WriteRef(ctx, st, "main", ref, ""); err != nil {
		t.Fatal(err)
	}
	rc, _, err := st.Get(ctx, "refs/branches/main")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["commit"] != "commit-a" {
		t.Fatalf("ref JSON = %s, want commit field", raw)
	}
	if _, legacy := doc["snapshot"]; legacy {
		t.Fatalf("ref JSON still has snapshot field: %s", raw)
	}
	got, _, err := ReadRef(ctx, st, "main")
	if err != nil || got.Commit != ref.Commit || got.Manifest != ref.Manifest {
		t.Fatalf("ReadRef = (%+v, %v)", got, err)
	}

	if _, err := st.PutIfAbsent(ctx, "refs/branches/legacy", strings.NewReader(`{"snapshot":"commit-a"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadRef(ctx, st, "legacy"); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("ReadRef accepted legacy snapshot ref JSON: err=%v", err)
	}
	if _, err := st.PutIfAbsent(ctx, "refs/branches/nocommit", strings.NewReader(`{"manifest":"m"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadRef(ctx, st, "nocommit"); err == nil || !strings.Contains(err.Error(), "commit") {
		t.Fatalf("ReadRef accepted ref JSON without commit field: err=%v", err)
	}
}

func TestCommitLogEntryJSONUsesCommitField(t *testing.T) {
	entry := CommitLogEntry{
		Hash:   commitTestHash("log-entry"),
		Commit: Commit{Version: CommitVersion, Manifest: commitTestHash("m"), Message: "m"},
	}
	data, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["commit"]; !ok {
		t.Fatalf("CommitLogEntry JSON missing commit field: %s", data)
	}
	if _, legacy := doc["snapshot"]; legacy {
		t.Fatalf("CommitLogEntry JSON still has snapshot field: %s", data)
	}
}
