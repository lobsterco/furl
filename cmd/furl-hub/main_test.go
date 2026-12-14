package main

import "testing"

func TestVerifyLocalSeedTarget(t *testing.T) {
	okCases := []struct {
		db   string
		base string
	}{
		{"postgres://furl:pw@127.0.0.1:5433/furl_hub?sslmode=disable", "https://hub.furl.dev"},
		{"postgres://furl:pw@localhost:5432/furl_hub", "http://127.0.0.1:8080"},
		{"postgres://furl:pw@postgres:5432/furl_hub", "https://hub.furl.dev:20123"},
	}
	for _, tc := range okCases {
		if err := verifyLocalSeedTarget(tc.db, tc.base); err != nil {
			t.Fatalf("expected local target (%q, %q) to pass, got %v", tc.db, tc.base, err)
		}
	}

	badCases := []struct {
		db   string
		base string
	}{
		{"postgres://furl:pw@10.0.0.5:5432/furl_hub", "https://hub.furl.dev"},
		{"postgres://furl:pw@prod-db.internal:5432/furl_hub", "https://hub.furl.dev"},
		{"postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://hub.furl.sh"},
		{"postgres://furl:pw@127.0.0.1:5433/furl_hub", "https://furl.sh"},
	}
	for _, tc := range badCases {
		if err := verifyLocalSeedTarget(tc.db, tc.base); err == nil {
			t.Fatalf("expected remote/prod target (%q, %q) to be rejected", tc.db, tc.base)
		}
	}
}
