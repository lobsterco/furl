package main

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/repo"
)

// humanBytes formats byte sizes compactly for `furl ls` and `furl tree`.
func humanBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
		tb = 1024 * gb
	)
	switch {
	case n >= tb:
		return fmt.Sprintf("%.1f TB", float64(n)/tb)
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/gb)
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/mb)
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/kb)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

type treeNode struct {
	name     string
	file     *repo.FileListing
	children map[string]*treeNode
}

func newTreeNode(name string) *treeNode {
	return &treeNode{name: name, children: map[string]*treeNode{}}
}

// renderTree prints a Unix `tree`-style indented hierarchy annotated with
// [local]/[remote] tags and human-readable file sizes.
func renderTree(w io.Writer, rootLabel string, files []repo.FileListing, maxDepth int) {
	if len(files) == 0 {
		fmt.Fprintln(w, "(empty)")
		return
	}
	root := newTreeNode(rootLabel)
	for i := range files {
		f := files[i]
		parts := strings.Split(f.Path, "/")
		cur := root
		for idx, part := range parts {
			child, ok := cur.children[part]
			if !ok {
				child = newTreeNode(part)
				cur.children[part] = child
			}
			if idx == len(parts)-1 {
				fCopy := f
				child.file = &fCopy
			}
			cur = child
		}
	}

	fmt.Fprintln(w, root.name)
	var walk func(n *treeNode, prefix string, depth int)
	walk = func(n *treeNode, prefix string, depth int) {
		if maxDepth > 0 && depth > maxDepth {
			return
		}
		names := make([]string, 0, len(n.children))
		for name := range n.children {
			names = append(names, name)
		}
		sort.Strings(names)
		for i, name := range names {
			child := n.children[name]
			last := i == len(names)-1
			branch := "├── "
			nextPrefix := prefix + "│   "
			if last {
				branch = "└── "
				nextPrefix = prefix + "    "
			}
			if child.file != nil && len(child.children) == 0 {
				tag := "remote"
				if child.file.Local {
					tag = "local"
				}
				label := child.name
				if child.file.Kind == "symlink" {
					label += " @"
				}
				fmt.Fprintf(w, "%s%s%-32s [%s] %8s\n", prefix, branch, label, tag, humanBytes(child.file.Size))
				continue
			}
			fmt.Fprintf(w, "%s%s%s/\n", prefix, branch, child.name)
			walk(child, nextPrefix, depth+1)
		}
	}
	walk(root, "", 1)
}
