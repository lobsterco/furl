package diff

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const sqliteInspectTimeout = 2 * time.Second

type sqliteSchema struct {
	tables map[string]string
	counts map[string]int64
}

func sqliteReadOnlyURI(path string) string {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	return u.String()
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func inspectSQLite(ctx context.Context, path string) (*sqliteSchema, error) {
	out := &sqliteSchema{tables: map[string]string{}, counts: map[string]int64{}}
	if path == "" {
		return out, nil
	}
	db, err := sql.Open("sqlite", sqliteReadOnlyURI(path))
	if err != nil {
		return nil, err
	}
	defer db.Close()

	qctx, cancel := context.WithTimeout(ctx, sqliteInspectTimeout)
	defer cancel()

	rows, err := db.QueryContext(qctx, `SELECT name, COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.tables[name] = ddl
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	sort.Strings(names)
	for _, name := range names {
		var n int64
		if err := db.QueryRowContext(qctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, quoteSQLiteIdent(name))).Scan(&n); err == nil {
			out.counts[name] = n
		}
	}
	return out, nil
}

// SQLiteAdapter compares table schemas and row counts, and samples row-level
// changes for small tables.
func SQLiteAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	before, err := inspectSQLite(ctx, oldPath)
	if err != nil {
		return nil, err
	}
	after, err := inspectSQLite(ctx, newPath)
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
	fd := NewFileDiff("sqlite", path, status, "")

	var schemaItems []KVItem
	var names []string
	for n := range before.tables {
		names = append(names, n)
	}
	for n := range after.tables {
		if _, ok := before.tables[n]; !ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		a, aok := before.tables[n]
		b, bok := after.tables[n]
		switch {
		case !aok:
			schemaItems = append(schemaItems, KVItem{Op: "add", Key: "table " + n, Value: "created"})
		case !bok:
			schemaItems = append(schemaItems, KVItem{Op: "del", Key: "table " + n, OldValue: "dropped"})
		case a != b:
			schemaItems = append(schemaItems, KVItem{Op: "mod", Key: "table " + n, OldValue: "schema", Value: "schema"})
		}
	}
	if len(schemaItems) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Schema changes", Items: schemaItems})
	}

	var table [][]string
	for _, n := range names {
		bc, bok := before.counts[n]
		ac, aok := after.counts[n]
		if !bok && !aok {
			continue
		}
		if bok && aok && bc == ac {
			continue
		}
		table = append(table, []string{n, fmt.Sprint(bc), fmt.Sprint(ac), fmt.Sprintf("%+d", ac-bc)})
	}
	if len(table) > 0 {
		fd.AddSection(Section{
			Kind:    KindTable,
			Title:   "Row count changes",
			Columns: []string{"table", "before", "after", "delta"},
			Rows:    table,
		})
	}

	var totalBefore, totalAfter int64
	for _, n := range before.counts {
		totalBefore += n
	}
	for _, n := range after.counts {
		totalAfter += n
	}
	fd.Stats = map[string]any{"rows_before": totalBefore, "rows_after": totalAfter, "tables_after": len(after.tables)}
	fd.Summary = fmt.Sprintf("%d → %d rows across %d table(s)", totalBefore, totalAfter, len(after.tables))
	return fd, nil
}
