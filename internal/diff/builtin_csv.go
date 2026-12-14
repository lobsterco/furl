package diff

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"strings"
)

const csvMaxDiffRows = 100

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

	// Column index maps (first occurrence wins on duplicate headers).
	oldSet := make(map[string]int, len(oldHeader))
	for i, c := range oldHeader {
		if _, exists := oldSet[c]; !exists {
			oldSet[c] = i
		}
	}
	newSet := make(map[string]int, len(newHeader))
	for i, c := range newHeader {
		if _, exists := newSet[c]; !exists {
			newSet[c] = i
		}
	}

	var addedCols, deletedCols int
	var schemaItems []KVItem
	seenAdded := make(map[string]struct{}, len(newHeader))
	for _, c := range newHeader {
		if _, ok := oldSet[c]; !ok {
			if _, dup := seenAdded[c]; !dup {
				seenAdded[c] = struct{}{}
				addedCols++
				schemaItems = append(schemaItems, KVItem{Op: "add", Key: c, Value: "column"})
			}
		}
	}
	seenDeleted := make(map[string]struct{}, len(oldHeader))
	for _, c := range oldHeader {
		if _, ok := newSet[c]; !ok {
			if _, dup := seenDeleted[c]; !dup {
				seenDeleted[c] = struct{}{}
				deletedCols++
				schemaItems = append(schemaItems, KVItem{Op: "del", Key: c, OldValue: "column"})
			}
		}
	}

	// Build unified display columns so added and deleted columns are always
	// visible in the row preview (never silently dropped).
	var shared []string
	seenShared := make(map[string]struct{}, len(newHeader))
	for _, c := range newHeader {
		if _, ok := oldSet[c]; ok {
			if _, dup := seenShared[c]; !dup {
				seenShared[c] = struct{}{}
				shared = append(shared, c)
			}
		}
	}

	type colSpec struct {
		name   string
		label  string
		oldIdx int // -1 if absent in old
		newIdx int // -1 if absent in new
	}
	var cols []colSpec
	seenDisp := make(map[string]struct{}, len(newHeader)+len(oldHeader))
	appendCol := func(name string) {
		if _, dup := seenDisp[name]; dup {
			return
		}
		seenDisp[name] = struct{}{}
		oi, inOld := oldSet[name]
		if !inOld {
			oi = -1
		}
		ni, inNew := newSet[name]
		if !inNew {
			ni = -1
		}
		label := name
		if status == StatusModified {
			if !inOld && inNew {
				label = "+ " + name
			} else if inOld && !inNew {
				label = "- " + name
			}
		}
		cols = append(cols, colSpec{name: name, label: label, oldIdx: oi, newIdx: ni})
	}
	switch status {
	case StatusAdded:
		for _, c := range newHeader {
			appendCol(c)
		}
	case StatusDeleted:
		for _, c := range oldHeader {
			appendCol(c)
		}
	default:
		for _, c := range newHeader {
			appendCol(c)
		}
		for _, c := range oldHeader {
			appendCol(c)
		}
	}

	projectNew := func(row []string) []string {
		out := make([]string, len(cols))
		for i, c := range cols {
			out[i] = cellAt(row, c.newIdx)
		}
		return out
	}
	projectOld := func(row []string) []string {
		out := make([]string, len(cols))
		for i, c := range cols {
			out[i] = cellAt(row, c.oldIdx)
		}
		return out
	}
	diffPairedRow := func(oldRow, newRow []string) ([]string, bool) {
		changed := false
		cells := make([]string, len(cols))
		for i, c := range cols {
			ov := cellAt(oldRow, c.oldIdx)
			nv := cellAt(newRow, c.newIdx)
			switch {
			case c.oldIdx >= 0 && c.newIdx >= 0:
				if ov != nv {
					changed = true
					cells[i] = ov + " → " + nv
				} else {
					cells[i] = nv
				}
			case c.newIdx >= 0:
				if nv != "" {
					changed = true
				}
				cells[i] = nv
			default:
				if ov != "" {
					changed = true
				}
				cells[i] = ov
			}
		}
		return cells, changed
	}

	var table [][]string
	truncated := false
	appendTableRow := func(op string, cells []string) bool {
		if len(table) >= csvMaxDiffRows {
			truncated = true
			return false
		}
		table = append(table, append([]string{op}, cells...))
		return true
	}

	if status == StatusModified && len(shared) > 0 {
		if keyCol, ok := detectCSVKeyColumn(shared, oldSet, newSet, oldRows, newRows); ok {
			oldKeyIdx := oldSet[keyCol]
			newKeyIdx := newSet[keyCol]
			oldByKey := make(map[string]int, len(oldRows))
			for i, r := range oldRows {
				oldByKey[cellAt(r, oldKeyIdx)] = i
			}
			matchedOld := make([]bool, len(oldRows))
			for _, nr := range newRows {
				k := cellAt(nr, newKeyIdx)
				if oi, exists := oldByKey[k]; exists {
					matchedOld[oi] = true
					if cells, changed := diffPairedRow(oldRows[oi], nr); changed {
						if !appendTableRow("~", cells) {
							break
						}
					}
				} else {
					if !appendTableRow("+", projectNew(nr)) {
						break
					}
				}
			}
			if !truncated {
				for i, or := range oldRows {
					if matchedOld[i] {
						continue
					}
					if !appendTableRow("-", projectOld(or)) {
						break
					}
				}
			}
		} else {
			// Multiset matching on shared columns when no unique key column exists.
			sharedOldIdx := make([]int, len(shared))
			sharedNewIdx := make([]int, len(shared))
			for i, c := range shared {
				sharedOldIdx[i] = oldSet[c]
				sharedNewIdx[i] = newSet[c]
			}
			oldQueues := make(map[string][]int, len(oldRows))
			for i, r := range oldRows {
				sig := rowSig(r, sharedOldIdx)
				oldQueues[sig] = append(oldQueues[sig], i)
			}
			matchedOld := make([]bool, len(oldRows))
			for _, nr := range newRows {
				sig := rowSig(nr, sharedNewIdx)
				if q := oldQueues[sig]; len(q) > 0 {
					oi := q[0]
					if len(q) == 1 {
						delete(oldQueues, sig)
					} else {
						oldQueues[sig] = q[1:]
					}
					matchedOld[oi] = true
					if cells, changed := diffPairedRow(oldRows[oi], nr); changed {
						if !appendTableRow("~", cells) {
							break
						}
					}
				} else {
					if !appendTableRow("+", projectNew(nr)) {
						break
					}
				}
			}
			if !truncated {
				for i, or := range oldRows {
					if matchedOld[i] {
						continue
					}
					if !appendTableRow("-", projectOld(or)) {
						break
					}
				}
			}
		}
	} else {
		for _, nr := range newRows {
			if !appendTableRow("+", projectNew(nr)) {
				break
			}
		}
		if !truncated {
			for _, or := range oldRows {
				if !appendTableRow("-", projectOld(or)) {
					break
				}
			}
		}
	}

	// Show Schema changes on modified CSVs (or header-only added/deleted CSVs).
	if len(schemaItems) > 0 && (status == StatusModified || len(table) == 0) {
		fd.AddSection(Section{Kind: KindKV, Title: "Schema changes", Items: schemaItems})
	}

	if len(table) > 0 {
		title := "Changed rows"
		if status == StatusAdded {
			title = "Added rows"
		} else if status == StatusDeleted {
			title = "Deleted rows"
		}
		colLabels := make([]string, 0, 1+len(cols))
		colLabels = append(colLabels, "op")
		for _, c := range cols {
			colLabels = append(colLabels, c.label)
		}
		fd.AddSection(Section{
			Kind:      KindTable,
			Title:     title,
			Columns:   colLabels,
			Rows:      table,
			Truncated: truncated,
		})
	}

	switch status {
	case StatusAdded:
		fd.Summary = fmt.Sprintf("%d rows, %d cols", len(newRows), len(newHeader))
	case StatusDeleted:
		fd.Summary = fmt.Sprintf("%d rows deleted", len(oldRows))
	default:
		summary := fmt.Sprintf("%d → %d rows", len(oldRows), len(newRows))
		if addedCols > 0 && deletedCols > 0 {
			summary += fmt.Sprintf(", +%d/-%d cols", addedCols, deletedCols)
		} else if addedCols > 0 {
			summary += fmt.Sprintf(", +%d col", addedCols)
			if addedCols > 1 {
				summary += "s"
			}
		} else if deletedCols > 0 {
			summary += fmt.Sprintf(", -%d col", deletedCols)
			if deletedCols > 1 {
				summary += "s"
			}
		}
		fd.Summary = summary
	}
	return fd, nil
}

