// Package storetest supplies a real object-store backend for integration
// tests. The same suite runs against:
//
//   - a throwaway RustFS container (the default, when Docker is available), or
//   - whatever FURL_TEST_STORE_URI points at: AWS S3, Google Cloud Storage,
//     Cloudflare R2, MinIO, or another S3-compatible endpoint.
//
// Every test gets a unique prefix under that root and cleans up after itself,
// so one bucket can host concurrent runs.
package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/lobsterco/furl/internal/store"
)

// DefaultImage is the pinned emulator image. Bump deliberately and re-run the
// store contract suite.
const DefaultImage = "rustfs/rustfs:1.0.3"

// Provider is a reachable store root plus the settings needed to open it.
type Provider struct {
	Kind      string // uri scheme: s3, r2, gs, file
	URI       string // store root, already scoped to a unique test prefix
	Endpoint  string
	PathStyle bool
	Region    string
	DataDir   string // populated for the local emulator
}

func randomSuffix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return "furl-test-" + hex.EncodeToString(b[:])
}

func trimWS(s string) string { return strings.Trim(s, " \t\r\n\v\f") }

// Acquire returns a scoped store root. It uses FURL_TEST_STORE_URI when set and
// otherwise starts the RustFS container, skipping when Docker is unavailable.
func Acquire(t testing.TB) *Provider {
	t.Helper()

	if raw := trimWS(os.Getenv("FURL_TEST_STORE_URI")); raw != "" {
		base := strings.TrimSuffix(raw, "/")
		u, err := url.Parse(base)
		if err != nil {
			t.Fatalf("FURL_TEST_STORE_URI is not a URI: %v", err)
		}
		if u.Scheme == "" {
			t.Fatalf("FURL_TEST_STORE_URI needs a scheme (s3://, r2://, gs://, file://)")
		}
		return &Provider{
			Kind:      u.Scheme,
			URI:       base + "/" + randomSuffix(),
			Endpoint:  firstNonEmpty(os.Getenv("FURL_TEST_STORE_ENDPOINT"), os.Getenv("FURL_TEST_S3_ENDPOINT")),
			PathStyle: os.Getenv("FURL_TEST_S3_PATH_STYLE") == "1",
			Region:    firstNonEmpty(os.Getenv("FURL_TEST_STORE_REGION"), os.Getenv("AWS_REGION"), "us-east-1"),
		}
	}

	return startRustFS(t)
}

