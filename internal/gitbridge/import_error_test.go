package gitbridge

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
)

type snapshotErrStore struct {
	store.Store
	err error
}

func (s snapshotErrStore) Get(_ context.Context, key string) (io.ReadCloser, string, error) {
	if strings.HasPrefix(key, "commits/") {
		return nil, "", s.err
	}
	return nil, "", store.ErrNotFound
}

func TestFetchSnapshotsSurfacesNonNotFoundErrors(t *testing.T) {
	ctx := context.Background()
	ix := &existingGitIndex{ctx: ctx, content: snapshotErrStore{err: errors.New("corrupt history index")}}
	err := ix.fetchSnapshots([]string{strings.Repeat("a", 64)})
	if err == nil || !strings.Contains(err.Error(), "read existing snapshot") {
		t.Fatalf("fetchSnapshots error = %v, want read error surfaced", err)
	}
	// A genuinely missing (dangling) snapshot remains tolerated.
	ix2 := &existingGitIndex{ctx: ctx, content: snapshotErrStore{err: store.ErrNotFound}}
	if err := ix2.fetchSnapshots([]string{strings.Repeat("b", 64)}); err != nil {
		t.Fatalf("fetchSnapshots ErrNotFound = %v, want nil", err)
	}
}