var preferredKeyCols = map[string]bool{
	"id": true, "key": true, "uuid": true, "pk": true,
	"step": true, "index": true, "name": true, "slug": true,
}

// detectCSVKeyColumn returns a shared column whose values are non-empty and
// unique in both oldRows and newRows with at least one overlapping value.
func detectCSVKeyColumn(shared []string, oldSet, newSet map[string]int, oldRows, newRows [][]string) (string, bool) {
	if len(shared) == 0 || len(oldRows) == 0 || len(newRows) == 0 {
		return "", false
	}
	candidates := make([]string, 0, len(shared))
	for _, c := range shared {
		if preferredKeyCols[strings.ToLower(strings.TrimSpace(c))] {
			candidates = append(candidates, c)
		}
	}
	// Fallback to the first shared column if not already in candidates.
	if len(candidates) == 0 || candidates[0] != shared[0] {
		seen := false
		for _, c := range candidates {
			if c == shared[0] {
				seen = true
				break
			}
		}
		if !seen {
			candidates = append(candidates, shared[0])
		}
	}

	for _, col := range candidates {
		oi := oldSet[col]
		ni := newSet[col]
		oldKeys := make(map[string]struct{}, len(oldRows))
		valid := true
		for _, r := range oldRows {
			v := cellAt(r, oi)
			if v == "" {
				valid = false
				break
			}
			if _, dup := oldKeys[v]; dup {
				valid = false
				break
			}
			oldKeys[v] = struct{}{}
		}
		if !valid {
			continue
		}
		newKeys := make(map[string]struct{}, len(newRows))
		overlap := false
		for _, r := range newRows {
			v := cellAt(r, ni)
			if v == "" {
				valid = false
				break
			}
			if _, dup := newKeys[v]; dup {
				valid = false
				break
			}
			newKeys[v] = struct{}{}
			if _, inOld := oldKeys[v]; inOld {
				overlap = true
			}
		}
		if valid && overlap {
			return col, true
		}
	}
	return "", false
}

func cellAt(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return row[idx]
}

func rowSig(row []string, idxs []int) string {
	parts := make([]string, len(idxs))
	for i, idx := range idxs {
		parts[i] = cellAt(row, idx)
	}
	return strings.Join(parts, "\x00")
}