// AcquireOrLocal returns the configured FURL_TEST_STORE_URI provider (and
// registers automatic Cleanup) when set, or a fast local file:// temp store
// otherwise. Use this for tests that should stay sub-second during normal
// `go test ./...` runs while still participating in full cloud-provider runs
// against R2, S3, or GCS.
func AcquireOrLocal(t testing.TB) *Provider {
	t.Helper()
	if trimWS(os.Getenv("FURL_TEST_STORE_URI")) != "" {
		p := Acquire(t)
		Cleanup(t, Open(t, context.Background(), p))
		return p
	}
	return &Provider{
		Kind: "file",
		URI:  "file://" + t.TempDir(),
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := trimWS(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func startRustFS(t testing.TB) *Provider {
	t.Helper()
	if os.Getenv("FURL_SKIP_S3_EMULATOR") != "" {
		t.Skip("FURL_SKIP_S3_EMULATOR is set and FURL_TEST_STORE_URI is empty")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker is not installed; set FURL_TEST_STORE_URI to use a real provider")
	}
	if err := exec.Command(docker, "info", "--format", "{{.ServerVersion}}").Run(); err != nil {
		t.Skip("docker daemon is not running; set FURL_TEST_STORE_URI to use a real provider")
	}
	image := firstNonEmpty(os.Getenv("FURL_S3_EMULATOR_IMAGE"), DefaultImage)
	if err := exec.Command(docker, "image", "inspect", image).Run(); err != nil {
		t.Skipf("emulator image %s is not present; run `docker pull %s`", image, image)
	}

	dataDir := t.TempDir()
	// Make dataDir writable across container UIDs and run the emulator under
	// the host UID:GID so Linux bind-mounts work cleanly without root or
	// teardown permission errors.
	_ = os.Chmod(dataDir, 0o777)
	accessKey := "furltest"
	secretKey := "furltestsecret"
	bucket := "furl-test"

	args := []string{
		"run", "-d", "--rm",
		"-p", "127.0.0.1:0:9000",
		"-v", dataDir + ":/data",
		"-e", "RUSTFS_ACCESS_KEY=" + accessKey,
		"-e", "RUSTFS_SECRET_KEY=" + secretKey,
	}
	if uid, gid := os.Getuid(), os.Getgid(); uid >= 0 && gid >= 0 {
		args = append(args, "--user", fmt.Sprintf("%d:%d", uid, gid))
	}
	args = append(args, image)

	out, err := exec.Command(docker, args...).CombinedOutput()
	if err != nil {
		t.Skipf("could not start emulator: %v (%s)", err, trimWS(string(out)))
	}
	containerID := trimWS(string(out))
	t.Cleanup(func() { _ = exec.Command(docker, "rm", "-f", containerID).Run() })

	portOut, err := exec.Command(docker, "port", containerID, "9000/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("resolve emulator port: %v (%s)", err, trimWS(string(portOut)))
	}
	hostPort := trimWS(strings.Split(trimWS(string(portOut)), "\n")[0])
	if i := strings.LastIndex(hostPort, ":"); i >= 0 {
		hostPort = hostPort[i+1:]
	}

	t.Setenv("AWS_ACCESS_KEY_ID", accessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secretKey)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_PROFILE", "")

	p := &Provider{
		Kind:      "s3",
		URI:       fmt.Sprintf("s3://%s/%s", bucket, randomSuffix()),
		Endpoint:  "http://127.0.0.1:" + hostPort,
		PathStyle: true,
		Region:    "us-east-1",
		DataDir:   dataDir,
	}
	waitReadyS3(t, p)
	createBucket(t, p, bucket)
	return p
}

func waitReadyS3(t testing.TB, p *Provider) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(p.Region))
		if err == nil {
			client := s3.NewFromConfig(cfg, func(o *s3.Options) {
				o.BaseEndpoint = aws.String(p.Endpoint)
				o.UsePathStyle = true
				o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
				o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
			})
			_, err = client.ListBuckets(ctx, &s3.ListBucketsInput{})
		}
		cancel()
		if err == nil {
			return
		}
		lastErr = err
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("emulator at %s did not become ready: %v", p.Endpoint, lastErr)
}

func createBucket(t testing.TB, p *Provider, bucket string) {
	t.Helper()
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(p.Region))
	if err != nil {
		t.Fatalf("load aws config: %v", err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(p.Endpoint)
		o.UsePathStyle = true
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	for attempt := 0; attempt < 4; attempt++ {
		_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
		if err == nil || strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") || strings.Contains(err.Error(), "BucketAlreadyExists") {
			return
		}
		time.Sleep(time.Duration(attempt+1) * 250 * time.Millisecond)
	}
	t.Fatalf("create bucket %s: %v", bucket, err)
}

// Open builds a store for the provider, dispatching on the URI scheme.
func Open(t testing.TB, ctx context.Context, p *Provider) store.Store {
	t.Helper()
	var (
		st  store.Store
		err error
	)
	switch p.Kind {
	case "s3":
		st, err = store.NewS3(ctx, p.URI, p.Endpoint, p.PathStyle)
	case "r2":
		st, err = store.NewR2(ctx, p.URI, p.Endpoint)
	case "gs":
		st, err = store.NewGCS(ctx, p.URI, p.Endpoint)
	case "file":
		st, err = store.NewLocalFS(strings.TrimPrefix(p.URI, "file://"))
	default:
		st, err = store.NewLocalFS(p.URI)
	}
	if err != nil {
		t.Fatalf("open %s store: %v", p.Kind, err)
	}
	return st
}

// Cleanup registers a best-effort teardown that deletes everything the test
// wrote under its scoped root. A failure is logged rather than obscuring the
// test result. Register it right after Open.
func Cleanup(t testing.TB, st store.Store) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		infos, err := st.List(ctx, "")
		if err != nil {
			t.Logf("cleanup list failed: %v", err)
			return
		}
		for i := len(infos) - 1; i >= 0; i-- {
			if err := st.Delete(ctx, infos[i].Key); err != nil {
				t.Logf("cleanup delete %s failed: %v", infos[i].Key, err)
			}
		}
	})
}

// HasData reports whether the local emulator wrote anything to its data dir.
func (p *Provider) HasData() bool {
	if p.DataDir == "" {
		return false
	}
	entries, err := os.ReadDir(p.DataDir)
	return err == nil && len(entries) > 0
}
