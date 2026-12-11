package repo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/storetest"
	"github.com/lobsterco/furl/internal/view"
)

func isolateKeyEnv(t *testing.T, keyFile string) {
	t.Helper()
	if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") == "" {
		if origHome, err := os.UserHomeDir(); err == nil {
			adc := filepath.Join(origHome, ".config", "gcloud", "application_default_credentials.json")
			if _, statErr := os.Stat(adc); statErr == nil {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adc)
			}
		}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	t.Setenv("FURL_KEY_FILE", keyFile)
}

// TestEncryptedThreeUserKeyDelegationAndRevocation tests the full multi-user
// key lifecycle:
//  1. Alice initializes encrypted repo with her age key.
//  2. Alice adds Bob's SSH Ed25519 key (idempotent re-add succeeds).
//  3. Bob clones with his SSH key, then Bob adds Carol's age key!
//  4. Carol clones with her age key, edits & pushes.
//  5. Alice revokes Bob's key; a fresh clone by Bob now fails with
//     ErrNoMatchingKey while Alice and Carol continue working seamlessly.
func TestEncryptedThreeUserKeyDelegationAndRevocation(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	keyDir := t.TempDir()
	aliceKey := filepath.Join(keyDir, "alice.age")
	alicePub, err := furlcrypto.GenerateAgeKeyFile(aliceKey)
	if err != nil {
		t.Fatal(err)
	}
	bobPubPath, bobPrivPath := generateTestSSHKeyPair(t, keyDir)
	carolKey := filepath.Join(keyDir, "carol.age")
	carolPub, err := furlcrypto.GenerateAgeKeyFile(carolKey)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Alice creates encrypted repo.
	isolateKeyEnv(t, aliceKey)
	aliceDir := t.TempDir()
	alice, err := InitWithOptions(aliceDir, InitOptions{
		RemoteURI:  p.URI,
		Endpoint:   p.Endpoint,
		PathStyle:  p.PathStyle,
		Encrypt:    true,
		Recipients: []string{alicePub},
	})
	if err != nil {
		t.Fatalf("alice init: %v", err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "src/model.py", []byte("step = 1\n"))
	mustSnap(t, alice, "alice seed")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// 2. Alice adds Bob (and adding the same key twice is idempotent).
	bobKF, err := alice.KeyAdd(ctx, bobPubPath, "bob-laptop")
	if err != nil {
		t.Fatalf("alice add bob: %v", err)
	}
	bobKF2, err := alice.KeyAdd(ctx, bobPubPath, "bob-laptop")
	if err != nil || bobKF2.ID != bobKF.ID {
		t.Fatalf("idempotent re-add failed: %+v err=%v", bobKF2, err)
	}

	// 3. Bob clones with his SSH key, commits, and delegates access to Carol!
	isolateKeyEnv(t, bobPrivPath)
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatalf("bob clone: %v", err)
	}
	defer bob.Close()

	if _, err := bob.KeyAdd(ctx, carolPub, "carol-gpu"); err != nil {
		t.Fatalf("bob add carol: %v", err)
	}
	writeFile(t, bobDir, "src/model.py", []byte("step = 2\n"))
	mustSnap(t, bob, "bob step 2")
	if err := bob.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// 4. Carol clones with her age key, verifies Bob's work, edits & pushes!
	isolateKeyEnv(t, carolKey)
	carolDir := t.TempDir()
	carol, err := Clone(ctx, p.URI, carolDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatalf("carol clone: %v", err)
	}
	defer carol.Close()

	got, err := os.ReadFile(filepath.Join(carolDir, "src/model.py"))
	if err != nil || string(got) != "step = 2\n" {
		t.Fatalf("carol decrypted model.py = %q err=%v", got, err)
	}
	writeFile(t, carolDir, "src/model.py", []byte("step = 3\n"))
	mustSnap(t, carol, "carol step 3")
	if err := carol.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// 5. Alice revokes Bob by label; Bob can no longer fresh-clone!
	isolateKeyEnv(t, aliceKey)
	if _, err := alice.KeyRemove(ctx, "bob-laptop", false); err != nil {
		t.Fatalf("alice revoke bob: %v", err)
	}

	isolateKeyEnv(t, bobPrivPath)
	if _, err := Clone(ctx, p.URI, t.TempDir(), "main", view.FullSpec(), p.Endpoint, p.PathStyle, false); !errors.Is(err, furlcrypto.ErrNoMatchingKey) {
		t.Fatalf("revoked bob fresh clone: want ErrNoMatchingKey, got %v", err)
	}

	// Both Alice and Carol continue to work cleanly and pass remote deep check.
	isolateKeyEnv(t, aliceKey)
	if _, err := alice.Pull(ctx); err != nil {
		t.Fatalf("alice pull carol: %v", err)
	}
	gotAlice, _ := os.ReadFile(filepath.Join(aliceDir, "src/model.py"))
	if string(gotAlice) != "step = 3\n" {
		t.Fatalf("alice model.py = %q, want step = 3", gotAlice)
	}
	chk, err := alice.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("post-revocation deep check: rep=%+v err=%v", chk, err)
	}

	isolateKeyEnv(t, carolKey)
	carolFreshDir := t.TempDir()
	carolFresh, err := Clone(ctx, p.URI, carolFreshDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatalf("carol fresh clone after bob revocation: %v", err)
	}
	defer carolFresh.Close()
}

