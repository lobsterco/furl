package diff

import (
	"context"
	"fmt"
	"os"

	"github.com/parquet-go/parquet-go"
)

type parquetMeta struct {
	fields    []string
	rowCount  int64
	rowGroups int
}

func inspectParquet(path string) (*parquetMeta, error) {
	out := &parquetMeta{}
	if path == "" {
		return out, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	pf, err := parquet.OpenFile(f, fi.Size())
	if err != nil {
		return nil, err
	}
	schema := pf.Schema()
	for _, field := range schema.Fields() {
		out.fields = append(out.fields, field.Name())
	}
	out.rowCount = pf.NumRows()
	out.rowGroups = len(pf.RowGroups())
	return out, nil
}

// ParquetAdapter reads only footer metadata, so diffing multi-gigabyte files
// stays fast.
func ParquetAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	before, err := inspectParquet(oldPath)
	if err != nil {
		return nil, err
	}
	after, err := inspectParquet(newPath)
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
	fd := NewFileDiff("parquet", path, status, "")
	fd.Stats = map[string]any{
		"rows_before":       before.rowCount,
		"rows_after":        after.rowCount,
		"row_groups_before": before.rowGroups,
		"row_groups_after":  after.rowGroups,
	}

	oldSet := map[string]struct{}{}
	for _, f := range before.fields {
		oldSet[f] = struct{}{}
	}
	newSet := map[string]struct{}{}
	for _, f := range after.fields {
		newSet[f] = struct{}{}
	}
	var items []KVItem
	for _, f := range after.fields {
		if _, ok := oldSet[f]; !ok {
			items = append(items, KVItem{Op: "add", Key: f, Value: "column"})
		}
	}
	for _, f := range before.fields {
		if _, ok := newSet[f]; !ok {
			items = append(items, KVItem{Op: "del", Key: f, OldValue: "column"})
		}
	}
	if len(items) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Schema changes", Items: items})
	}

	fd.AddSection(Section{
		Kind:    KindTable,
		Title:   "Shape",
		Columns: []string{"metric", "before", "after"},
		Rows: [][]string{
			{"rows", fmt.Sprint(before.rowCount), fmt.Sprint(after.rowCount)},
			{"row_groups", fmt.Sprint(before.rowGroups), fmt.Sprint(after.rowGroups)},
			{"columns", fmt.Sprint(len(before.fields)), fmt.Sprint(len(after.fields))},
		},
	})

	delta := after.rowCount - before.rowCount
	fd.Summary = fmt.Sprintf("%+d rows, %d column(s)", delta, len(after.fields))
	return fd, nil
}
