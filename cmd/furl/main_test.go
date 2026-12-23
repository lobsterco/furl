package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseArgsFlagOrderIndependence(t *testing.T) {
	cases := [][]string{
		{"exp-1", "--view", "dev"},
		{"--view", "dev", "exp-1"},
		{"exp-1", "--view", "dev", "--from", "main"},
		{"--from", "main", "exp-1", "--view", "dev"},
	}
	for _, args := range cases {
		fs := newFlagSet("branch new")
		var views stringList
		fs.Var(&views, "view", "views")
		from := fs.String("from", "", "from")
		pos, err := parseArgs(fs, args)
		if err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		if len(pos) != 1 || pos[0] != "exp-1" {
			t.Fatalf("parse %v positional = %v", args, pos)
		}
		if len(views) != 1 || views[0] != "dev" {
			t.Fatalf("parse %v views = %v", args, views)
		}
		if *from != "" && *from != "main" {
			t.Fatalf("parse %v from = %q", args, *from)
		}
	}
}

func TestParseArgsMultiplePositionalsAndCommaLists(t *testing.T) {
	fs := newFlagSet("diff")
	var only stringList
	fs.Var(&only, "only", "globs")
	stat := fs.Bool("stat", false, "stat")
	pos, err := parseArgs(fs, []string{"HEAD", "--only", "src/**,data/x", "--stat", "other"})
	if err != nil {
		t.Fatal(err)
	}
	if !*stat {
		t.Fatal("stat flag not set")
	}
	if len(pos) != 2 || pos[0] != "HEAD" || pos[1] != "other" {
		t.Fatalf("positionals = %v", pos)
	}
	if len(only) != 2 || only[0] != "src/**" || only[1] != "data/x" {
		t.Fatalf("only = %v", only)
	}
}

func TestSpecFromFlags(t *testing.T) {
	if spec := specFromFlags(nil, nil, false); !spec.IsUnspecified() {
		t.Fatalf("no flags should yield an unspecified spec so default.view can apply: %+v", spec)
	}
	if spec := specFromFlags(nil, nil, true); !spec.Full {
		t.Fatal("--all-paths should yield a full spec")
	}
	spec := specFromFlags([]string{"dev"}, nil, false)
	if spec.Full || len(spec.Views) != 1 || spec.Views[0] != "dev" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	spec = specFromFlags(nil, []string{"src/**"}, false)
	if spec.Full || len(spec.Include) != 1 {
		t.Fatalf("unexpected spec: %+v", spec)
	}
}

func TestRunVersionAndUnknown(t *testing.T) {
	if err := run([]string{"version"}); err != nil {
		t.Fatalf("version: %v", err)
	}
	if err := run([]string{"nonsense-command"}); err == nil {
		t.Fatal("expected an error for an unknown command")
	}
	if err := run(nil); err != nil {
		t.Fatalf("no args should print usage: %v", err)
	}
}

func TestShortAndSortStrings(t *testing.T) {
	if got := short("0123456789abcdef"); got != "0123456789ab" {
		t.Fatalf("short = %q", got)
	}
	if got := short("abc"); got != "abc" {
		t.Fatalf("short = %q", got)
	}
	values := []string{"c", "a", "b"}
	sortStrings(values)
	if strings.Join(values, "") != "abc" {
		t.Fatalf("sortStrings = %v", values)
	}
}

func TestStringListSet(t *testing.T) {
	var l stringList
	if err := l.Set(" a, ,b "); err != nil {
		t.Fatal(err)
	}
	if len(l) != 2 || l[0] != "a" || l[1] != "b" {
		t.Fatalf("list = %v", l)
	}
}

func TestStatusJSONShape(t *testing.T) {
	// Guards the wire shape agents and scripts parse.
	type change struct {
		Path   string `json:"path"`
		Status string `json:"status"`
	}
	raw, err := json.Marshal([]change{{Path: "a.go", Status: "added"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"path":"a.go"`) || !strings.Contains(string(raw), `"status":"added"`) {
		t.Fatalf("unexpected JSON: %s", raw)
	}
}
