package hub

import (
	"io/fs"
	"reflect"
	"strings"
	"testing"
)

func TestSplitCommitTableMetaKeysCapsColumnsAndFiltersGitKeys(t *testing.T) {
	keys := []string{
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
	colKeys, hasOverflow := splitCommitTableMetaKeys(keys, 3)
	if !hasOverflow {
		t.Fatalf("splitCommitTableMetaKeys hasOverflow = false, want true")
	}
	wantCols := []string{"accuracy", "dataset", "learning_rate"}
	if !reflect.DeepEqual(colKeys, wantCols) {
		t.Fatalf("splitCommitTableMetaKeys colKeys = %v, want %v", colKeys, wantCols)
	}
	for _, k := range colKeys {
		if strings.HasPrefix(strings.ToLower(k), "git_") {
			t.Fatalf("splitCommitTableMetaKeys leaked git key %q into table columns", k)
		}
	}

	meta := make(map[string]string, len(keys))
	for _, k := range keys {
		meta[k] = "v-" + k
	}
	extras := extraCommitMeta(meta, colKeys)
	wantExtraKeys := []string{
		"git_author_tz",
		"git_committer",
		"git_committer_time",
		"git_committer_tz",
		"git_sha",
		"optimizer",
		"val_loss",
	}
	if len(extras) != len(wantExtraKeys) {
		t.Fatalf("extraCommitMeta len = %d (%+v), want %d", len(extras), extras, len(wantExtraKeys))
	}
	for i, want := range wantExtraKeys {
		if extras[i].Key != want || extras[i].Value != "v-"+want {
			t.Fatalf("extraCommitMeta[%d] = %+v, want {%s v-%s}", i, extras[i], want, want)
		}
	}

	// Case-insensitive git_ prefix filtering and small maxCols bounds.
	colKeys2, overflow2 := splitCommitTableMetaKeys([]string{"Git_Note", "loss", "lr", "acc", "extra"}, 3)
	if !overflow2 {
		t.Fatalf("expected overflow for >3 user keys")
	}
	if !reflect.DeepEqual(colKeys2, []string{"loss", "lr", "acc"}) {
		t.Fatalf("colKeys2 = %v, want [loss lr acc]", colKeys2)
	}
	colKeys0, overflow0 := splitCommitTableMetaKeys([]string{"val_loss"}, 0)
	if len(colKeys0) != 0 || !overflow0 {
		t.Fatalf("maxCols=0 got colKeys=%v overflow=%v, want empty + overflow", colKeys0, overflow0)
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

		editFn := extractJSFunctionForTest(t, src, "openInlineCommentEdit")
		for _, want := range []string{
			`form.setAttribute('hx-boost', 'false')`,
			"background:var(--surface)",
		} {
			if !strings.Contains(editFn, want) {
				t.Fatalf("%s openInlineCommentEdit missing %q", name, want)
			}
		}
		if strings.Contains(editFn, "background:#fff") {
			t.Fatalf("%s openInlineCommentEdit still uses hardcoded white background", name)
		}
	}

	detail := templateSourceForTest(t, "pull_detail.html")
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
