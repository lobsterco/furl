package repo

import (
	"encoding/json"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
)

func requireJSONKeys(t *testing.T, name string, v any, present, absent []string) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	text := string(data)
	for _, key := range present {
		if !strings.Contains(text, `"`+key+`"`) {
			t.Fatalf("%s JSON missing %q: %s", name, key, text)
		}
	}
	for _, key := range absent {
		if strings.Contains(text, `"`+key+`"`) {
			t.Fatalf("%s JSON still has %q: %s", name, key, text)
		}
	}
}

func TestRepoWireJSONUsesCommitNaming(t *testing.T) {
	requireJSONKeys(t, "BranchInfo", BranchInfo{Name: "main", Commit: "abc"},
		[]string{"commit"}, []string{"snapshot"})
	requireJSONKeys(t, "TagInfo", TagInfo{Name: "v1", Commit: "abc"},
		[]string{"commit"}, []string{"snapshot"})
	requireJSONKeys(t, "StatusMerge", StatusMerge{Ref: "exp", Commit: "abc"},
		[]string{"commit"}, []string{"snapshot"})
	requireJSONKeys(t, "VerifyReport", VerifyReport{Commit: "abc", VerifyResult: furlcrypto.VerifyResult{Signed: true}},
		[]string{"commit"}, []string{"snapshot"})
	requireJSONKeys(t, "StackSyncedBranch", StackSyncedBranch{Branch: "child", ParentCommit: "abc"},
		[]string{"parent_commit"}, []string{"parent_snapshot"})
	requireJSONKeys(t, "FetchHistoryReport", FetchHistoryReport{Commits: 2},
		[]string{"commits"}, []string{"snapshots"})
	requireJSONKeys(t, "BackfillReport", BackfillReport{Commits: 2},
		[]string{"commits"}, []string{"snapshots"})
	requireJSONKeys(t, "CheckReport", CheckReport{Commits: 2},
		[]string{"commits"}, []string{"snapshots"})
	requireJSONKeys(t, "Ref", manifest.Ref{Commit: "abc"},
		[]string{"commit"}, []string{"snapshot"})
}
