package gitbridge

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
)

type commitErrStore struct {
	store.Store
	err error
}

func (s commitErrStore) Get(_ context.Context, key string) (io.ReadCloser, string, error) {
	if strings.HasPrefix(key, "commits/") {
		return nil, "", s.err
	}
	return nil, "", store.ErrNotFound
}

func TestFetchCommitsSurfacesNonNotFoundErrors(t *testing.T) {
	ctx := context.Background()
	ix := &existingGitIndex{ctx: ctx, content: commitErrStore{err: errors.New("corrupt history index")}}
	err := ix.fetchCommits([]string{strings.Repeat("a", 64)})
	if err == nil || !strings.Contains(err.Error(), "read existing commit") {
		t.Fatalf("fetchCommits error = %v, want read error surfaced", err)
	}
	// A genuinely missing (dangling) commit remains tolerated.
	ix2 := &existingGitIndex{ctx: ctx, content: commitErrStore{err: store.ErrNotFound}}
	if err := ix2.fetchCommits([]string{strings.Repeat("b", 64)}); err != nil {
		t.Fatalf("fetchCommits ErrNotFound = %v, want nil", err)
	}
}
