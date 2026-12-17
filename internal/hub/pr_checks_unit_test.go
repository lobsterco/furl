package hub

import (
	"testing"

	"github.com/lobsterco/furl/internal/hub/db"
)

func TestSafeHTTPURL(t *testing.T) {
	good := []string{
		"https://github.com/lobsterco/furl/actions/runs/49931757975",
		"https://buildkite.com/lobsterco/ocean/builds/42#job-1",
		"http://localhost:8080/runs/1",
	}
	for _, u := range good {
		if got := safeHTTPURL(u); got != u {
			t.Errorf("safeHTTPURL(%q) = %q, want %q", u, got, u)
		}
	}
	bad := []string{
		"",
		"   ",
		"javascript:alert(1)",
		"JAVASCRIPT:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"file:///etc/passwd",
		"/relative/path",
		"https://example.com/run\n1",
		"https://",
	}
	for _, u := range bad {
		if got := safeHTTPURL(u); got != "" {
			t.Errorf("safeHTTPURL(%q) = %q, want empty", u, got)
		}
	}
}

func TestSummarizePRChecks(t *testing.T) {
	if empty := summarizePRChecks(nil); empty.Total != 0 || empty.OverallState != "" {
		t.Fatalf("empty summary = %+v", empty)
	}

	allPass := summarizePRChecks([]db.CommitStatus{
		{Context: "github-actions", State: "success"},
		{Context: "buildkite/deploy", State: "success"},
	})
	if allPass.OverallState != "success" || allPass.Title != "All checks passed" || allPass.Detail != "2/2 passing" {
		t.Fatalf("allPass = %+v", allPass)
	}

	pending := summarizePRChecks([]db.CommitStatus{
		{Context: "github-actions", State: "success"},
		{Context: "buildkite/e2e", State: "pending"},
	})
	if pending.OverallState != "pending" || pending.Title != "Checks in progress" || pending.Detail != "1 in progress · 1 passing" {
		t.Fatalf("pending = %+v", pending)
	}

	failed := summarizePRChecks([]db.CommitStatus{
		{Context: "github-actions", State: "success"},
		{Context: "buildkite/e2e", State: "pending"},
		{Context: "ci/lint", State: "failure"},
	})
	if failed.OverallState != "failure" || failed.Title != "Some checks failed" || failed.Detail != "1 failing · 1 in progress · 1 passing" {
		t.Fatalf("failed = %+v", failed)
	}
}

func TestSortPRCheckStatusesOrdersFailuresThenPendingThenSuccess(t *testing.T) {
	in := []db.CommitStatus{
		{Context: "ci/unit", State: "success"},
		{Context: "ci/build", State: "pending"},
		{Context: "ci/lint", State: "failure"},
		{Context: "ci/api", State: "success"},
		{Context: "ci/e2e", State: "error"},
		{Context: "ci/alpha-pending", State: "pending"},
	}
	got := sortPRCheckStatuses(in)
	want := []string{"ci/e2e", "ci/lint", "ci/alpha-pending", "ci/build", "ci/api", "ci/unit"}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i, ctx := range want {
		if got[i].Context != ctx {
			t.Fatalf("got[%d] = %q (%s), want %q (full=%+v)", i, got[i].Context, got[i].State, ctx, got)
		}
	}
	// Must not mutate caller's slice.
	if in[0].Context != "ci/unit" {
		t.Fatalf("input slice was mutated: in[0] = %q", in[0].Context)
	}
}
