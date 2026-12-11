package store

import (
	"context"
	"errors"
	"os"
	"testing"
)

func runPluginStoreContract(t *testing.T, st PluginStore) {
	t.Helper()
	ctx := context.Background()

	if err := st.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}

	all, err := st.List(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) < 10 {
		t.Fatalf("expected seeded catalog >= 10 plugins, got %d", len(all))
	}

	// Extension filter.
	pq, err := st.List(ctx, ListFilter{Extension: ".parquet"})
	if err != nil || len(pq) != 1 || pq[0].Slug != "parquet" {
		t.Fatalf("filter .parquet = %+v err=%v", pq, err)
	}

	// Origin + category filter, plus unknown origin returns 0 rows consistently.
	mlComm, err := st.List(ctx, ListFilter{Origin: "community", Category: "ml"})
	if err != nil || len(mlComm) < 2 {
		t.Fatalf("filter community+ml = %+v err=%v", mlComm, err)
	}
	unk, err := st.List(ctx, ListFilter{Origin: "bogus"})
	if err != nil || len(unk) != 0 {
		t.Fatalf("unknown origin want 0 rows, got %d (err=%v)", len(unk), err)
	}

	// Full-text query match + literal '%' must NOT act as a wildcard matching all rows.
	qRes, err := st.List(ctx, ListFilter{Query: "safetensors"})
	if err != nil || len(qRes) == 0 || qRes[0].Slug != "safetensors" {
		t.Fatalf("query safetensors = %+v err=%v", qRes, err)
	}
	pctRes, err := st.List(ctx, ListFilter{Query: "%"})
	if err != nil || len(pctRes) != 0 {
		t.Fatalf("literal %% query must not match rows as wildcard, got %d (err=%v)", len(pctRes), err)
	}

	// Create a new plugin, verify duplicate rejection, and clean up so repeated runs stay green.
	_ = st.Delete(ctx, "hdf5")
	t.Cleanup(func() {
		if err := st.Delete(context.Background(), "hdf5"); err != nil {
			t.Errorf("cleanup delete hdf5: %v", err)
		}
	})

	created, err := st.Create(ctx, Plugin{
		Name:       "furl-diff-hdf5",
		Summary:    "Group hierarchy, dataset shapes, and dtype diffs for HDF5 archives.",
		Author:     "tester",
		RepoURL:    "https://github.com/tester/furl-diff-hdf5",
		Category:   "ml",
		Extensions: []string{"h5", ".hdf5"},
	})
	if err != nil {
		t.Fatalf("create plugin: %v", err)
	}
	if created.Slug != "hdf5" || len(created.Extensions) != 2 || created.Extensions[0] != ".h5" {
		t.Fatalf("normalized plugin = %+v", created)
	}
	if _, err := st.Create(ctx, Plugin{
		Name:       "furl-diff-hdf5",
		Summary:    "Duplicate plugin summary here.",
		Author:     "tester",
		Extensions: []string{".h5"},
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate create want ErrAlreadyExists, got %v", err)
	}

	// Get by slug & missing slug.
	got, err := st.Get(ctx, "hdf5")
	if err != nil || got.Name != "furl-diff-hdf5" {
		t.Fatalf("get hdf5 = %+v err=%v", got, err)
	}
	if _, err := st.Get(ctx, "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing want ErrNotFound, got %v", err)
	}
}

func TestMemoryStoreContract(t *testing.T) {
	st := NewMemoryStore()
	t.Cleanup(st.Close)
	runPluginStoreContract(t, st)
}

func TestPostgresStoreContract(t *testing.T) {
	dbURL := os.Getenv("FURL_WEB_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("set FURL_WEB_TEST_DATABASE_URL to run live PostgreSQL store contract")
	}
	st, err := NewPostgresStore(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("NewPostgresStore: %v", err)
	}
	t.Cleanup(st.Close)
	runPluginStoreContract(t, st)
}
