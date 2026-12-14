package main

import "testing"

func TestVerifyLocalSeedTarget(t *testing.T) {
	okCases := []struct {
		name     string
		db       string
		base     string
		storage  string
		endpoint string
		kService string
	}{
		{"local-rustfs", "postgres://furl:pw@127.0.0.1:5433/furl_hub?sslmode=disable", "https://hub.furl.dev", "s3://furl-hub-dev", "http://127.0.0.1:9000", ""},
		{"local-file-store", "postgres://furl:pw@localhost:5432/furl_hub", "http://127.0.0.1:8080", "file:///tmp/furl-hub", "", ""},
		{"docker-compose-hosts", "postgres://furl:pw@postgres:5432/furl_hub", "https://hub.furl.dev:20123", "s3://furl-hub-dev", "http://rustfs:9000", ""},
		{"libpq-local-kv", "host=127.0.0.1 port=5433 user=furl dbname=furl_hub", "https://hub.furl.dev", "file:///tmp/blobs", "", ""},
	}
	for _, tc := range okCases {
		if err := verifyLocalSeedTarget(tc.db, tc.base, tc.storage, tc.endpoint, tc.kService); err != nil {
			t.Fatalf("%s: expected local target to pass, got %v", tc.name, err)
		}
	}

	badCases := []struct {
		name     string
		db       string
		base     string
		storage  string
		endpoint string
		kService string
	}{
		{"remote-db-ip", "postgres://furl:pw@10.0.0.5:5432/furl_hub", "https://hub.furl.dev", "file:///tmp/blobs", "", ""},
		{"remote-db-hostname", "postgres://furl:pw@prod-db.internal:5432/furl_hub", "https://hub.furl.dev", "file:///tmp/blobs", "", ""},
		{"libpq-remote-kv", "host=prod-db.internal port=5432 user=furl dbname=furl_hub", "https://hub.furl.dev", "file:///tmp/blobs", "", ""},
		{"cloud-sql-socket", "postgres://furl:pw@/furl_hub?host=/cloudsql/proj:us-central1:prod", "https://hub.furl.dev", "file:///tmp/blobs", "", ""},
		{"query-host-override", "postgres://furl:pw@localhost/furl_hub?host=prod-db.internal", "https://hub.furl.dev", "file:///tmp/blobs", "", ""},
		{"unparseable-db", "://bad-dsn", "https://hub.furl.dev", "file:///tmp/blobs", "", ""},
		{"prod-hub-url", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://hub.furl.sh", "file:///tmp/blobs", "", ""},
		{"prod-apex-trailing-dot", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://furl.sh.", "file:///tmp/blobs", "", ""},
		{"prod-subdomain", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://staging.furl.sh", "file:///tmp/blobs", "", ""},
		{"schemeless-base-url", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "hub.furl.sh", "file:///tmp/blobs", "", ""},
		{"cloud-run-env", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://hub.furl.dev", "file:///tmp/blobs", "", "furl-hub"},
		{"cloud-r2-no-endpoint", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://hub.furl.dev", "r2://prod-bucket", "", ""},
		{"cloud-gcs-no-endpoint", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://hub.furl.dev", "gs://prod-bucket", "", ""},
		{"remote-s3-endpoint", "postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://hub.furl.dev", "s3://prod-bucket", "https://s3.us-east-1.amazonaws.com", ""},
	}
	for _, tc := range badCases {
		if err := verifyLocalSeedTarget(tc.db, tc.base, tc.storage, tc.endpoint, tc.kService); err == nil {
			t.Fatalf("%s: expected remote/prod target to be rejected", tc.name)
		}
	}
}
