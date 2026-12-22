package repo

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

type matrixProfile struct {
	name   string
	enc    string // "none", "age", "ssh"
	signed bool
}

var coreMatrixProfiles = []matrixProfile{
	{name: "enc=none/sign=off", enc: "none", signed: false},
	{name: "enc=none/sign=on", enc: "none", signed: true},
	{name: "enc=age/sign=off", enc: "age", signed: false},
	{name: "enc=age/sign=on", enc: "age", signed: true},
	{name: "enc=ssh/sign=off", enc: "ssh", signed: false},
	{name: "enc=ssh/sign=on", enc: "ssh", signed: true},
}

// TestCoreEngineReliabilityMatrix runs the full 9-stage core engine gauntlet
// across every orthogonal combination of:
//
//	encryption: (none | age | ssh)
//	signing:    (unsigned | signed SSHSIG)
//	view:       (full client + sparse client in every cell)
//
// Uses storetest.AcquireOrLocal(t): fast on local file:// during normal runs,
// and automatically runs against ANY live FURL_TEST_STORE_URI (r2://, gs://, s3://).
func TestCoreEngineReliabilityMatrix(t *testing.T) {
	for _, prof := range coreMatrixProfiles {
		prof := prof
		t.Run(prof.name, func(t *testing.T) {
			origin := storetest.AcquireOrLocal(t)
			mirror := storetest.AcquireOrLocal(t)
			runMatrixGauntlet(t, prof, origin, mirror)
		})
	}
}

// TestCoreEngineReliabilityMatrixRustFS runs the same 6-cell orthogonal matrix
// against a real S3-protocol RustFS container (skipped when FURL_TEST_STORE_URI
// is already set to avoid duplicating a live cloud run, or when Docker is
// unavailable / FURL_SKIP_S3_EMULATOR=1).
func TestCoreEngineReliabilityMatrixRustFS(t *testing.T) {
	if strings.TrimSpace(os.Getenv("FURL_TEST_STORE_URI")) != "" {
		t.Skip("FURL_TEST_STORE_URI is set; TestCoreEngineReliabilityMatrix already covers the configured provider")
	}
	// Acquire one RustFS container and scope each cell + mirror to isolated
	// sub-prefixes under it so all 6 cells run fast against real S3 wire semantics.
	base := storetest.Acquire(t)
	ctx := context.Background()
	rawBase := storetest.Open(t, ctx, base)
	storetest.Cleanup(t, rawBase)

	for i, prof := range coreMatrixProfiles {
		prof := prof
		idx := i
		t.Run(prof.name, func(t *testing.T) {
			origin := &storetest.Provider{
				Kind:      base.Kind,
				URI:       fmt.Sprintf("%s/cell-%d-origin", base.URI, idx),
				Endpoint:  base.Endpoint,
				PathStyle: base.PathStyle,
				Region:    base.Region,
			}
			mirror := &storetest.Provider{
				Kind:      base.Kind,
				URI:       fmt.Sprintf("%s/cell-%d-mirror", base.URI, idx),
				Endpoint:  base.Endpoint,
				PathStyle: base.PathStyle,
				Region:    base.Region,
			}
			runMatrixGauntlet(t, prof, origin, mirror)
		})
	}
}

