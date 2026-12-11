package diff

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"sort"
	"strings"
)

func readCSV(path, delimiter string) ([]string, [][]string, error) {
	if path == "" {
		return nil, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	if delimiter != "" {
		r.Comma = rune(delimiter[0])
	}
	records, err := r.ReadAll()
	if err != nil {
		return nil, nil, err
	}
	if len(records) == 0 {
		return nil, nil, nil
	}
	return records[0], records[1:], nil
}

// CSVAdapter diffs delimited files by schema, row counts, and changed rows.
func CSVAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	delim := ","
	if strings.EqualFold(strings.TrimPrefix(strings.ToLower(path), "."), "") {
		delim = ","
	}
	if strings.HasSuffix(strings.ToLower(path), ".tsv") {
		delim = "\t"
	}
	oldHeader, oldRows, err := readCSV(oldPath, delim)
	if err != nil {
		return nil, err
	}
	newHeader, newRows, err := readCSV(newPath, delim)
	if err != nil {
		return nil, err
	}

	status := StatusModified
	switch {
	case oldPath == "":
		status = StatusAdded
	case newPath == "":
		status = StatusDeleted
	}

	fd := NewFileDiff("csv", path, status, "")
	fd.Stats = map[string]any{"rows_before": len(oldRows), "rows_after": len(newRows)}

	// Column changes.
	oldSet := map[string]int{}
	for i, c := range oldHeader {
		oldSet[c] = i
	}
	newSet := map[string]int{}
	for i, c := range newHeader {
		newSet[c] = i
	}
	var items []KVItem
	for _, c := range newHeader {
		if _, ok := oldSet[c]; !ok {
			items = append(items, KVItem{Op: "add", Key: c, Value: "column"})
		}
	}
	for _, c := range oldHeader {
		if _, ok := newSet[c]; !ok {
			items = append(items, KVItem{Op: "del", Key: c, OldValue: "column"})
		}
	}
	if len(items) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Schema changes", Items: items})
	}

	// Changed rows on the shared column set.
	var shared []string
	for _, c := range newHeader {
		if _, ok := oldSet[c]; ok {
			shared = append(shared, c)
		}
	}
	oldRowsByKey := map[string][]string{}
	for _, row := range oldRows {
		oldRowsByKey[rowKey(row, oldHeader, shared)] = row
	}
	var table [][]string
	truncated := false
	for _, row := range newRows {
		key := rowKey(row, newHeader, shared)
		prev, ok := oldRowsByKey[key]
		if ok {
			delete(oldRowsByKey, key)
			if rowEqual(prev, row, oldHeader, newHeader, shared) {
				continue
			}
			table = append(table, append([]string{"~"}, project(row, newHeader, shared)...))
		} else {
			table = append(table, append([]string{"+"}, project(row, newHeader, shared)...))
		}
		if len(table) >= 100 {
			truncated = true
			break
		}
	}
	if !truncated {
		for _, row := range oldRowsByKey {
			table = append(table, append([]string{"-"}, project(row, oldHeader, shared)...))
			if len(table) >= 100 {
				truncated = true
				break
			}
		}
	}
	if len(table) > 0 {
		fd.AddSection(Section{
			Kind:      KindTable,
			Title:     "Changed rows",
			Columns:   append([]string{"op"}, shared...),
			Rows:      table,
			Truncated: truncated,
		})
	}

	fd.Summary = fmt.Sprintf("%d → %d rows", len(oldRows), len(newRows))
	return fd, nil
}

func rowKey(row, header, shared []string) string {
	parts := make([]string, 0, len(shared))
	for _, c := range shared {
		parts = append(parts, valueAt(row, header, c))
	}
	return strings.Join(parts, "\x00")
}

func valueAt(row, header []string, col string) string {
	for i, h := range header {
		if h == col && i < len(row) {
			return row[i]
		}
	}
	return ""
}

func project(row, header, shared []string) []string {
	out := make([]string, 0, len(shared))
	for _, c := range shared {
		out = append(out, valueAt(row, header, c))
	}
	return out
}

func rowEqual(a, b, aHeader, bHeader, shared []string) bool {
	sort.Strings(nil)
	for _, c := range shared {
		if valueAt(a, aHeader, c) != valueAt(b, bHeader, c) {
			return false
		}
	}
	return true
}
