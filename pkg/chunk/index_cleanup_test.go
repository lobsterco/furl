package chunk

import (
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
)

func TestSupersededIndexKeys(t *testing.T) {
	now := time.Now().UTC()
	infos := []store.ObjectInfo{
		{Key: "chunks/indexes/c-old.idx", LastModified: now.Add(-2 * time.Hour)},
		{Key: "chunks/indexes/c-new.idx", LastModified: now.Add(-10 * time.Minute)},
		{Key: "chunks/indexes/f-old.idx", LastModified: now.Add(-1 * time.Hour)},
		{Key: "chunks/indexes/f-mid.idx", LastModified: now.Add(-9 * time.Minute)},
		{Key: "chunks/indexes/f-new.idx", LastModified: now.Add(-1 * time.Minute)},
	}
	got := SupersededIndexKeys(infos, 5*time.Minute)
	want := []string{
		"chunks/indexes/c-old.idx",
		"chunks/indexes/f-old.idx",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("SupersededIndexKeys = %v, want %v", got, want)
	}
	if got := SupersededIndexKeys(infos[2:], 5*time.Minute); got != nil {
		t.Fatalf("SupersededIndexKeys without compacted index = %v, want nil", got)
	}
}