func runMatrixGauntlet(t *testing.T, prof matrixProfile, origin, mirror *storetest.Provider) {
	t.Helper()
	ctx := context.Background()

	// 1. Isolate HOME, config, encryption keys, and signing keys per matrix cell
	// while preserving cloud provider ADC/AWS credential paths so live gs:// and
	// s3:// provider runs authenticate cleanly!
	if origHome, err := os.UserHomeDir(); err == nil && origHome != "" {
		if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") == "" {
			adc := filepath.Join(origHome, ".config", "gcloud", "application_default_credentials.json")
			if _, statErr := os.Stat(adc); statErr == nil {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adc)
			}
		}
		if os.Getenv("AWS_SHARED_CREDENTIALS_FILE") == "" {
			awsCreds := filepath.Join(origHome, ".aws", "credentials")
			if _, statErr := os.Stat(awsCreds); statErr == nil {
				t.Setenv("AWS_SHARED_CREDENTIALS_FILE", awsCreds)
			}
		}
		if os.Getenv("AWS_CONFIG_FILE") == "" {
			awsCfg := filepath.Join(origHome, ".aws", "config")
			if _, statErr := os.Stat(awsCfg); statErr == nil {
				t.Setenv("AWS_CONFIG_FILE", awsCfg)
			}
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("FURL_AUTHOR", "")
	t.Setenv("FURL_AUTHOR_NAME", "")
	t.Setenv("FURL_AUTHOR_EMAIL", "")
	t.Setenv("FURL_COMMIT_SIGN", "")
	t.Setenv("FURL_SIGNING_KEY", "")
	t.Setenv("FURL_ALLOWED_SIGNERS", "")
	t.Setenv("FURL_KEY_FILE", "")
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	t.Setenv("SSH_AUTH_SOCK", "")

	if err := furlconfig.Set(furlconfig.GlobalConfigPath(), "user.name", "Matrix Tester"); err != nil {
		t.Fatal(err)
	}
	if err := furlconfig.Set(furlconfig.GlobalConfigPath(), "user.email", "matrix@furl.sh"); err != nil {
		t.Fatal(err)
	}

	var (
		encryptOn  bool
		recipients []string
		allowedSig string
	)
	switch prof.enc {
	case "none":
		encryptOn = false
	case "age":
		encryptOn = true
		ageKey := filepath.Join(t.TempDir(), "age.txt")
		pub, err := furlcrypto.GenerateAgeKeyFile(ageKey)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("FURL_KEY_FILE", ageKey)
		recipients = []string{pub}
	case "ssh":
		encryptOn = true
		encSSHDir := t.TempDir()
		pubPath, privPath := generateTestSSHKeyPair(t, encSSHDir)
		t.Setenv("FURL_KEY_FILE", privPath)
		recipients = []string{pubPath}
	default:
		t.Fatalf("unknown encryption mode %q", prof.enc)
	}

	if prof.signed {
		signSSHDir := t.TempDir()
		signPubPath, signPrivPath := generateTestSSHKeyPair(t, signSSHDir)
		pubBytes, err := os.ReadFile(signPubPath)
		if err != nil {
			t.Fatal(err)
		}
		allowedSig = "matrix@furl.sh " + strings.TrimSpace(string(pubBytes)) + "\n"
		if err := furlconfig.Set(furlconfig.GlobalConfigPath(), "user.signing_key", signPrivPath); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Alice initializes repo on `origin`, adds default sparse view, code, and multi-chunk .safetensors.
	aliceDir := t.TempDir()
	alice, err := InitWithOptions(aliceDir, InitOptions{
		RemoteURI:  origin.URI,
		Endpoint:   origin.Endpoint,
		PathStyle:  origin.PathStyle,
		Encrypt:    encryptOn,
		Recipients: recipients,
		Sign:       prof.signed,
	})
	if err != nil {
		t.Fatalf("InitWithOptions(%s): %v", prof.name, err)
	}
	defer alice.Close()

	canary := "MATRIX-SECRET-CANARY-" + strings.ReplaceAll(prof.name, "/", "-")
	writeFile(t, aliceDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n.furl/allowed_signers\n"))
	if prof.signed {
		writeFile(t, aliceDir, ".furl/allowed_signers", []byte(allowedSig))
	}
	writeFile(t, aliceDir, "src/app.py", []byte("version = 1\ncanary = \""+canary+"\"\n"))
	const weightPayload = 1536 << 10 // 1.5 MiB incompressible -> multi-chunk FastCDC
	v1Weights := buildBigSafetensors(1101, weightPayload, false)
	writeFile(t, aliceDir, "weights/model.safetensors", v1Weights)

	// 3. Enforce RequireSigned rejection when signed, commit v1, push, verify signature & zero plaintext leaks.
	if prof.signed {
		noSign := false
		if _, err := alice.CommitWithOptions(ctx, CommitOptions{Message: "unsigned must fail", Sign: &noSign}); err == nil {
			t.Fatal("expected unsigned commit to fail when Sign=true")
		}
	}
	if _, err := alice.Commit(ctx, "matrix v1", nil, false); err != nil {
		t.Fatalf("commit v1: %v", err)
	}
	if prof.signed {
		vr, err := alice.Verify(ctx, "HEAD")
		if err != nil || !vr.Valid || !vr.Trusted {
			t.Fatalf("Verify HEAD v1 = %+v err=%v", vr, err)
		}
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("push v1: %v", err)
	}
	if encryptOn {
		rawOrigin := storetest.Open(t, ctx, origin)
		for _, prefix := range []string{"packs/", "manifests/", "snapshots/"} {
			objs, err := rawOrigin.List(ctx, prefix)
			if err != nil {
				t.Fatalf("list raw %s: %v", prefix, err)
			}
			for _, o := range objs {
				rc, _, err := rawOrigin.Get(ctx, o.Key)
				if err != nil {
					t.Fatalf("get raw %s: %v", o.Key, err)
				}
				rawBytes, readErr := io.ReadAll(rc)
				_ = rc.Close()
				if readErr != nil {
					t.Fatalf("read raw %s: %v", o.Key, readErr)
				}
				if bytes.Contains(rawBytes, []byte(canary)) || bytes.Contains(rawBytes, []byte("weights/model.safetensors")) {
					t.Fatalf("PLAINTEXT LEAK in %s for %s", o.Key, prof.name)
				}
			}
		}
	}

	// 4. Clone BOTH a full client and a sparse client.
	fullDir := t.TempDir()
	fullClient, err := Clone(ctx, origin.URI, fullDir, "main", view.FullSpec(), origin.Endpoint, origin.PathStyle, false)
	if err != nil {
		t.Fatalf("full Clone: %v", err)
	}
	defer fullClient.Close()
	gotV1, err := os.ReadFile(filepath.Join(fullDir, "weights/model.safetensors"))
	if err != nil || !bytes.Equal(gotV1, v1Weights) {
		t.Fatalf("full clone v1 weights mismatch (len=%d want=%d err=%v)", len(gotV1), len(v1Weights), err)
	}

	sparseDir := t.TempDir()
	sparseClient, err := Clone(ctx, origin.URI, sparseDir, "main", view.ViewSpec{}, origin.Endpoint, origin.PathStyle, false)
	if err != nil {
		t.Fatalf("sparse Clone: %v", err)
	}
	defer sparseClient.Close()
	if _, err := os.Stat(filepath.Join(sparseDir, "weights/model.safetensors")); !os.IsNotExist(err) {
		t.Fatalf("sparse clone unexpectedly materialized weights/model.safetensors: err=%v", err)
	}

	// 5. Alice commits & pushes v2 (updated safetensors + code); sparse client runs header-only remote diff!
	v2Weights := buildBigSafetensors(2202, weightPayload, true)
	writeFile(t, aliceDir, "src/app.py", []byte("version = 2\ncanary = \""+canary+"\"\n"))
	writeFile(t, aliceDir, "weights/model.safetensors", v2Weights)
	if _, err := alice.Commit(ctx, "matrix v2 weights", nil, false); err != nil {
		t.Fatalf("commit v2: %v", err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("push v2: %v", err)
	}

	diffRep, err := sparseClient.Diff(ctx, DiffOptions{
		From:           "HEAD",
		To:             "remote/main",
		Paths:          []string{"weights/model.safetensors"},
		MaxRemoteBytes: 512 << 10,
	})
	if err != nil {
		t.Fatalf("header-only remote diff (%s): %v", prof.name, err)
	}
	if len(diffRep.Files) != 1 || diffRep.Files[0].Adapter != "safetensors" || !strings.Contains(diffRep.Files[0].Summary, "+1 -0 ~1") {
		t.Fatalf("unexpected header-only safetensors diff (%s): %+v", prof.name, diffRep.Files)
	}

	// 6. Diverged sparse merge (auto-commit with PendingOverride for unmaterialized
	// v2 weights) + state.db wipe + corrupt cache self-heal!
	writeFile(t, sparseDir, "src/sparse_only.py", []byte("from_sparse = True\n"))
	if _, err := sparseClient.Commit(ctx, "sparse local commit", nil, false); err != nil {
		t.Fatalf("sparse commit: %v", err)
	}
	mergeRep, err := sparseClient.Merge(ctx, MergeOptions{Ref: "remote/main"})
	if err != nil {
		t.Fatalf("sparse Merge remote/main: %v", err)
	}
	if !mergeRep.Committed || mergeRep.Pending {
		t.Fatalf("sparse merge should be clean and auto-commit: %+v", mergeRep)
	}
	if _, err := os.Stat(filepath.Join(sparseDir, "weights/model.safetensors")); !os.IsNotExist(err) {
		t.Fatal("sparse merge must not materialize weights/model.safetensors")
	}
	// Populate cache for src/app.py (now v2 from remote/main), then CORRUPT that
	// cache file AND wipe state.db!
	writeFile(t, sparseDir, "src/app.py", []byte("trigger-cache"))
	if _, err := sparseClient.Restore(ctx, "", []string{"src/app.py"}); err != nil {
		t.Fatalf("restore before chaos: %v", err)
	}
	appEntries, err := sparseClient.Tree(ctx, "HEAD", "src/app.py")
	if err != nil || len(appEntries) != 1 || len(appEntries[0].Chunks) == 0 {
		t.Fatalf("Tree src/app.py: %+v err=%v", appEntries, err)
	}
	corruptHash := appEntries[0].Chunks[0]
	corruptCachePath := sparseClient.Cache.Path(corruptHash)
	_ = sparseClient.Close()

	for _, rm := range []string{"state.db", "state.db-wal", "state.db-shm"} {
		_ = os.Remove(filepath.Join(sparseDir, ".furl", rm))
	}
	if err := os.MkdirAll(filepath.Dir(corruptCachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptCachePath, []byte("BIT-ROTTED-MATRIX-CHUNK"), 0o644); err != nil {
		t.Fatal(err)
	}

	sparse2, err := Open(sparseDir)
	if err != nil {
		t.Fatalf("Open sparse after state.db wipe: %v", err)
	}
	defer sparse2.Close()

	// Restore src/app.py -> must self-heal the corrupted cache entry and restore exact HEAD bytes (v2 from remote/main)!
	writeFile(t, sparseDir, "src/app.py", []byte("dirty"))
	if _, err := sparse2.Restore(ctx, "", []string{"src/app.py"}); err != nil {
		t.Fatalf("self-healing Restore after corrupt cache: %v", err)
	}
	wantAppV2 := "version = 2\ncanary = \"" + canary + "\"\n"
	gotApp, err := os.ReadFile(filepath.Join(sparseDir, "src/app.py"))
	if err != nil || string(gotApp) != wantAppV2 {
		t.Fatalf("self-healed src/app.py = %q, want %q (err=%v)", gotApp, wantAppV2, err)
	}
	if _, ok := sparse2.getVerifiedCachedChunk(corruptHash); !ok {
		t.Fatalf("expected cache entry %s to be healed after Restore", corruptHash)
	}
	// Push the already-committed merge snapshot (weights v2 carried in manifest
	// without ever materializing it locally).
	if err := sparse2.Push(ctx); err != nil {
		t.Fatalf("sparse push after wipe: %v", err)
	}
	// Fetch unmaterialized weights/model.safetensors -> must match Alice's exact v2 bytes!
	if n, err := sparse2.Fetch(ctx, "weights/model.safetensors", false); err != nil || n != 1 {
		t.Fatalf("sparse Fetch v2 weights: n=%d err=%v", n, err)
	}
	gotSparseV2, err := os.ReadFile(filepath.Join(sparseDir, "weights/model.safetensors"))
	if err != nil || !bytes.Equal(gotSparseV2, v2Weights) {
		t.Fatalf("sparse v2 weights mismatch after mid-merge wipe (len=%d want=%d err=%v)", len(gotSparseV2), len(v2Weights), err)
	}

	// 7. Full client pulls merged commit, verifies signature, restores dirty edit, forks a branch.
	if _, err := fullClient.Pull(ctx); err != nil {
		t.Fatalf("fullClient Pull: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fullDir, "src/sparse_only.py")); err != nil {
		t.Fatalf("fullClient missing merged src/sparse_only.py: %v", err)
	}
	gotFullV2, err := os.ReadFile(filepath.Join(fullDir, "weights/model.safetensors"))
	if err != nil || !bytes.Equal(gotFullV2, v2Weights) {
		t.Fatalf("fullClient v2 weights mismatch (len=%d want=%d err=%v)", len(gotFullV2), len(v2Weights), err)
	}
	if prof.signed {
		vr, err := fullClient.Verify(ctx, "HEAD")
		if err != nil || !vr.Valid || !vr.Trusted {
			t.Fatalf("fullClient Verify merged HEAD = %+v err=%v", vr, err)
		}
	}
	writeFile(t, fullDir, "src/sparse_only.py", []byte("temp-dirty\n"))
	if _, err := fullClient.Restore(ctx, "", []string{"src/sparse_only.py"}); err != nil {
		t.Fatalf("fullClient Restore: %v", err)
	}
	gotRestored, err := os.ReadFile(filepath.Join(fullDir, "src/sparse_only.py"))
	if err != nil || string(gotRestored) != "from_sparse = True\n" {
		t.Fatalf("fullClient restored src/sparse_only.py = %q err=%v", gotRestored, err)
	}
	if _, err := fullClient.Fork(ctx, "exp-matrix", "", "", false, view.FullSpec()); err != nil {
		t.Fatalf("fullClient Fork: %v", err)
	}

	// 8. Cross-remote mirror (`remote add mirror && push mirror`) + fresh clone from `mirror`!
	if err := fullClient.AddRemote(ctx, "mirror", workspace.RemoteConfig{
		URI:       mirror.URI,
		Endpoint:  mirror.Endpoint,
		PathStyle: mirror.PathStyle,
	}, false); err != nil {
		t.Fatalf("AddRemote mirror: %v", err)
	}
	if err := fullClient.PushTo(ctx, "mirror"); err != nil {
		t.Fatalf("PushTo mirror: %v", err)
	}
	mirrorCloneDir := t.TempDir()
	mirrorClone, err := Clone(ctx, mirror.URI, mirrorCloneDir, "main", view.FullSpec(), mirror.Endpoint, mirror.PathStyle, false)
	if err != nil {
		t.Fatalf("Clone from mirror: %v", err)
	}
	defer mirrorClone.Close()
	gotMirrorV2, err := os.ReadFile(filepath.Join(mirrorCloneDir, "weights/model.safetensors"))
	if err != nil || !bytes.Equal(gotMirrorV2, v2Weights) {
		t.Fatalf("mirror clone weights mismatch (len=%d want=%d err=%v)", len(gotMirrorV2), len(v2Weights), err)
	}
	if prof.signed {
		vr, err := mirrorClone.Verify(ctx, "HEAD")
		if err != nil || !vr.Valid || !vr.Trusted {
			t.Fatalf("mirrorClone Verify HEAD = %+v err=%v", vr, err)
		}
	}
	mirrorCheck, err := fullClient.Check(ctx, CheckOptions{RemoteName: "mirror", Deep: true})
	if err != nil || !mirrorCheck.OK {
		t.Fatalf("mirror deep Check failed: rep=%+v err=%v", mirrorCheck, err)
	}

	// 9. Watch events, remote GC dry-run, and origin deep integrity check!
	evs, _, err := fullClient.PollEvents(ctx, WatchOptions{})
	if err != nil || len(evs) < 3 {
		t.Fatalf("PollEvents origin = %d err=%v (want >= 3)", len(evs), err)
	}
	if _, err := fullClient.Clean(ctx, CleanOptions{Remote: true, DryRun: true, OlderThan: 0}); err != nil {
		t.Fatalf("Clean remote dry-run: %v", err)
	}
	originCheck, err := fullClient.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !originCheck.OK {
		t.Fatalf("origin deep Check failed: rep=%+v err=%v", originCheck, err)
	}
}
