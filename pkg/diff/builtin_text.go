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

// maxMyersEditDistance bounds Myers O(ND) work on pathological inputs; beyond
// this many edit steps the trimmed middle window degrades to delete+add.
const maxMyersEditDistance = 2000

// diffLines computes a line diff by stripping the common prefix and suffix
// lines (O(N), zero allocation) and running Myers O(ND) shortest-edit-script
// on the trimmed middle window. If the middle needs more than
// maxMyersEditDistance edit steps it falls back to delete-old/add-new for the
// middle window only, preserving the common prefix and suffix.
func diffLines(a, b []string) []lineOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix &&
		a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}

	ops := make([]lineOp, 0, maxInt(len(a), len(b)))
	for i := 0; i < prefix; i++ {
		ops = append(ops, lineOp{' ', a[i]})
	}
	aMid := a[prefix : len(a)-suffix]
	bMid := b[prefix : len(b)-suffix]
	if mid, ok := myersDiff(aMid, bMid, maxMyersEditDistance); ok {
		ops = append(ops, mid...)
	} else {
		for _, l := range aMid {
			ops = append(ops, lineOp{'-', l})
		}
		for _, l := range bMid {
			ops = append(ops, lineOp{'+', l})
		}
	}
	for i := len(a) - suffix; i < len(a); i++ {
		ops = append(ops, lineOp{' ', a[i]})
	}
	return ops
}

// myersDiff runs Myers' O(ND) shortest edit script algorithm. It reports false
// when the shortest edit script exceeds maxD steps.
func myersDiff(a, b []string, maxD int) ([]lineOp, bool) {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil, true
	}
	if n == 0 {
		ops := make([]lineOp, m)
		for j, l := range b {
			ops[j] = lineOp{'+', l}
		}
		return ops, true
	}
	if m == 0 {
		ops := make([]lineOp, n)
		for i, l := range a {
			ops[i] = lineOp{'-', l}
		}
		return ops, true
	}
	if maxD > n+m {
		maxD = n + m
	}
	if maxD < 1 {
		return nil, false
	}
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, minInt(maxD, 64)+1)

	foundD := -1
	for d := 0; d <= maxD; d++ {
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
		// Snapshot diagonals [-d, d] after this step for backtracking.
		snap := make([]int, 2*d+1)
		copy(snap, v[offset-d:offset+d+1])
		trace = append(trace, snap)
	}
	if foundD < 0 {
		return nil, false
	}
	return myersBacktrack(a, b, trace, foundD), true
}

func myersBacktrack(a, b []string, trace [][]int, D int) []lineOp {
	x, y := len(a), len(b)
	rev := make([]lineOp, 0, len(a)+len(b))
	for d := D; d >= 0; d-- {
		if d == 0 {
			for x > 0 && y > 0 && a[x-1] == b[y-1] {
				rev = append(rev, lineOp{' ', a[x-1]})
				x--
				y--
			}
			break
		}
		k := x - y
		prev := trace[d-1] // diagonals [-(d-1), d-1], indexed by diag + d - 1
		idx := func(diag int) int { return diag + d - 1 }
		var prevK int
		if k == -d || (k != d && prev[idx(k-1)] < prev[idx(k+1)]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prev[idx(prevK)]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			rev = append(rev, lineOp{' ', a[x-1]})
			x--
			y--
		}
		if prevK == k+1 {
			rev = append(rev, lineOp{'+', b[prevY]})
		} else {
			rev = append(rev, lineOp{'-', a[prevX]})
		}
		x, y = prevX, prevY
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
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
