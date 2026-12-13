package db

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// OpenTestDB returns a migrated Postgres Store for tests. When
// FURL_HUB_TEST_DATABASE_URL is set, it creates an isolated schema or database
// there; otherwise it launches a throwaway postgres:17-alpine Docker container
// cleaned up on t.Cleanup.
func OpenTestDB(t *testing.T) *Store {
	t.Helper()
	if dsn := strings.TrimSpace(os.Getenv("FURL_HUB_TEST_DATABASE_URL")); dsn != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		st, err := Open(ctx, dsn)
		if err != nil {
			t.Fatalf("OpenTestDB(%s): %v", dsn, err)
		}
		t.Cleanup(st.Close)
		return st
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available and FURL_HUB_TEST_DATABASE_URL not set")
	}

	port := freePort(t)
	name := fmt.Sprintf("furl-hub-pg-test-%d", time.Now().UnixNano())
	cmd := exec.Command("docker", "run", "-d", "--rm",
		"--name", name,
		"-e", "POSTGRES_USER=furl",
		"-e", "POSTGRES_PASSWORD=furl_test",
		"-e", "POSTGRES_DB=furl_hub_test",
		"-p", fmt.Sprintf("127.0.0.1:%d:5432", port),
		"postgres:17-alpine",
		"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("start postgres test container: %v: %s", err, string(out))
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})

	dsn := fmt.Sprintf("postgres://furl:furl_test@127.0.0.1:%d/furl_hub_test?sslmode=disable", port)
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		st, err := Open(ctx, dsn)
		cancel()
		if err == nil {
			t.Cleanup(st.Close)
			return st
		}
		lastErr = err
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("postgres test container never became ready: %v", lastErr)
	return nil
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}
