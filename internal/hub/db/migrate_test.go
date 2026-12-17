package db

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestConnectDoesNotMigrateAndCheckSchemaValidatesState(t *testing.T) {
	if strings.TrimSpace(os.Getenv("FURL_HUB_TEST_DATABASE_URL")) != "" {
		t.Skip("requires a fresh unmigrated Postgres instance")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}

	port := freePort(t)
	name := fmt.Sprintf("furl-hub-pg-nomigrate-%d", time.Now().UnixNano())
	cmd := exec.Command("docker", "run", "-d", "--rm",
		"--name", name,
		"-e", "POSTGRES_USER=furl",
		"-e", "POSTGRES_PASSWORD=furl_test",
		"-e", "POSTGRES_DB=furl_hub_test",
		"-p", fmt.Sprintf("127.0.0.1:%d:5432", port),
		"postgres:17-alpine",
		"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start postgres test container: %v: %s", err, string(out))
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})

	dsn := fmt.Sprintf("postgres://furl:furl_test@127.0.0.1:%d/furl_hub_test?sslmode=disable", port)
	var st *Store
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var err error
		st, err = Connect(ctx, dsn)
		cancel()
		if err == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if st == nil {
		t.Fatal("postgres test container never became ready for Connect")
	}
	t.Cleanup(st.Close)

	ctx := context.Background()

	// 1. Connect + CheckSchema on empty DB MUST fail with actionable hint and perform ZERO DDL.
	if err := st.CheckSchema(ctx); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("CheckSchema on empty DB = %v, want 'not initialized' error", err)
	}
	var versionTableExists bool
	if err := st.pool.QueryRow(ctx, `SELECT to_regclass('goose_db_version') IS NOT NULL`).Scan(&versionTableExists); err != nil {
		t.Fatalf("check goose_db_version existence: %v", err)
	}
	if versionTableExists {
		t.Fatal("Connect + CheckSchema unexpectedly created goose_db_version table")
	}

	// 2. Explicit Migrate applies all embedded versions, after which CheckSchema passes.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := st.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema after Migrate: %v", err)
	}

	// 3. Newer applied version in DB (rolling deploy / rollback) is tolerated cleanly.
	if _, err := st.pool.Exec(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES (9999, true)`); err != nil {
		t.Fatalf("insert synthetic future version: %v", err)
	}
	if err := st.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema with newer version in DB: %v", err)
	}

	// 4. Missing required embedded version is rejected with pending migration count.
	versions, err := embeddedMigrationVersions()
	if err != nil || len(versions) == 0 {
		t.Fatalf("embeddedMigrationVersions = (%v, %v)", versions, err)
	}
	latest := versions[len(versions)-1]
	if _, err := st.pool.Exec(ctx, `DELETE FROM goose_db_version WHERE version_id = $1`, latest); err != nil {
		t.Fatalf("delete latest version row: %v", err)
	}
	if err := st.CheckSchema(ctx); err == nil || !strings.Contains(err.Error(), "pending schema migration") {
		t.Fatalf("CheckSchema with missing version = %v, want pending schema migration error", err)
	}
}
