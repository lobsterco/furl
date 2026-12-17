package hub

import (
	"errors"
	"fmt"
	"strings"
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

func TestMatchCheckWildcardAndNormalizeRequiredChecks(t *testing.T) {
	wildcardCases := []struct {
		pattern, s string
		want       bool
	}{
		{"ci/typecheck", "ci/typecheck", true},
		{"ci/typecheck", "ci/typecheck2", false},
		{"ci/*", "ci/typecheck", true},
		{"ci/*", "ci/e2e/linux", true},
		{"ci/*", "buildkite/e2e", false},
		{"*", "", true},
		{"*", "anything/at/all", true},
		{"ci/*-deploy", "ci/preview-deploy", true},
		{"ci/*-deploy", "ci/preview-deploy/extra", false},
		{"ci/**", "ci/a/b", true},
		{"", "", true},
		{"", "x", false},
	}
	for _, tc := range wildcardCases {
		if got := matchCheckWildcard(tc.pattern, tc.s); got != tc.want {
			t.Errorf("matchCheckWildcard(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}

	if got := countMatchingCheckContexts("ci/*", []string{"ci/unit", "ci/lint", "buildkite/e2e"}); got != 2 {
		t.Fatalf("countMatchingCheckContexts = %d, want 2", got)
	}
	if got := countMatchingCheckContexts("!ci/preview-deploy", []string{"ci/preview-deploy", "ci/unit"}); got != 1 {
		t.Fatalf("countMatchingCheckContexts negated = %d, want 1", got)
	}

	raw := []string{
		"  ci/typecheck , ci/e2e  ",
		"!ci/preview-deploy\n\n!",
		"ci/typecheck",
		"  !   ",
		"ci/type-check",
	}
	got := normalizeRequiredChecks(raw)
	want := []string{"ci/typecheck", "ci/e2e", "!ci/preview-deploy", "ci/type-check"}
	if len(got) != len(want) {
		t.Fatalf("normalizeRequiredChecks = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("normalizeRequiredChecks[%d] = %q, want %q (full=%#v)", i, got[i], want[i], got)
		}
	}

	var many []string
	for i := 0; i < 150; i++ {
		many = append(many, fmt.Sprintf("ci/check-%03d", i))
	}
	capped := normalizeRequiredChecks(many)
	if len(capped) != 100 {
		t.Fatalf("normalizeRequiredChecks cap = %d entries, want 100", len(capped))
	}
	long := strings.Repeat("x", 500)
	trimmed := normalizeRequiredChecks([]string{long})
	if len(trimmed) != 1 || len(trimmed[0]) != 200 {
		t.Fatalf("normalizeRequiredChecks long token = len(%d), want 200 bytes", len(trimmed[0]))
	}

	if isCheckRequiredByPatterns([]string{"ci/*", "!ci/preview-deploy"}, "ci/preview-deploy") {
		t.Fatal("negated check should not be required")
	}
	if !isCheckRequiredByPatterns([]string{"!ci/preview-deploy"}, "ci/unit") {
		t.Fatal("negation-only list should require non-excluded checks")
	}
	if isCheckRequiredByPatterns([]string{"ci/typecheck"}, "ci/e2e") {
		t.Fatal("unmatched check should not be required when positives exist")
	}
}

func TestEvaluateCIGateRequiredNegatedAndMissingChecks(t *testing.T) {
	// No RequireCI rule matching the branch means CI is not required.
	if res := evaluateCIGate([]db.BranchRule{{Pattern: "main", RequireCI: false}}, "main", nil, nil); res.Required || !res.Passing {
		t.Fatalf("no RequireCI rule = %+v, want Required=false Passing=true", res)
	}
	if res := evaluateCIGate([]db.BranchRule{{Pattern: "release/*", RequireCI: true}}, "main", nil, nil); res.Required || !res.Passing {
		t.Fatalf("non-matching rule = %+v, want Required=false Passing=true", res)
	}

	// 1. Empty patterns + RequireCI=true: backwards-compatible requires >=1 check, all passing.
	emptyRule := []db.BranchRule{{Pattern: "main", RequireCI: true}}
	if res := evaluateCIGate(emptyRule, "main", nil, nil); !res.Required || res.Passing || res.State != "missing" {
		t.Fatalf("empty patterns no statuses = %+v, want required/missing", res)
	}
	if res := evaluateCIGate(emptyRule, "main", []db.CommitStatus{{Context: "ci/unit", State: "success"}}, nil); !res.Passing || res.State != "success" || res.Reason != "" {
		t.Fatalf("empty patterns passing = %+v, want success", res)
	}
	if res := evaluateCIGate(emptyRule, "main", []db.CommitStatus{{Context: "ci/unit", State: "pending"}}, nil); res.Passing || res.State != "pending" {
		t.Fatalf("empty patterns pending = %+v, want pending", res)
	}
	if res := evaluateCIGate(emptyRule, "main", []db.CommitStatus{{Context: "ci/unit", State: "failure"}}, nil); res.Passing || res.State != "failing" {
		t.Fatalf("empty patterns failure = %+v, want failing", res)
	}
	if res := evaluateCIGate(emptyRule, "main", []db.CommitStatus{{Context: "ci/unit", State: "success"}}, errors.New("db down")); res.Passing || res.State != "missing" {
		t.Fatalf("empty patterns status error = %+v, want missing", res)
	}

	// 2. Negation-only patterns (!ci/preview-deploy, !ci/bench-*).
	negRule := []db.BranchRule{{
		Pattern:        "main",
		RequireCI:      true,
		RequiredChecks: []string{"!ci/preview-deploy", "!ci/bench-*"},
	}}
	var many []db.CommitStatus
	for i := 0; i < 15; i++ {
		many = append(many, db.CommitStatus{Context: fmt.Sprintf("ci/job-%02d", i), State: "success"})
	}
	many = append(many,
		db.CommitStatus{Context: "ci/preview-deploy", State: "failure"},
		db.CommitStatus{Context: "ci/bench-linux", State: "failure"},
	)
	res := evaluateCIGate(negRule, "main", many, nil)
	if !res.Passing || res.State != "success" {
		t.Fatalf("negation-only with failing negated checks = %+v, want success", res)
	}
	if !res.OptionalContexts["ci/preview-deploy"] || !res.OptionalContexts["ci/bench-linux"] {
		t.Fatalf("negated contexts should be optional: %+v", res.OptionalContexts)
	}
	if !res.RequiredContexts["ci/job-00"] {
		t.Fatalf("non-negated context should be required: %+v", res.RequiredContexts)
	}
	failingNonNegated := append(append([]db.CommitStatus{}, many...), db.CommitStatus{Context: "ci/unit", State: "failure"})
	if res := evaluateCIGate(negRule, "main", failingNonNegated, nil); res.Passing || res.State != "failing" || !strings.Contains(res.Reason, "failing") {
		t.Fatalf("negation-only with failing non-negated = %+v, want failing", res)
	}
	onlyNegated := []db.CommitStatus{{Context: "ci/preview-deploy", State: "failure"}, {Context: "ci/bench-linux", State: "success"}}
	if res := evaluateCIGate(negRule, "main", onlyNegated, nil); res.Passing || res.State != "missing" {
		t.Fatalf("negation-only with only negated statuses = %+v, want missing", res)
	}

	// 3. Explicit positive list prevents race-condition merges on missing checks.
	posRule := []db.BranchRule{{
		Pattern:        "main",
		RequireCI:      true,
		RequiredChecks: []string{"ci/typecheck", "ci/e2e"},
	}}
	partial := []db.CommitStatus{{Context: "ci/typecheck", State: "success"}}
	res = evaluateCIGate(posRule, "main", partial, nil)
	if res.Passing || res.State != "missing" {
		t.Fatalf("missing positive check = %+v, want missing", res)
	}
	if len(res.MissingChecks) != 1 || res.MissingChecks[0] != "ci/e2e" {
		t.Fatalf("MissingChecks = %v, want [ci/e2e]", res.MissingChecks)
	}
	if !strings.Contains(res.Reason, "waiting for: ci/e2e") {
		t.Fatalf("Reason = %q, want waiting for: ci/e2e", res.Reason)
	}
	bothPlusOptional := append(partial,
		db.CommitStatus{Context: "ci/e2e", State: "success"},
		db.CommitStatus{Context: "ci/optional", State: "failure"},
	)
	res = evaluateCIGate(posRule, "main", bothPlusOptional, nil)
	if !res.Passing || res.State != "success" {
		t.Fatalf("both required pass + optional fails = %+v, want success", res)
	}
	if !res.OptionalContexts["ci/optional"] {
		t.Fatalf("ci/optional should be optional: %+v", res.OptionalContexts)
	}

	// 4. Glob + negation (ci/*, !ci/preview-deploy).
	globRule := []db.BranchRule{{
		Pattern:        "main",
		RequireCI:      true,
		RequiredChecks: []string{"ci/*", "!ci/preview-deploy"},
	}}
	globPass := []db.CommitStatus{
		{Context: "ci/preview-deploy", State: "failure"},
		{Context: "ci/lint", State: "success"},
	}
	if res := evaluateCIGate(globRule, "main", globPass, nil); !res.Passing || res.State != "success" {
		t.Fatalf("glob + negation pass = %+v, want success", res)
	}
	globFail := []db.CommitStatus{
		{Context: "ci/preview-deploy", State: "failure"},
		{Context: "ci/lint", State: "success"},
		{Context: "ci/unit", State: "failure"},
	}
	if res := evaluateCIGate(globRule, "main", globFail, nil); res.Passing || res.State != "failing" {
		t.Fatalf("glob + negation fail = %+v, want failing", res)
	}
	globMissing := []db.CommitStatus{{Context: "ci/preview-deploy", State: "failure"}}
	res = evaluateCIGate(globRule, "main", globMissing, nil)
	if res.Passing || res.State != "missing" {
		t.Fatalf("glob + negation only negated reported = %+v, want missing", res)
	}
	if len(res.MissingChecks) != 1 || res.MissingChecks[0] != "ci/*" {
		t.Fatalf("glob missing checks = %v, want [ci/*]", res.MissingChecks)
	}

	// 5. Multiple matching branch rules combine strictly.
	multi := []db.BranchRule{
		{Pattern: "main", RequireCI: true, RequiredChecks: []string{"ci/a"}},
		{Pattern: "m*", RequireCI: true, RequiredChecks: []string{"ci/b"}},
		{Pattern: "release/*", RequireCI: true, RequiredChecks: []string{"ci/release"}},
	}
	if res := evaluateCIGate(multi, "main", []db.CommitStatus{
		{Context: "ci/a", State: "success"},
		{Context: "ci/b", State: "failure"},
	}, nil); res.Passing || res.State != "failing" {
		t.Fatalf("multi rule one failing = %+v, want failing", res)
	}
	if res := evaluateCIGate(multi, "main", []db.CommitStatus{
		{Context: "ci/a", State: "success"},
	}, nil); res.Passing || res.State != "missing" || len(res.MissingChecks) != 1 || res.MissingChecks[0] != "ci/b" {
		t.Fatalf("multi rule one missing = %+v, want missing ci/b", res)
	}
	if res := evaluateCIGate(multi, "main", []db.CommitStatus{
		{Context: "ci/a", State: "success"},
		{Context: "ci/b", State: "success"},
	}, nil); !res.Passing || res.State != "success" {
		t.Fatalf("multi rule all passing = %+v, want success", res)
	}

	// 6. Fail closed whenever every positive pattern is shadowed by a negation
	// (e.g. ["*", "!*"], ["ci/a", "!ci/*"], ["ci/unit", "!ci/unit"]).
	for _, patterns := range [][]string{
		{"*", "!*"},
		{"*", "!*", "ci/deploy"},
		{"ci/a", "!ci/*"},
		{"ci/unit", "!ci/unit"},
	} {
		shadowed := []db.BranchRule{{Pattern: "main", RequireCI: true, RequiredChecks: patterns}}
		if res := evaluateCIGate(shadowed, "main", nil, nil); res.Passing || res.State != "missing" {
			t.Fatalf("shadowed positives %v with nil statuses = %+v, want fail-closed missing", patterns, res)
		}
		if res := evaluateCIGate(shadowed, "main", []db.CommitStatus{{Context: "ci/unit", State: "failure"}}, nil); res.Passing || res.State != "missing" {
			t.Fatalf("shadowed positives %v with failing status = %+v, want fail-closed missing", patterns, res)
		}
	}
}
