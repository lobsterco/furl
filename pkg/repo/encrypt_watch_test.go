package repo

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
	"golang.org/x/crypto/ssh"
)

func generateTestSSHKeyPair(t *testing.T, dir string) (pubPath, privPath string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPath = filepath.Join(dir, "id_ed25519.pub")
	privPath = filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(pubPath, ssh.MarshalAuthorizedKey(sshPub), 0o644); err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "test-ssh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	return pubPath, privPath
}

// TestEncryptedRepoAgeAndSSHCollaboratorEndToEnd exercises full envelope
// encryption over a real remote (RustFS by default, or GCS/S3/R2):
// - Alice initializes with an age key, commits sensitive data/filenames, pushes.
// - Raw bucket bytes contain ZERO plaintext filenames, payloads, or messages.
// - Unauthorized Bob is rejected with ErrNoMatchingKey.
// - Alice adds Bob's SSH Ed25519 public key (zero re-encryption).
// - Bob clones with his SSH private key, decrypts, edits, commits, pushes.
// - Alice watches encrypted push events, pulls Bob's edit, and passes deep check.
func TestEncryptedRepoAgeAndSSHCollaboratorEndToEnd(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	keyDir := t.TempDir()
	aliceKeyPath := filepath.Join(keyDir, "alice.age.txt")
	alicePub, err := furlcrypto.GenerateAgeKeyFile(aliceKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	bobPubPath, bobPrivPath := generateTestSSHKeyPair(t, keyDir)
	strangerKeyPath := filepath.Join(keyDir, "stranger.age.txt")
	if _, err := furlcrypto.GenerateAgeKeyFile(strangerKeyPath); err != nil {
		t.Fatal(err)
	}

	// Isolate identity discovery strictly to FURL_KEY_FILE while keeping GCS ADC
	// reachable when running against a real gs:// test bucket.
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
	t.Setenv("FURL_KEY_FILE", aliceKeyPath)

	aliceDir := t.TempDir()
	alice, err := InitWithOptions(aliceDir, InitOptions{
		RemoteURI:  p.URI,
		Endpoint:   p.Endpoint,
		PathStyle:  p.PathStyle,
		Encrypt:    true,
		Recipients: []string{alicePub},
	})
	if err != nil {
		t.Fatalf("encrypted init: %v", err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "secret/patient_ids.csv", []byte("patient_id,name\n42,CONFIDENTIAL-SECRET-PAYLOAD\n"))
	if _, err := alice.Commit(ctx, "super-secret-commit-message", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("encrypted push: %v", err)
	}

	// Audit raw remote bucket bytes: NO filename, payload, or message may leak!
	for _, prefix := range []string{"chunks/packs/", "chunks/indexes/", "history/packs/", "history/indexes/", "events/"} {
		objs, err := raw.List(ctx, prefix)
		if err != nil {
			t.Fatal(err)
		}
		if len(objs) == 0 {
			t.Fatalf("expected encrypted objects under %s", prefix)
		}
		for _, obj := range objs {
			rc, _, err := raw.Get(ctx, obj.Key)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(rc)
			_ = rc.Close()
			for _, secret := range []string{"patient_ids.csv", "CONFIDENTIAL-SECRET-PAYLOAD", "super-secret-commit-message"} {
				if bytes.Contains(b, []byte(secret)) {
					t.Fatalf("PLAINTEXT LEAK: %q found inside remote object %s", secret, obj.Key)
				}
			}
		}
	}

	// Unauthorized stranger cannot clone.
	t.Setenv("FURL_KEY_FILE", strangerKeyPath)
	if _, err := Clone(ctx, p.URI, t.TempDir(), "main", view.FullSpec(), p.Endpoint, p.PathStyle, false); !errors.Is(err, furlcrypto.ErrNoMatchingKey) {
		t.Fatalf("stranger clone: want ErrNoMatchingKey, got %v", err)
	}

	// Alice adds Bob's SSH public key (instant envelope wrap, zero re-encryption).
	t.Setenv("FURL_KEY_FILE", aliceKeyPath)
	bobKF, err := alice.KeyAdd(ctx, bobPubPath, "bob-ssh")
	if err != nil {
		t.Fatalf("KeyAdd bob ssh: %v", err)
	}

	// Bob clones using his SSH private key!
	t.Setenv("FURL_KEY_FILE", bobPrivPath)
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatalf("bob ssh clone: %v", err)
	}
	defer bob.Close()

	got, err := os.ReadFile(filepath.Join(bobDir, "secret/patient_ids.csv"))
	if err != nil || !strings.Contains(string(got), "CONFIDENTIAL-SECRET-PAYLOAD") {
		t.Fatalf("bob decrypted content = %q err=%v", got, err)
	}

	// Bob commits and pushes an update.
	writeFile(t, bobDir, "secret/patient_ids.csv", []byte("patient_id,name\n42,UPDATED-BY-BOB\n"))
	if _, err := bob.Commit(ctx, "bob encrypted edit", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := bob.Push(ctx); err != nil {
		t.Fatalf("bob push: %v", err)
	}

	// Alice polls encrypted push events, pulls Bob's edit, and runs deep remote check.
	t.Setenv("FURL_KEY_FILE", aliceKeyPath)
	events, _, err := alice.PollEvents(ctx, WatchOptions{})
	if err != nil {
		t.Fatalf("alice PollEvents: %v", err)
	}
	if len(events) < 2 || events[len(events)-1].Message != "bob encrypted edit" {
		t.Fatalf("expected Bob's decrypted push event, got %+v", events)
	}
	if _, err := alice.Pull(ctx); err != nil {
		t.Fatalf("alice pull: %v", err)
	}
	gotAlice, err := os.ReadFile(filepath.Join(aliceDir, "secret/patient_ids.csv"))
	if err != nil || !strings.Contains(string(gotAlice), "UPDATED-BY-BOB") {
		t.Fatalf("alice after pull = %q err=%v", gotAlice, err)
	}
	chk, err := alice.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("encrypted remote deep check failed: rep=%+v err=%v", chk, err)
	}

	// Key removal: Bob can be removed; Alice (last key) cannot without --force.
	if _, err := alice.KeyRemove(ctx, bobKF.ID, false); err != nil {
		t.Fatalf("KeyRemove bob: %v", err)
	}
	keys, err := alice.KeyList(ctx)
	if err != nil || len(keys) != 1 {
		t.Fatalf("expected 1 key remaining, got %+v", keys)
	}
	if _, err := alice.KeyRemove(ctx, keys[0].ID, false); err == nil {
		t.Fatal("KeyRemove must refuse deleting the last remaining key without --force")
	}
}

// TestWatchWatermarkAndClockSkewLookback proves that watermarked polling:
//  1. Delivers each push event exactly once across restarts (persisted cursor).
//  2. Catches an event written by a clock-skewed client (timestamp slightly
//     behind the watermark) without re-delivering already-seen events.
func TestWatchWatermarkAndClockSkewLookback(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	dir := t.TempDir()
	r, err := Init(dir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	cursorFile := filepath.Join(t.TempDir(), "watch.cursor.json")

	writeFile(t, dir, "a.txt", []byte("one\n"))
	mustCommit(t, r, "push one")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	writeFile(t, dir, "a.txt", []byte("two\n"))
	mustCommit(t, r, "push two")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}

	ev1, cur1, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile})
	if err != nil {
		t.Fatal(err)
	}
	if len(ev1) != 2 || ev1[0].Message != "push one" || ev1[1].Message != "push two" {
		t.Fatalf("first poll = %+v", ev1)
	}

	// Second poll immediately returns 0 events (no duplicates).
	ev2, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile})
	if err != nil || len(ev2) != 0 {
		t.Fatalf("second poll want 0 events, got %+v (err=%v)", ev2, err)
	}

	// Inject a clock-skewed event stamped 5 seconds BEFORE the current watermark
	// (simulating a teammate's laptop clock running 5s behind).
	wmTime, ok := parseEventTime(cur1.Watermark)
	if !ok {
		t.Fatalf("bad watermark %q", cur1.Watermark)
	}
	skewedTS := wmTime.Add(-5 * time.Second)
	skewed := Event{
		Version:   1,
		ID:        newEventID(skewedTS),
		Type:      "push",
		Branch:    "skewed-branch",
		After:     r.Info.Head,
		Author:    "slow-clock",
		Message:   "late-arriving skewed push",
		Timestamp: skewedTS,
	}
	if err := r.writeEvent(ctx, r.Remote, skewed); err != nil {
		t.Fatal(err)
	}

	// Next poll MUST catch the skewed event and NOT re-deliver push one or push two!
	ev3, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile})
	if err != nil {
		t.Fatal(err)
	}
	if len(ev3) != 1 || ev3[0].ID != skewed.ID || ev3[0].Message != "late-arriving skewed push" {
		t.Fatalf("clock-skew poll want [skewed], got %+v", ev3)
	}

	// Subsequent poll returns 0 again.
	ev4, _, err := r.PollEvents(ctx, WatchOptions{CursorFile: cursorFile})
	if err != nil || len(ev4) != 0 {
		t.Fatalf("post-skew poll want 0 events, got %+v (err=%v)", ev4, err)
	}
}
