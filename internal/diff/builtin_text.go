package diff

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func decodeJSON(data []byte, v any) error { return json.Unmarshal(data, v) }

// readText loads a file as text, returning "" when the path is empty.
func readText(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if text == "" {
		return nil, nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

// TextAdapter renders a unified line diff with 3 lines of context.
func TextAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	return TextAdapterWithContext(ctx, oldPath, newPath, path, scratch, 3)
}

// TextAdapterWithContext renders a unified line diff with the requested number
// of context lines. Passing contextLines < 0 returns a single full-file hunk
// containing every line of the file alongside its diff markers.
func TextAdapterWithContext(ctx context.Context, oldPath, newPath, path, scratch string, contextLines int) (*FileDiff, error) {
	oldLines, err := readText(oldPath)
	if err != nil {
		return nil, err
	}
	newLines, err := readText(newPath)
	if err != nil {
		return nil, err
	}

	status := StatusModified
	summary := "content changed"
	switch {
	case oldPath == "":
		status, summary = StatusAdded, fmt.Sprintf("%d line(s) added", len(newLines))
	case newPath == "":
		status, summary = StatusDeleted, fmt.Sprintf("%d line(s) removed", len(oldLines))
	}

	fd := NewFileDiff("text", path, status, summary)
	ops := diffLines(oldLines, newLines)
	hunks := buildHunks(ops, contextLines)
	if len(hunks) > 0 {
		fd.AddSection(Section{Kind: KindText, Hunks: hunks})
	}
	added, removed := countOps(ops)
	fd.Stats = map[string]any{"lines_added": added, "lines_removed": removed}
	if status == StatusModified {
		fd.Summary = fmt.Sprintf("+%d −%d lines", added, removed)
	}
	return fd, nil
}

// BinaryAdapter is the zero-download fallback: hashes and sizes only.
func BinaryAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	sizeOf := func(p string) int64 {
		if p == "" {
			return 0
		}
		fi, err := os.Stat(p)
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	oldSize, newSize := sizeOf(oldPath), sizeOf(newPath)
	status := StatusModified
	summary := fmt.Sprintf("%d → %d bytes", oldSize, newSize)
	switch {
	case oldPath == "":
		status, summary = StatusAdded, fmt.Sprintf("%d bytes added", newSize)
	case newPath == "":
		status, summary = StatusDeleted, fmt.Sprintf("%d bytes removed", oldSize)
	}
	fd := NewFileDiff("binary", path, status, summary)
	fd.Stats = map[string]any{"bytes_before": oldSize, "bytes_after": newSize}
	fd.AddSection(Section{
		Kind:  KindKV,
		Title: "Binary",
		Items: []KVItem{
			{Op: "mod", Key: "bytes_before", OldValue: fmt.Sprint(oldSize), Value: fmt.Sprint(newSize)},
		},
	})
	return fd, nil
}

type lineOp struct {
	kind byte // ' ', '+', '-'
	text string
}

// diffLines is a classic LCS diff over lines.
func diffLines(a, b []string) []lineOp {
	n, m := len(a), len(b)
	// Bound the quadratic table so huge files degrade gracefully.
	if n*m > 4_000_000 {
		var ops []lineOp
		for _, l := range a {
			ops = append(ops, lineOp{'-', l})
		}
		for _, l := range b {
			ops = append(ops, lineOp{'+', l})
		}
		return ops
	}
	dp := make([][]int32, n+1)
	for i := range dp {
		dp[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var ops []lineOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, lineOp{' ', a[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, lineOp{'-', a[i]})
			i++
		default:
			ops = append(ops, lineOp{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, lineOp{'-', a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, lineOp{'+', b[j]})
	}
	return ops
}

func countOps(ops []lineOp) (added, removed int) {
	for _, op := range ops {
		switch op.kind {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return added, removed
}

// buildHunks groups ops into unified hunks with context lines.
// When context < 0, all ops are returned in a single full-file hunk.
func buildHunks(ops []lineOp, context int) []TextHunk {
	if context < 0 {
		if len(ops) == 0 {
			return nil
		}
		return []TextHunk{makeHunk(ops, 0, len(ops))}
	}
	var changed []int
	for i, op := range ops {
		if op.kind != ' ' {
			changed = append(changed, i)
		}
	}
	if len(changed) == 0 {
		return nil
	}

	var hunks []TextHunk
	start := maxInt(0, changed[0]-context)
	end := minInt(len(ops), changed[0]+context+1)
	for _, idx := range changed[1:] {
		if idx-context <= end {
			end = minInt(len(ops), idx+context+1)
			continue
		}
		hunks = append(hunks, makeHunk(ops, start, end))
		start = maxInt(0, idx-context)
		end = minInt(len(ops), idx+context+1)
	}
	hunks = append(hunks, makeHunk(ops, start, end))
	return hunks
}

func makeHunk(ops []lineOp, start, end int) TextHunk {
	oldStart, newStart := 1, 1
	for i := 0; i < start; i++ {
		if ops[i].kind != '+' {
			oldStart++
		}
		if ops[i].kind != '-' {
			newStart++
		}
	}
	h := TextHunk{OldStart: oldStart, NewStart: newStart}
	for _, op := range ops[start:end] {
		h.Lines = append(h.Lines, string(op.kind)+op.text)
		if op.kind != '+' {
			h.OldLines++
		}
		if op.kind != '-' {
			h.NewLines++
		}
	}
	return h
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
