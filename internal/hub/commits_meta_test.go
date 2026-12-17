package hub

import (
	"io/fs"
	"strings"
	"testing"
)

func TestSortedCommitMetaDeterministicOrder(t *testing.T) {
	if got := sortedCommitMeta(nil); got != nil {
		t.Fatalf("sortedCommitMeta(nil) = %v, want nil", got)
	}
	if got := sortedCommitMeta(map[string]string{}); got != nil {
		t.Fatalf("sortedCommitMeta(empty) = %v, want nil", got)
	}
	keys := []string{
		"val_loss",
		"git_sha",
		"accuracy",
		"git_author_tz",
		"dataset",
		"git_committer",
		"git_committer_time",
		"git_committer_tz",
		"learning_rate",
		"optimizer",
	}
	meta := make(map[string]string, len(keys))
	for _, k := range keys {
		meta[k] = "v-" + k
	}
	got := sortedCommitMeta(meta)
	wantKeys := []string{
		"accuracy",
		"dataset",
		"git_author_tz",
		"git_committer",
		"git_committer_time",
		"git_committer_tz",
		"git_sha",
		"learning_rate",
		"optimizer",
		"val_loss",
	}
	if len(got) != len(wantKeys) {
		t.Fatalf("sortedCommitMeta len = %d (%+v), want %d", len(got), got, len(wantKeys))
	}
	for i, want := range wantKeys {
		if got[i].Key != want || got[i].Value != "v-"+want {
			t.Fatalf("sortedCommitMeta[%d] = %+v, want {%s v-%s}", i, got[i], want, want)
		}
	}
}

func templateSourceForTest(t *testing.T, name string) string {
	t.Helper()
	raw, err := fs.ReadFile(templatesFS, "templates/"+name)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", name, err)
	}
	return string(raw)
}

func extractJSFunctionForTest(t *testing.T, src, name string) string {
	t.Helper()
	prefix := "function " + name + "("
	start := strings.Index(src, prefix)
	if start < 0 {
		t.Fatalf("function %s not found", name)
	}
	rest := src[start+len(prefix):]
	end := strings.Index(rest, "\n  function ")
	if end < 0 {
		end = len(rest)
	}
	return src[start : start+len(prefix)+end]
}

func TestInlineCommentTemplateHxBoostAndConversationActions(t *testing.T) {
	for _, name := range []string{"pull_detail.html", "pull_file.html"} {
		src := templateSourceForTest(t, name)
		tplStart := strings.Index(src, `<template id="inline-cmt-template">`)
		if tplStart < 0 {
			t.Fatalf("%s missing inline-cmt-template", name)
		}
		rest := src[tplStart:]
		tplEnd := strings.Index(rest, `</template>`)
		if tplEnd < 0 {
			t.Fatalf("%s inline-cmt-template missing closing tag", name)
		}
		block := rest[:tplEnd]
		formStart := strings.Index(block, `<form `)
		if formStart < 0 {
			t.Fatalf("%s inline-cmt-template missing form", name)
		}
		formRelEnd := strings.Index(block[formStart:], `>`)
		if formRelEnd < 0 {
			t.Fatalf("%s inline-cmt-template form tag not closed", name)
		}
		formTag := block[formStart : formStart+formRelEnd+1]
		if !strings.Contains(formTag, `hx-boost="false"`) {
			t.Fatalf("%s inline-cmt-template form missing hx-boost=\"false\": %s", name, formTag)
		}
		if strings.Contains(src, "diff-inline-row") || strings.Contains(src, "inline-cmt-card") {
			t.Fatalf("%s still renders inline diff comment cards", name)
		}
		for _, want := range []string{"buildDiffCommentPin", "markCommentedAnchorInDiff"} {
			if !strings.Contains(src, want) {
				t.Fatalf("%s missing %q", name, want)
			}
		}
	}

	diffText := templateSourceForTest(t, "diff_text_table.html")
	for _, want := range []string{"diff-cmt-pin", "diff-line-commented", "lineCommentIDs", "commentPreview"} {
		if !strings.Contains(diffText, want) {
			t.Fatalf("diff_text_table.html missing %q", want)
		}
	}
	for _, forbidden := range []string{"diff-inline-row", "inline-cmt-card", "openInlineCommentEdit", "deleteInlineComment"} {
		if strings.Contains(diffText, forbidden) {
			t.Fatalf("diff_text_table.html still contains obsolete %q", forbidden)
		}
	}

	detail := templateSourceForTest(t, "pull_detail.html")
	for _, want := range []string{
		"markCommentedAnchorInDiff",
		"removeCommentFromUI",
		"jumpToCommentInDiff",
		"openPRMetaModal",
		"pr-meta-modal",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("pull_detail.html missing %q", want)
		}
	}
	appendFn := extractJSFunctionForTest(t, detail, "appendConversationCard")
	for _, want := range []string{
		"cmt-actions-",
		"cmt-form-",
		"toggleCommentEdit",
		"confirmCommentFormDelete",
		"var(--ink)",
		"hx-swap",
		"outerHTML",
		"window.htmx.process(wrap)",
	} {
		if !strings.Contains(appendFn, want) {
			t.Fatalf("appendConversationCard missing %q", want)
		}
	}

	// Server-rendered edit form and new-conversation form must override the
	// inherited show:window:top swap so editing/commenting keeps scroll position.
	if !strings.Contains(detail, `id="cmt-form-{{.ID}}" method="POST" action="/{{$.Repo.OwnerHandle}}/{{$.Repo.Name}}/pull/{{$.PR.Number}}/comments/{{.ID}}/edit" hx-swap="outerHTML"`) {
		t.Fatalf("pull_detail.html cmt-form missing hx-swap=\"outerHTML\"")
	}
	if !strings.Contains(detail, `action="/{{.Repo.OwnerHandle}}/{{.Repo.Name}}/pull/{{.PR.Number}}/comments" hx-swap="outerHTML" style="margin:0;"`) {
		t.Fatalf("pull_detail.html new comment form missing hx-swap=\"outerHTML\"")
	}
}

func TestTopbarHeaderLayoutAndHomeNoDuplicateNewRepoButton(t *testing.T) {
	layout := templateSourceForTest(t, "layout.html")
	for _, want := range []string{
		`class="nav-primary"`,
		`class="nav-end"`,
		`href="/new" class="btn btn-primary btn-sm">+ New Repo</a>`,
		`id="user-menu"`,
		`href="/settings/tokens"`,
		`href="/settings/keys"`,
		`href="/admin/invites"`,
		`action="/logout"`,
	} {
		if !strings.Contains(layout, want) {
			t.Fatalf("layout.html missing %q", want)
		}
	}
	home := templateSourceForTest(t, "home.html")
	if strings.Contains(home, "+ New Repository") {
		t.Fatalf("home.html should not duplicate the topbar + New Repo button")
	}
}