// TestEncryptedCiphertextSwapAndTamperAttacks verifies repo-level AEAD AAD
// protection against an adversarial storage server:
// - Swapping encrypted manifest A into manifest B's key fails decryption.
// - Swapping encrypted event 1 into event 2's key fails decryption.
// - Flipping 1 bit in an encrypted pack fails `furl check --deep`.
func TestEncryptedCiphertextSwapAndTamperAttacks(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir

	keyFile := filepath.Join(t.TempDir(), "alice.age")
	pub, err := furlcrypto.GenerateAgeKeyFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	isolateKeyEnv(t, keyFile)

	dir := t.TempDir()
	r, err := InitWithOptions(dir, InitOptions{
		RemoteURI:  remoteURI,
		Encrypt:    true,
		Recipients: []string{pub},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("version one\n"))
	s1 := mustSnap(t, r, "first")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "a.txt", []byte("version two\n"))
	s2 := mustSnap(t, r, "second")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Manifest AAD swap attack: overwrite manifest(s2) bytes with valid
	// ciphertext from manifest(s1).
	snap1, err := manifest.ReadSnapshotSealed(ctx, r.Remote, s1, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	snap2, err := manifest.ReadSnapshotSealed(ctx, r.Remote, s2, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	rc1, _, err := r.Remote.Get(ctx, "manifests/"+snap1.Manifest+".zst")
	if err != nil {
		t.Fatal(err)
	}
	m1Bytes, _ := io.ReadAll(rc1)
	_ = rc1.Close()

	m2Key := "manifests/" + snap2.Manifest + ".zst"
	rc2, m2ETag, err := r.Remote.Get(ctx, m2Key)
	if err != nil {
		t.Fatal(err)
	}
	m2Orig, _ := io.ReadAll(rc2)
	_ = rc2.Close()

	if _, err := r.Remote.CompareAndSwap(ctx, m2Key, m2ETag, bytes.NewReader(m1Bytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.LoadSealed(ctx, r.Remote, snap2.Manifest, r.Cipher); err == nil || !strings.Contains(err.Error(), "decrypt") {
		t.Fatalf("manifest AAD swap attack was NOT rejected: err=%v", err)
	}
	// Restore original manifest2.
	_, curTag, _ := r.Remote.Get(ctx, m2Key)
	if _, err := r.Remote.CompareAndSwap(ctx, m2Key, curTag, bytes.NewReader(m2Orig)); err != nil {
		t.Fatal(err)
	}

	// 2. Event AAD swap attack: overwrite event[1] with valid ciphertext from event[0].
	evObjs, err := r.Remote.List(ctx, "events/")
	if err != nil || len(evObjs) < 2 {
		t.Fatalf("expected >= 2 events, got %d (err=%v)", len(evObjs), err)
	}
	e0RC, _, _ := r.Remote.Get(ctx, evObjs[0].Key)
	e0Bytes, _ := io.ReadAll(e0RC)
	_ = e0RC.Close()
	e1RC, e1Tag, _ := r.Remote.Get(ctx, evObjs[1].Key)
	e1Orig, _ := io.ReadAll(e1RC)
	_ = e1RC.Close()
	if _, err := r.Remote.CompareAndSwap(ctx, evObjs[1].Key, e1Tag, bytes.NewReader(e0Bytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.readEvent(ctx, r.Remote, evObjs[1].Key); err == nil || !strings.Contains(err.Error(), "decrypt") {
		t.Fatalf("event AAD swap attack was NOT rejected: err=%v", err)
	}
	_, curETag, _ := r.Remote.Get(ctx, evObjs[1].Key)
	_, _ = r.Remote.CompareAndSwap(ctx, evObjs[1].Key, curETag, bytes.NewReader(e1Orig))

	// 3. Encrypted pack tamper detected by `check --deep --remote`.
	packObjs, err := r.Remote.List(ctx, "packs/")
	if err != nil || len(packObjs) == 0 {
		t.Fatal("expected encrypted packs")
	}
	pRC, pTag, err := r.Remote.Get(ctx, packObjs[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	pBytes, _ := io.ReadAll(pRC)
	_ = pRC.Close()
	pBytes[14] ^= 0xff
	if _, err := r.Remote.CompareAndSwap(ctx, packObjs[0].Key, pTag, bytes.NewReader(pBytes)); err != nil {
		t.Fatal(err)
	}
	chk, err := r.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil {
		t.Fatal(err)
	}
	if chk.OK || len(chk.Errors) == 0 {
		t.Fatalf("check --deep --remote failed to catch tampered encrypted pack: %+v", chk)
	}
}

// TestEncryptedSparseFetchEvictRMAndClean ensures every sparse and maintenance
// operation works identically when encryption is enabled.
func TestEncryptedSparseFetchEvictRMAndClean(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")
	keyFile := filepath.Join(t.TempDir(), "alice.age")
	pub, err := furlcrypto.GenerateAgeKeyFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	isolateKeyEnv(t, keyFile)

	srcDir := t.TempDir()
	src, err := InitWithOptions(srcDir, InitOptions{
		RemoteURI:  remote,
		Encrypt:    true,
		Recipients: []string{pub},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	writeFile(t, srcDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, srcDir, "src/app.py", []byte("v1\n"))
	writeFile(t, srcDir, "weights/a.bin", bytes.Repeat([]byte("A"), 50000))
	writeFile(t, srcDir, "weights/b.bin", bytes.Repeat([]byte("B"), 50000))
	mustSnap(t, src, "seed")
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Clone with default.view -> weights stay remote.
	cloneDir := t.TempDir()
	cloned, err := Clone(ctx, remote, cloneDir, "main", view.ViewSpec{}, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cloned.Close()

	if _, err := os.Stat(filepath.Join(cloneDir, "weights/a.bin")); !os.IsNotExist(err) {
		t.Fatal("default.view should exclude weights/a.bin in encrypted clone")
	}

	// Fetch encrypted weights/a.bin, verify bytes, evict it, rm weights/b.bin remotely.
	if n, err := cloned.Fetch(ctx, "weights/a.bin", false); err != nil || n != 1 {
		t.Fatalf("encrypted fetch: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(filepath.Join(cloneDir, "weights/a.bin"))
	if err != nil || len(got) != 50000 {
		t.Fatalf("fetched encrypted blob len=%d err=%v", len(got), err)
	}
	if n, err := cloned.Evict(ctx, "weights/a.bin", false); err != nil || n != 1 {
		t.Fatalf("encrypted evict: n=%d err=%v", n, err)
	}
	if n, err := cloned.Remove(ctx, "weights/b.bin", false); err != nil || n != 1 {
		t.Fatalf("encrypted remote rm: n=%d err=%v", n, err)
	}
	mustSnap(t, cloned, "rm b.bin")
	if err := cloned.Push(ctx); err != nil {
		t.Fatal(err)
	}

	chk, err := cloned.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("encrypted check failed: %+v err=%v", chk, err)
	}

	// Unencrypted repo must reject KeyAdd / KeyRemove cleanly.
	unenc, err := Init(t.TempDir(), "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unenc.Close()
	if _, err := unenc.KeyAdd(ctx, pub, "x"); err == nil {
		t.Fatal("KeyAdd on unencrypted repo must fail")
	}
	if _, err := unenc.KeyRemove(ctx, "x", false); err == nil {
		t.Fatal("KeyRemove on unencrypted repo must fail")
	}
}
