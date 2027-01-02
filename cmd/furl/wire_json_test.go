package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCLIWireJSONUsesCommitNaming(t *testing.T) {
	cases := []struct {
		name    string
		v       any
		present []string
		absent  []string
	}{
		{
			"prRecord",
			prRecord{HeadCommit: "h", BaseCommit: "b", MergedCommit: "m"},
			[]string{"head_commit", "base_commit", "merged_commit"},
			[]string{"head_snapshot", "base_snapshot", "merged_snapshot"},
		},
		{
			"prViewRecord",
			prViewRecord{HeadCommit: "h", BaseCommit: "b", MergedCommit: "m"},
			[]string{"head_commit", "base_commit", "merged_commit"},
			[]string{"head_snapshot", "base_snapshot", "merged_snapshot"},
		},
		{
			"prReviewRecord",
			prReviewRecord{CommitHash: "c"},
			[]string{"commit_hash"},
			[]string{"snapshot_hash"},
		},
		{
			"hubBranchRecord",
			hubBranchRecord{Name: "main", Commit: "c"},
			[]string{"commit"},
			[]string{"snapshot"},
		},
	}
	for _, tc := range cases {
		data, err := json.Marshal(tc.v)
		if err != nil {
			t.Fatalf("marshal %s: %v", tc.name, err)
		}
		text := string(data)
		for _, key := range tc.present {
			if !strings.Contains(text, `"`+key+`"`) {
				t.Fatalf("%s JSON missing %q: %s", tc.name, key, text)
			}
		}
		for _, key := range tc.absent {
			if strings.Contains(text, `"`+key+`"`) {
				t.Fatalf("%s JSON still has %q: %s", tc.name, key, text)
			}
		}
	}
}
