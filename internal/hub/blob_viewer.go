// Boundary contract (docs/07-hub-and-store-boundary.md): Hub blob viewers read
// file bytes through internal/manifest and internal/chunk (via store.Store)
// without duplicating VCS storage logic.

package hub

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html/template"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/parquet-go/parquet-go"
	_ "modernc.org/sqlite"

	"github.com/lobsterco/furl/internal/chunk"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

const (
	blobMaxTextBytes         = 512 << 10
	blobMaxStructuredBytes   = 16 << 20
	blobMaxSafetensorsHdr    = 4 << 20
	blobMaxDuckDBBytes       = 64 << 20
	blobMaxSampleRows        = 100
	blobMaxSQLiteRows        = 50
	blobMaxSQLiteTables      = 50
	blobMaxArchiveEntries    = 500
	blobMaxArchiveDecompress = 64 << 20
	blobMaxPDFDecompress     = 16 << 20
	blobMaxPDFStreams        = 64
	blobMaxPDFTextBytes      = 256 << 10
)

// BlobView holds the server-inspected presentation payload rendered by blob.html.
type BlobView struct {
	Kind       string // "tabular"|"sqlite"|"tensors"|"notebook"|"image"|"audio"|"pdf"|"archive"|"markdown"|"json"|"code"|"symlink"|"binary"
	FormatName string // human pill label, e.g. "Parquet", "SQLite", "Safetensors", "Python"
	Summary    string // concise 1-line summary shown in header bar
	Warning    string // optional non-fatal notice (e.g. file too large for server preview)
	Truncated  bool
	RawInline  bool // true when /raw/ renders inline in-browser (label "Raw"); false renders as "Download"

	// Code / Text / Markdown / JSON
	TextPreview  string
	Lines        []string
	LineCount    int
	RenderedHTML template.HTML
	PrettyJSON   string

	// Image & Audio
	IsSVG      bool
	ImgWidth   int
	ImgHeight  int
	AudioMeta  []KVBadge
	AudioReady bool

	// Tabular (Parquet, CSV, TSV, JSONL) + DuckDB-WASM
	Columns         []BlobColumn
	Rows            [][]string
	TotalRows       int64
	RowCountExact   bool
	SampleTruncated bool
	DuckDBEnabled   bool
	DuckDBFormat    string // "parquet"|"csv"|"tsv"|"jsonl"
	DuckDBFileName  string
	DefaultSQL      string

	// SQLite
	SQLiteTables []SQLiteTableView

	// ML Tensors (Safetensors, NPZ, NPY)
	TensorMeta   []KVBadge
	Tensors      []TensorRow
	TotalTensors int
	TotalParams  int64

	// Jupyter Notebook
	Cells []NotebookCellView

	// PDF
	PDFReady bool
	PDFMeta  []KVBadge
	PDFText  string

	// Archives (ZIP, tar.gz, tgz)
	ArchiveEntries    []ArchiveEntryView
	ArchiveTotalFiles int
	ArchiveTotalBytes int64
	ArchiveTruncated  bool
}

type KVBadge struct {
	Key   string
	Value string
}

type BlobColumn struct {
	Name string
	Type string
}

type SQLiteTableView struct {
	Name      string
	RowCount  int64
	DDL       string
	Columns   []string
	Rows      [][]string
	Truncated bool
}

type TensorRow struct {
	Name   string
	DType  string
	Shape  string
	Params int64
	Bytes  int64
}

type NotebookCellView struct {
	Index       int
	CellType    string // "markdown"|"code"|"raw"
	ExecCount   string
	Markdown    template.HTML
	Source      string
	SourceLines []string
	Outputs     []NotebookOutputView
}

type NotebookOutputView struct {
	Kind       string // "stream"|"image"|"audio"|"json"|"text"|"error"
	Text       string
	Lines      []string
	ImageURI   template.URL
	AudioURI   template.URL
	PrettyJSON string
}

type ArchiveEntryView struct {
	Name           string
	Size           int64
	CompressedSize int64
	HasCompressed  bool
	IsDir          bool
}

// rawContentTypeForPath returns the safe Content-Type and whether /raw/ should
// render inline in the browser (false forces Content-Disposition: attachment).
// HTML/XML/JS-active markup files intentionally remain attachment-only to
// eliminate same-origin active-content risk alongside the sandbox CSP.
func rawContentTypeForPath(filePath string) (contentType string, inline bool) {
	base := strings.ToLower(path.Base(filePath))
	switch base {
	case "makefile", "justfile", "dockerfile", "license", "version", "readme", "changelog",
		".gitignore", ".furlignore", ".gitattributes", ".editorconfig", "allowed_signers":
		return "text/plain; charset=utf-8", true
	}
	switch strings.ToLower(path.Ext(filePath)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".webp":
		return "image/webp", true
	case ".gif":
		return "image/gif", true
	case ".svg":
		return "image/svg+xml", true
	case ".wav":
		return "audio/wav", true
	case ".mp3":
		return "audio/mpeg", true
	case ".ogg":
		return "audio/ogg", true
	case ".flac":
		return "audio/flac", true
	case ".m4a":
		return "audio/mp4", true
	case ".pdf":
		return "application/pdf", true
	case ".txt", ".md", ".markdown", ".csv", ".tsv", ".json", ".jsonl", ".ndjson", ".ipynb",
		".py", ".go", ".ts", ".tsx", ".js", ".jsx", ".rs", ".c", ".h", ".cpp", ".hpp",
		".java", ".kt", ".rb", ".sh", ".bash", ".zsh", ".yaml", ".yml", ".toml", ".sql",
		".css", ".tf", ".hcl", ".view", ".ini", ".cfg", ".conf", ".proto", ".mod", ".sum", ".log":
		return "text/plain; charset=utf-8", true
	default:
		return "application/octet-stream", false
	}
}

// buildBlobView inspects one file entry at ref and returns a structured,
// XSS-safe BlobView for blob.html.
func buildBlobView(ctx context.Context, st store.Store, entry manifest.Entry, filePath string, enableDuckDB bool) *BlobView {
	_, rawInline := rawContentTypeForPath(filePath)
	v := buildBlobViewInner(ctx, st, entry, filePath, enableDuckDB)
	v.RawInline = rawInline
	return v
}

func buildBlobViewInner(ctx context.Context, st store.Store, entry manifest.Entry, filePath string, enableDuckDB bool) *BlobView {
	if entry.IsSymlink() {
		return &BlobView{
			Kind:       "symlink",
			FormatName: "Symlink",
			Summary:    "symbolic link",
		}
	}

	lowerPath := strings.ToLower(filePath)
	ext := strings.ToLower(path.Ext(filePath))
	baseName := path.Base(filePath)

	switch {
	case ext == ".parquet":
		return buildParquetView(ctx, st, entry, baseName, enableDuckDB)
	case ext == ".csv" || ext == ".tsv":
		return buildDelimitedView(ctx, st, entry, baseName, ext, enableDuckDB)
	case ext == ".jsonl" || ext == ".ndjson":
		return buildJSONLView(ctx, st, entry, baseName, enableDuckDB)
	case ext == ".sqlite" || ext == ".sqlite3" || ext == ".db":
		return buildSQLiteView(ctx, st, entry)
	case ext == ".safetensors":
		return buildSafetensorsView(ctx, st, entry)
	case ext == ".npz":
		return buildNPZView(ctx, st, entry)
	case ext == ".npy":
		return buildNPYView(ctx, st, entry, baseName)
	case ext == ".ipynb":
		return buildNotebookView(ctx, st, entry)
	case ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".webp" || ext == ".gif" || ext == ".svg":
		return buildImageView(ctx, st, entry, ext)
	case ext == ".wav" || ext == ".mp3" || ext == ".ogg" || ext == ".flac" || ext == ".m4a":
		return buildAudioView(ctx, st, entry, ext)
	case ext == ".pdf":
		return buildPDFView(ctx, st, entry)
	case ext == ".zip":
		return buildZipView(ctx, st, entry)
	case strings.HasSuffix(lowerPath, ".tar.gz") || ext == ".tgz":
		return buildTarGzView(ctx, st, entry)
	case ext == ".md" || ext == ".markdown":
		return buildMarkdownView(ctx, st, entry)
	case ext == ".json":
		return buildJSONView(ctx, st, entry)
	default:
		return buildTextOrBinaryView(ctx, st, entry, filePath)
	}
}

// readEntryPrefix reads at most maxBytes from entry without locating chunk
// indexes past the prefix window — critical for header-only reads on multi-GB
// Safetensors checkpoints and defending against untrusted manifest sizes.
func readEntryPrefix(ctx context.Context, st store.Store, entry manifest.Entry, maxBytes int64) ([]byte, bool, error) {
	if entry.Size == 0 || len(entry.Chunks) == 0 {
		return nil, false, nil
	}
	subEntry := entry
	if maxBytes > 0 {
		// Each FastCDC chunk is at least DefaultMinBytes (16 KiB) except the tail,
		// so bounding the chunk list avoids scanning huge chunk lists on 40 GB files.
		maxChunks := int(maxBytes/chunk.DefaultMinBytes) + 4
		if maxChunks < len(subEntry.Chunks) {
			subEntry.Chunks = subEntry.Chunks[:maxChunks]
		}
		b, err := readEntryBytes(ctx, st, subEntry, maxBytes+1)
		if err != nil {
			return nil, false, err
		}
		truncated := int64(len(b)) > maxBytes || entry.Size > maxBytes
		if int64(len(b)) > maxBytes {
			b = b[:maxBytes]
		}
		return b, truncated, nil
	}
	b, err := readEntryBytes(ctx, st, entry, 0)
	return b, false, err
}

// trimIncompleteUTF8 strips up to 3 trailing bytes of a split multi-byte UTF-8
// rune when a preview was truncated at an arbitrary byte boundary.
func trimIncompleteUTF8(raw []byte, truncated bool) []byte {
	if !truncated || len(raw) == 0 {
		return raw
	}
	for i := 0; i < 3 && len(raw) > 0; i++ {
		if utf8.Valid(raw) {
			return raw
		}
		// Only trim if the last byte looks like an incomplete UTF-8 sequence.
		last := raw[len(raw)-1]
		if last&0x80 == 0 {
			break
		}
		raw = raw[:len(raw)-1]
	}
	return raw
}

func checkedMulInt64(a, b int64) (int64, bool) {
	if a < 0 || b < 0 {
		return 0, false
	}
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64, false
	}
	return a * b, true
}

func checkedAddInt64(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// --- 1. Tabular (Parquet, CSV, TSV, JSONL) + DuckDB-WASM ---

func sqlQuoteIdent(name string) string {
	return "'" + strings.ReplaceAll(name, "'", "''") + "'"
}

func buildParquetView(ctx context.Context, st store.Store, entry manifest.Entry, baseName string, enableDuckDB bool) *BlobView {
	v := &BlobView{
		Kind:           "tabular",
		FormatName:     "Parquet",
		DuckDBEnabled:  enableDuckDB && entry.Size > 0 && entry.Size <= blobMaxDuckDBBytes,
		DuckDBFormat:   "parquet",
		DuckDBFileName: baseName,
		DefaultSQL:     fmt.Sprintf("SELECT *\nFROM %s\nLIMIT 100;", sqlQuoteIdent(baseName)),
	}
	if entry.Size > blobMaxStructuredBytes {
		if v.DuckDBEnabled {
			v.Warning = fmt.Sprintf("File is %s (> 16 MiB server preview cap) — run DuckDB SQL in your browser below or `furl fetch` locally.", formatBytes(entry.Size))
		} else {
			v.Warning = fmt.Sprintf("File is %s (> 16 MiB server preview cap) — download or run `furl fetch` locally.", formatBytes(entry.Size))
		}
		v.Summary = "Apache Parquet dataset"
		return v
	}
	raw, err := readEntryBytes(ctx, st, entry, blobMaxStructuredBytes+1)
	if err != nil || int64(len(raw)) > blobMaxStructuredBytes {
		v.Warning = "Could not load Parquet preview from storage."
		return v
	}
	pf, err := parquet.OpenFile(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		v.Warning = fmt.Sprintf("Parquet parse error: %v", err)
		return v
	}
	schema := pf.Schema()
	fields := schema.Fields()
	for _, f := range fields {
		typ := f.Type().String()
		v.Columns = append(v.Columns, BlobColumn{Name: f.Name(), Type: typ})
	}
	v.TotalRows = pf.NumRows()
	v.RowCountExact = true

	// Read sample rows (up to blobMaxSampleRows).
	reader := parquet.NewReader(bytes.NewReader(raw))
	defer func() { _ = reader.Close() }()
	for len(v.Rows) < blobMaxSampleRows {
		rowMap := map[string]any{}
		if err := reader.Read(&rowMap); err != nil {
			break
		}
		row := make([]string, len(fields))
		for i, f := range fields {
			row[i] = formatCellValue(rowMap[f.Name()])
		}
		v.Rows = append(v.Rows, row)
	}
	v.SampleTruncated = v.TotalRows > int64(len(v.Rows))
	v.Summary = fmt.Sprintf("%d column(s) · %d row(s) · %d row group(s)", len(v.Columns), v.TotalRows, len(pf.RowGroups()))
	return v
}

func buildDelimitedView(ctx context.Context, st store.Store, entry manifest.Entry, baseName, ext string, enableDuckDB bool) *BlobView {
	isTSV := ext == ".tsv"
	fmtName := "CSV"
	duckFmt := "csv"
	delim := ','
	if isTSV {
		fmtName = "TSV"
		duckFmt = "tsv"
		delim = '\t'
	}
	v := &BlobView{
		Kind:           "tabular",
		FormatName:     fmtName,
		DuckDBEnabled:  enableDuckDB && entry.Size > 0 && entry.Size <= blobMaxDuckDBBytes,
		DuckDBFormat:   duckFmt,
		DuckDBFileName: baseName,
		DefaultSQL:     fmt.Sprintf("SELECT *\nFROM %s\nLIMIT 100;", sqlQuoteIdent(baseName)),
	}
	raw, truncated, err := readEntryPrefix(ctx, st, entry, blobMaxTextBytes)
	if err != nil {
		v.Warning = "Could not load file preview."
		return v
	}
	v.Truncated = truncated
	cr := csv.NewReader(bytes.NewReader(raw))
	cr.Comma = delim
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true

	header, err := cr.Read()
	if err != nil {
		return buildTextOrBinaryView(ctx, st, entry, baseName)
	}
	for _, col := range header {
		v.Columns = append(v.Columns, BlobColumn{Name: col})
	}
	var totalRows int64
	for {
		rec, rerr := cr.Read()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			// Truncated last line when prefix hit cap is expected.
			if truncated {
				break
			}
			break
		}
		totalRows++
		if len(v.Rows) < blobMaxSampleRows {
			row := make([]string, len(v.Columns))
			for i := 0; i < len(v.Columns) && i < len(rec); i++ {
				row[i] = rec[i]
			}
			v.Rows = append(v.Rows, row)
		}
	}
	v.TotalRows = totalRows
	v.RowCountExact = !truncated
	v.SampleTruncated = truncated || totalRows > int64(len(v.Rows))
	rawClean := trimIncompleteUTF8(raw, truncated)
	if !bytes.ContainsRune(rawClean, 0) && utf8.Valid(rawClean) {
		v.Lines = splitPreviewLines(string(rawClean))
		v.LineCount = len(v.Lines)
	}
	if v.RowCountExact {
		v.Summary = fmt.Sprintf("%d column(s) · %d row(s)", len(v.Columns), v.TotalRows)
	} else {
		v.Summary = fmt.Sprintf("%d column(s) · %d+ rows (first 512 KiB sampled)", len(v.Columns), v.TotalRows)
	}
	return v
}

func buildJSONLView(ctx context.Context, st store.Store, entry manifest.Entry, baseName string, enableDuckDB bool) *BlobView {
	v := &BlobView{
		Kind:           "tabular",
		FormatName:     "JSONL",
		DuckDBEnabled:  enableDuckDB && entry.Size > 0 && entry.Size <= blobMaxDuckDBBytes,
		DuckDBFormat:   "jsonl",
		DuckDBFileName: baseName,
		DefaultSQL:     fmt.Sprintf("SELECT *\nFROM read_json_auto(%s)\nLIMIT 100;", sqlQuoteIdent(baseName)),
	}
	raw, truncated, err := readEntryPrefix(ctx, st, entry, blobMaxTextBytes)
	if err != nil {
		return buildTextOrBinaryView(ctx, st, entry, baseName)
	}
	v.Truncated = truncated
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	colSet := map[string]bool{}
	var colOrder []string
	var parsed []map[string]any
	var totalRows int64
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		totalRows++
		if len(parsed) < blobMaxSampleRows {
			parsed = append(parsed, obj)
			keys := make([]string, 0, len(obj))
			for k := range obj {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if !colSet[k] {
					colSet[k] = true
					colOrder = append(colOrder, k)
				}
			}
		}
	}
	if len(parsed) == 0 {
		return buildTextOrBinaryView(ctx, st, entry, baseName)
	}
	for _, k := range colOrder {
		v.Columns = append(v.Columns, BlobColumn{Name: k})
	}
	for _, obj := range parsed {
		row := make([]string, len(colOrder))
		for i, k := range colOrder {
			row[i] = formatCellValue(obj[k])
		}
		v.Rows = append(v.Rows, row)
	}
	v.TotalRows = totalRows
	v.RowCountExact = !truncated
	v.SampleTruncated = truncated || totalRows > int64(len(v.Rows))
	rawClean := trimIncompleteUTF8(raw, truncated)
	if !bytes.ContainsRune(rawClean, 0) && utf8.Valid(rawClean) {
		v.Lines = splitPreviewLines(string(rawClean))
		v.LineCount = len(v.Lines)
	}
	v.Summary = fmt.Sprintf("%d field(s) · %d record(s)", len(v.Columns), v.TotalRows)
	return v
}

func formatCellValue(val any) string {
	if val == nil {
		return "NULL"
	}
	switch x := val.(type) {
	case string:
		return x
	case []byte:
		if utf8.Valid(x) && !bytes.ContainsRune(x, 0) {
			return string(x)
		}
		return fmt.Sprintf("<%d bytes>", len(x))
	case float64:
		return strconv.FormatFloat(x, 'g', 6, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'g', 6, 32)
	default:
		b, err := json.Marshal(x)
		if err == nil && (strings.HasPrefix(string(b), "{") || strings.HasPrefix(string(b), "[")) {
			return string(b)
		}
		return fmt.Sprint(x)
	}
}

// --- 2. SQLite ---

func buildSQLiteView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	v := &BlobView{
		Kind:       "sqlite",
		FormatName: "SQLite",
	}
	if entry.Size > blobMaxStructuredBytes {
		v.Warning = fmt.Sprintf("SQLite database is %s (> 16 MiB preview cap) — download or `furl fetch` to inspect locally.", formatBytes(entry.Size))
		return v
	}
	raw, err := readEntryBytes(ctx, st, entry, blobMaxStructuredBytes+1)
	if err != nil || int64(len(raw)) > blobMaxStructuredBytes {
		v.Warning = "Could not load SQLite file from storage."
		return v
	}
	tmp, err := os.CreateTemp("", "furl-hub-sqlite-*.sqlite")
	if err != nil {
		v.Warning = "Could not create temp file for SQLite preview."
		return v
	}
	tmpPath := tmp.Name()
	_, werr := tmp.Write(raw)
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()
	if werr != nil {
		v.Warning = "Could not stage SQLite file."
		return v
	}

	sqliteURI := "file:" + url.PathEscape(tmpPath) + "?mode=ro&immutable=1"
	sdb, err := sql.Open("sqlite", sqliteURI)
	if err != nil {
		v.Warning = fmt.Sprintf("SQLite open error: %v", err)
		return v
	}
	defer func() { _ = sdb.Close() }()
	_, _ = sdb.ExecContext(ctx, `PRAGMA trusted_schema = OFF; PRAGMA query_only = ON;`)

	trows, err := sdb.QueryContext(ctx, `
		SELECT name, COALESCE(sql, '')
		FROM sqlite_master
		WHERE type = 'table'
		  AND name NOT LIKE 'sqlite_%'
		  AND UPPER(COALESCE(sql, '')) NOT LIKE 'CREATE VIRTUAL TABLE%'
		ORDER BY name ASC
		LIMIT ?
	`, blobMaxSQLiteTables+1)
	if err != nil {
		v.Warning = fmt.Sprintf("Not a valid SQLite database: %v", err)
		return v
	}
	defer func() { _ = trows.Close() }()

	type tableMeta struct {
		name string
		ddl  string
	}
	var metas []tableMeta
	for trows.Next() {
		var m tableMeta
		if err := trows.Scan(&m.name, &m.ddl); err == nil {
			metas = append(metas, m)
		}
	}
	if len(metas) > blobMaxSQLiteTables {
		metas = metas[:blobMaxSQLiteTables]
		v.Warning = fmt.Sprintf("Showing first %d tables — download or `furl fetch` to inspect the full SQLite database.", blobMaxSQLiteTables)
	}

	var totalRows int64
	for _, m := range metas {
		quoted := `"` + strings.ReplaceAll(m.name, `"`, `""`) + `"`
		tv := SQLiteTableView{
			Name: m.name,
			DDL:  m.ddl,
		}
		_ = sdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoted).Scan(&tv.RowCount)
		totalRows += tv.RowCount

		qrows, qerr := sdb.QueryContext(ctx, fmt.Sprintf(`SELECT * FROM %s LIMIT %d`, quoted, blobMaxSQLiteRows))
		if qerr == nil {
			cols, _ := qrows.Columns()
			tv.Columns = cols
			for qrows.Next() {
				dest := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range dest {
					ptrs[i] = &dest[i]
				}
				if serr := qrows.Scan(ptrs...); serr == nil {
					row := make([]string, len(cols))
					for i, cell := range dest {
						row[i] = formatCellValue(cell)
					}
					tv.Rows = append(tv.Rows, row)
				}
			}
			_ = qrows.Close()
		}
		tv.Truncated = tv.RowCount > int64(len(tv.Rows))
		v.SQLiteTables = append(v.SQLiteTables, tv)
	}
	v.Summary = fmt.Sprintf("%d table(s) · %d total row(s)", len(v.SQLiteTables), totalRows)
	return v
}

// --- 3. ML Tensors (Safetensors, NPZ, NPY) ---

func buildSafetensorsView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	v := &BlobView{
		Kind:       "tensors",
		FormatName: "Safetensors",
	}
	// Header-only prefix read! Only pulls the first chunk(s) even on a 40 GB checkpoint.
	raw, _, err := readEntryPrefix(ctx, st, entry, blobMaxSafetensorsHdr)
	if err != nil || len(raw) < 8 {
		v.Warning = "Could not read Safetensors header."
		return v
	}
	hdrLen := binary.LittleEndian.Uint64(raw[:8])
	if hdrLen == 0 || hdrLen > uint64(len(raw)-8) {
		v.Warning = fmt.Sprintf("Safetensors header (%d bytes) exceeds preview buffer.", hdrLen)
		return v
	}
	var hdr map[string]json.RawMessage
	if err := json.Unmarshal(raw[8:8+hdrLen], &hdr); err != nil {
		v.Warning = fmt.Sprintf("Invalid Safetensors JSON header: %v", err)
		return v
	}

	if metaRaw, ok := hdr["__metadata__"]; ok {
		var meta map[string]string
		if json.Unmarshal(metaRaw, &meta) == nil {
			keys := make([]string, 0, len(meta))
			for k := range meta {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				v.TensorMeta = append(v.TensorMeta, KVBadge{Key: k, Value: meta[k]})
			}
		}
	}

	names := make([]string, 0, len(hdr))
	for k := range hdr {
		if k != "__metadata__" {
			names = append(names, k)
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var info struct {
			DType       string  `json:"dtype"`
			Shape       []int64 `json:"shape"`
			DataOffsets []int64 `json:"data_offsets"`
		}
		if err := json.Unmarshal(hdr[name], &info); err != nil {
			continue
		}
		params := int64(1)
		if len(info.Shape) == 0 {
			params = 0
		}
		shapeParts := make([]string, len(info.Shape))
		for i, dim := range info.Shape {
			if p, ok := checkedMulInt64(params, dim); ok {
				params = p
			} else {
				params = 0
			}
			shapeParts[i] = strconv.FormatInt(dim, 10)
		}
		var nbytes int64
		if len(info.DataOffsets) == 2 && info.DataOffsets[0] >= 0 && info.DataOffsets[1] >= info.DataOffsets[0] {
			nbytes = info.DataOffsets[1] - info.DataOffsets[0]
		}
		v.TotalParams = checkedAddInt64(v.TotalParams, params)
		v.Tensors = append(v.Tensors, TensorRow{
			Name:   name,
			DType:  info.DType,
			Shape:  "[" + strings.Join(shapeParts, ", ") + "]",
			Params: params,
			Bytes:  nbytes,
		})
	}
	v.TotalTensors = len(v.Tensors)
	v.Summary = fmt.Sprintf("%d tensor(s) · %s params (header-only byte-range inspect)", v.TotalTensors, formatParamCount(v.TotalParams))
	return v
}

var (
	npyDescrRE = regexp.MustCompile(`'descr'\s*:\s*'([^']+)'`)
	npyShapeRE = regexp.MustCompile(`'shape'\s*:\s*\(([^)]*)\)`)
)

func parseNPYHeader(raw []byte) (dtype, shape string, params int64, ok bool) {
	if len(raw) < 10 || !bytes.HasPrefix(raw, []byte("\x93NUMPY")) {
		return "", "", 0, false
	}
	major := raw[6]
	var hdrLen uint64
	var hdrStart uint64
	switch major {
	case 1:
		hdrLen = uint64(binary.LittleEndian.Uint16(raw[8:10]))
		hdrStart = 10
	case 2, 3:
		if len(raw) < 12 {
			return "", "", 0, false
		}
		hdrLen = uint64(binary.LittleEndian.Uint32(raw[8:12]))
		hdrStart = 12
	default:
		return "", "", 0, false
	}
	if hdrStart > uint64(len(raw)) || hdrLen > uint64(len(raw))-hdrStart {
		return "", "", 0, false
	}
	dict := string(raw[hdrStart : hdrStart+hdrLen])
	if m := npyDescrRE.FindStringSubmatch(dict); len(m) == 2 {
		dtype = m[1]
	}
	if m := npyShapeRE.FindStringSubmatch(dict); len(m) == 2 {
		rawShape := strings.TrimSpace(m[1])
		if rawShape == "" {
			shape = "[]"
			params = 1
		} else {
			parts := strings.Split(rawShape, ",")
			var dims []string
			params = 1
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p == "" {
					continue
				}
				dims = append(dims, p)
				if n, err := strconv.ParseInt(p, 10, 64); err == nil {
					if mul, ok := checkedMulInt64(params, n); ok {
						params = mul
					} else {
						params = 0
					}
				}
			}
			shape = "[" + strings.Join(dims, ", ") + "]"
		}
	}
	return dtype, shape, params, true
}

func buildNPZView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	v := &BlobView{
		Kind:       "tensors",
		FormatName: "NumPy NPZ",
	}
	if entry.Size > blobMaxStructuredBytes {
		v.Warning = fmt.Sprintf("NPZ archive is %s (> 16 MiB preview cap).", formatBytes(entry.Size))
		return v
	}
	raw, err := readEntryBytes(ctx, st, entry, blobMaxStructuredBytes+1)
	if err != nil || int64(len(raw)) > blobMaxStructuredBytes {
		v.Warning = "Could not read NPZ archive."
		return v
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		v.Warning = fmt.Sprintf("Invalid NPZ zip archive: %v", err)
		return v
	}
	totalFiles := len(zr.File)
	files := zr.File
	if len(files) > blobMaxArchiveEntries {
		files = files[:blobMaxArchiveEntries]
		v.Warning = fmt.Sprintf("Showing first %d of %d arrays in NPZ archive.", blobMaxArchiveEntries, totalFiles)
	}
	for _, f := range files {
		rc, oerr := f.Open()
		if oerr != nil {
			continue
		}
		hdrBuf, _ := io.ReadAll(io.LimitReader(rc, 4096))
		_ = rc.Close()
		dtype, shape, params, ok := parseNPYHeader(hdrBuf)
		if !ok {
			dtype = "raw"
			shape = "—"
		}
		v.TotalParams = checkedAddInt64(v.TotalParams, params)
		v.Tensors = append(v.Tensors, TensorRow{
			Name:   strings.TrimSuffix(f.Name, ".npy"),
			DType:  dtype,
			Shape:  shape,
			Params: params,
			Bytes:  clampUint64ToInt64(f.UncompressedSize64),
		})
	}
	sort.Slice(v.Tensors, func(i, j int) bool { return v.Tensors[i].Name < v.Tensors[j].Name })
	v.TotalTensors = totalFiles
	v.Summary = fmt.Sprintf("%d array(s) · %s elements", v.TotalTensors, formatParamCount(v.TotalParams))
	return v
}

func buildNPYView(ctx context.Context, st store.Store, entry manifest.Entry, baseName string) *BlobView {
	v := &BlobView{
		Kind:       "tensors",
		FormatName: "NumPy NPY",
	}
	raw, _, err := readEntryPrefix(ctx, st, entry, 64<<10)
	if err != nil {
		v.Warning = "Could not read NPY header."
		return v
	}
	dtype, shape, params, ok := parseNPYHeader(raw)
	if !ok {
		v.Warning = "Invalid NPY header."
		return v
	}
	v.TotalTensors = 1
	v.TotalParams = params
	v.Tensors = []TensorRow{{
		Name:   strings.TrimSuffix(baseName, ".npy"),
		DType:  dtype,
		Shape:  shape,
		Params: params,
		Bytes:  entry.Size,
	}}
	v.Summary = fmt.Sprintf("%s %s · %s elements", dtype, shape, formatParamCount(params))
	return v
}

func formatParamCount(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return strconv.FormatInt(n, 10)
	}
}

// --- 4. Jupyter Notebook (.ipynb) ---

var (
	nbBase64RE      = regexp.MustCompile(`^[A-Za-z0-9+/=\s]+$`)
	nbAudioDataURIR = regexp.MustCompile(`data:audio/(wav|mpeg|ogg|mp3);base64,([A-Za-z0-9+/=]+)`)
)

func joinNotebookSource(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var lines []string
	if json.Unmarshal(raw, &lines) == nil {
		return strings.Join(lines, "")
	}
	return ""
}

func buildNotebookView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	v := &BlobView{
		Kind:       "notebook",
		FormatName: "Jupyter Notebook",
	}
	if entry.Size > blobMaxStructuredBytes {
		v.Warning = fmt.Sprintf("Notebook is %s (> 16 MiB preview cap).", formatBytes(entry.Size))
		return v
	}
	raw, err := readEntryBytes(ctx, st, entry, blobMaxStructuredBytes+1)
	if err != nil || int64(len(raw)) > blobMaxStructuredBytes {
		v.Warning = "Could not load notebook."
		return v
	}
	var nb struct {
		Cells []struct {
			CellType       string          `json:"cell_type"`
			ExecutionCount *int            `json:"execution_count"`
			Source         json.RawMessage `json:"source"`
			Outputs        []struct {
				OutputType string                     `json:"output_type"`
				Name       string                     `json:"name"`
				Text       json.RawMessage            `json:"text"`
				Ename      string                     `json:"ename"`
				Evalue     string                     `json:"evalue"`
				Data       map[string]json.RawMessage `json:"data"`
			} `json:"outputs"`
		} `json:"cells"`
	}
	if err := json.Unmarshal(raw, &nb); err != nil {
		v.Warning = fmt.Sprintf("Invalid Jupyter notebook JSON: %v", err)
		return v
	}

	codeCells, mdCells := 0, 0
	for i, c := range nb.Cells {
		src := joinNotebookSource(c.Source)
		cv := NotebookCellView{
			Index:       i + 1,
			CellType:    c.CellType,
			Source:      src,
			SourceLines: splitPreviewLines(src),
		}
		if c.ExecutionCount != nil {
			cv.ExecCount = strconv.Itoa(*c.ExecutionCount)
		}
		switch c.CellType {
		case "markdown":
			mdCells++
			cv.Markdown = renderMarkdownHTML(src)
		case "code":
			codeCells++
			for _, out := range c.Outputs {
				switch out.OutputType {
				case "stream":
					txt := joinNotebookSource(out.Text)
					cv.Outputs = append(cv.Outputs, NotebookOutputView{
						Kind:  "stream",
						Text:  txt,
						Lines: splitPreviewLines(txt),
					})
				case "error":
					txt := strings.TrimSpace(out.Ename + ": " + out.Evalue)
					cv.Outputs = append(cv.Outputs, NotebookOutputView{
						Kind:  "error",
						Text:  txt,
						Lines: splitPreviewLines(txt),
					})
				case "display_data", "execute_result":
					added := false
					for _, mime := range []string{"image/png", "image/jpeg", "image/webp"} {
						if imgRaw, ok := out.Data[mime]; ok {
							b64 := strings.TrimSpace(joinNotebookSource(imgRaw))
							if b64 != "" && nbBase64RE.MatchString(b64) {
								clean := strings.Map(func(r rune) rune {
									if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
										return -1
									}
									return r
								}, b64)
								cv.Outputs = append(cv.Outputs, NotebookOutputView{
									Kind:     "image",
									ImageURI: template.URL("data:" + mime + ";base64," + clean),
								})
								added = true
							}
						}
					}
					// Safely extract audio data URIs without ever injecting arbitrary HTML!
					if htmlRaw, ok := out.Data["text/html"]; ok {
						htmlStr := joinNotebookSource(htmlRaw)
						if m := nbAudioDataURIR.FindStringSubmatch(htmlStr); len(m) == 3 {
							cv.Outputs = append(cv.Outputs, NotebookOutputView{
								Kind:     "audio",
								AudioURI: template.URL("data:audio/" + m[1] + ";base64," + m[2]),
							})
							added = true
						}
					}
					if jsonRaw, ok := out.Data["application/json"]; ok {
						var pretty bytes.Buffer
						if json.Indent(&pretty, jsonRaw, "", "  ") == nil {
							ps := pretty.String()
							cv.Outputs = append(cv.Outputs, NotebookOutputView{
								Kind:       "json",
								PrettyJSON: ps,
								Lines:      splitPreviewLines(ps),
							})
							added = true
						}
					}
					if !added {
						if txtRaw, ok := out.Data["text/plain"]; ok {
							txt := joinNotebookSource(txtRaw)
							cv.Outputs = append(cv.Outputs, NotebookOutputView{
								Kind:  "text",
								Text:  txt,
								Lines: splitPreviewLines(txt),
							})
						}
					}
				}
			}
		}
		v.Cells = append(v.Cells, cv)
	}
	v.Summary = fmt.Sprintf("%d cell(s) (%d code, %d markdown)", len(v.Cells), codeCells, mdCells)
	return v
}

// --- 5. Image & SVG ---

func buildImageView(ctx context.Context, st store.Store, entry manifest.Entry, ext string) *BlobView {
	v := &BlobView{
		Kind:       "image",
		FormatName: strings.ToUpper(strings.TrimPrefix(ext, ".")),
		IsSVG:      ext == ".svg",
	}
	if ext == ".svg" {
		v.Summary = fmt.Sprintf("Vector SVG (%s)", formatBytes(entry.Size))
		if raw, trunc, err := readEntryPrefix(ctx, st, entry, blobMaxTextBytes); err == nil {
			raw = trimIncompleteUTF8(raw, trunc)
			if utf8.Valid(raw) {
				v.TextPreview = string(raw)
				v.Lines = splitPreviewLines(v.TextPreview)
				v.LineCount = len(v.Lines)
				v.Truncated = trunc
			}
		}
		return v
	}
	if raw, _, err := readEntryPrefix(ctx, st, entry, 256<<10); err == nil {
		if cfg, format, derr := image.DecodeConfig(bytes.NewReader(raw)); derr == nil {
			v.ImgWidth = cfg.Width
			v.ImgHeight = cfg.Height
			v.Summary = fmt.Sprintf("%d × %d %s (%s)", cfg.Width, cfg.Height, strings.ToUpper(format), formatBytes(entry.Size))
			return v
		}
	}
	v.Summary = fmt.Sprintf("Image (%s)", formatBytes(entry.Size))
	return v
}

// --- 6. Audio ---

func buildAudioView(ctx context.Context, st store.Store, entry manifest.Entry, ext string) *BlobView {
	v := &BlobView{
		Kind:       "audio",
		FormatName: strings.ToUpper(strings.TrimPrefix(ext, ".")) + " Audio",
		AudioReady: entry.Size <= blobMaxDuckDBBytes,
	}
	if ext == ".wav" {
		if raw, _, err := readEntryPrefix(ctx, st, entry, 1024); err == nil && len(raw) >= 44 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WAVE" {
			channels := binary.LittleEndian.Uint16(raw[22:24])
			sampleRate := binary.LittleEndian.Uint32(raw[24:28])
			byteRate := binary.LittleEndian.Uint32(raw[28:32])
			bitsPerSample := binary.LittleEndian.Uint16(raw[34:36])
			v.AudioMeta = append(v.AudioMeta,
				KVBadge{Key: "Sample rate", Value: fmt.Sprintf("%d Hz", sampleRate)},
				KVBadge{Key: "Channels", Value: fmt.Sprintf("%d", channels)},
				KVBadge{Key: "Bit depth", Value: fmt.Sprintf("%d-bit", bitsPerSample)},
			)
			if byteRate > 0 && entry.Size > 44 {
				dur := float64(entry.Size-44) / float64(byteRate)
				v.AudioMeta = append(v.AudioMeta, KVBadge{Key: "Duration", Value: fmt.Sprintf("%.2fs", dur)})
				v.Summary = fmt.Sprintf("%.2fs · %d Hz · %d ch · %d-bit WAV", dur, sampleRate, channels, bitsPerSample)
				return v
			}
		}
	}
	v.Summary = fmt.Sprintf("%s (%s)", v.FormatName, formatBytes(entry.Size))
	return v
}

// --- 7. PDF ---

var (
	hubPDFVersionRE = regexp.MustCompile(`%PDF-([0-9]+\.[0-9]+)`)
	hubPDFPageRE    = regexp.MustCompile(`/Type\s*/Page\b`)
	hubPDFImageRE   = regexp.MustCompile(`/Subtype\s*/Image\b`)
	hubPDFTitleRE   = regexp.MustCompile(`/Title\s*\(([^)]{0,200})\)`)
	hubPDFAuthorRE  = regexp.MustCompile(`/Author\s*\(([^)]{0,200})\)`)
	hubPDFProdRE    = regexp.MustCompile(`/Producer\s*\(([^)]{0,200})\)`)
	hubPDFTextOpRE  = regexp.MustCompile(`\(([^()\\]*(?:\\.[^()\\]*)*)\)\s*Tj`)
)

func unescapeHubPDFStr(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				out.WriteByte('\n')
			case 'r':
				out.WriteByte('\r')
			case 't':
				out.WriteByte('\t')
			case '(', ')', '\\':
				out.WriteByte(s[i])
			default:
				out.WriteByte(s[i])
			}
			continue
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

func extractHubPDFText(raw []byte) string {
	var chunks []string
	totalText := 0
	// Extract text directly from uncompressed content or FlateDecode streams,
	// with strict cumulative decompression, stream-count, and output-size budgets
	// to defend against multi-stream zlib bombs.
	scan := func(b []byte) {
		for _, m := range hubPDFTextOpRE.FindAllSubmatch(b, 500) {
			if len(m) == 2 {
				txt := strings.TrimSpace(unescapeHubPDFStr(string(m[1])))
				if txt == "" {
					continue
				}
				if totalText+len(txt)+1 > blobMaxPDFTextBytes {
					rem := blobMaxPDFTextBytes - totalText
					if rem > 0 {
						chunks = append(chunks, string(trimIncompleteUTF8([]byte(txt[:rem]), true)))
						totalText = blobMaxPDFTextBytes
					}
					return
				}
				chunks = append(chunks, txt)
				totalText += len(txt) + 1
				if len(chunks) >= 500 {
					return
				}
			}
		}
	}
	scan(raw)
	pos := 0
	var decompressedTotal int64
	streamsChecked := 0
	for len(chunks) < 500 && totalText < blobMaxPDFTextBytes && streamsChecked < blobMaxPDFStreams && decompressedTotal < blobMaxPDFDecompress {
		idx := bytes.Index(raw[pos:], []byte("stream"))
		if idx < 0 {
			break
		}
		start := pos + idx + len("stream")
		if start < len(raw) && raw[start] == '\r' {
			start++
		}
		if start < len(raw) && raw[start] == '\n' {
			start++
		}
		endRel := bytes.Index(raw[start:], []byte("endstream"))
		if endRel < 0 {
			break
		}
		streamsChecked++
		streamBytes := raw[start : start+endRel]
		remaining := blobMaxPDFDecompress - decompressedTotal
		perStreamCap := int64(2 << 20)
		if remaining < perStreamCap {
			perStreamCap = remaining
		}
		if zr, err := zlib.NewReader(bytes.NewReader(streamBytes)); err == nil {
			dec, derr := io.ReadAll(io.LimitReader(zr, perStreamCap))
			decompressedTotal += int64(len(dec))
			if derr == nil && len(dec) > 0 {
				scan(dec)
			}
			_ = zr.Close()
		}
		pos = start + endRel + len("endstream")
	}
	return strings.Join(chunks, "\n")
}

func buildPDFView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	v := &BlobView{
		Kind:       "pdf",
		FormatName: "PDF",
	}
	if entry.Size > blobMaxStructuredBytes {
		v.Warning = fmt.Sprintf("PDF is %s (> 16 MiB preview cap).", formatBytes(entry.Size))
		return v
	}
	raw, err := readEntryBytes(ctx, st, entry, blobMaxStructuredBytes+1)
	if err != nil || int64(len(raw)) > blobMaxStructuredBytes || !bytes.HasPrefix(raw, []byte("%PDF-")) {
		v.Warning = "Could not parse PDF preview."
		return v
	}
	v.PDFReady = true
	ver := "1.x"
	if m := hubPDFVersionRE.FindSubmatch(raw[:min(64, len(raw))]); len(m) == 2 {
		ver = string(m[1])
	}
	pages := len(hubPDFPageRE.FindAllIndex(raw, -1))
	images := len(hubPDFImageRE.FindAllIndex(raw, -1))
	v.PDFMeta = append(v.PDFMeta,
		KVBadge{Key: "PDF Version", Value: ver},
		KVBadge{Key: "Pages", Value: strconv.Itoa(pages)},
		KVBadge{Key: "Embedded Images", Value: strconv.Itoa(images)},
	)
	if m := hubPDFTitleRE.FindSubmatch(raw); len(m) == 2 {
		v.PDFMeta = append(v.PDFMeta, KVBadge{Key: "Title", Value: unescapeHubPDFStr(string(m[1]))})
	}
	if m := hubPDFAuthorRE.FindSubmatch(raw); len(m) == 2 {
		v.PDFMeta = append(v.PDFMeta, KVBadge{Key: "Author", Value: unescapeHubPDFStr(string(m[1]))})
	}
	if m := hubPDFProdRE.FindSubmatch(raw); len(m) == 2 {
		v.PDFMeta = append(v.PDFMeta, KVBadge{Key: "Producer", Value: unescapeHubPDFStr(string(m[1]))})
	}
	v.PDFText = extractHubPDFText(raw)
	if v.PDFText != "" {
		v.Lines = splitPreviewLines(v.PDFText)
		v.LineCount = len(v.Lines)
	}
	v.Summary = fmt.Sprintf("PDF %s · %d page(s) · %d image(s)", ver, pages, images)
	return v
}

// --- 8. Archives (ZIP, tar.gz, tgz) ---

func buildZipView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	v := &BlobView{
		Kind:       "archive",
		FormatName: "ZIP Archive",
	}
	if entry.Size > blobMaxStructuredBytes {
		v.Warning = fmt.Sprintf("ZIP archive is %s (> 16 MiB preview cap).", formatBytes(entry.Size))
		return v
	}
	raw, err := readEntryBytes(ctx, st, entry, blobMaxStructuredBytes+1)
	if err != nil || int64(len(raw)) > blobMaxStructuredBytes {
		v.Warning = "Could not load ZIP archive."
		return v
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		v.Warning = fmt.Sprintf("Invalid ZIP archive: %v", err)
		return v
	}
	v.ArchiveTotalFiles = len(zr.File)
	for _, f := range zr.File {
		uncomp := clampUint64ToInt64(f.UncompressedSize64)
		comp := clampUint64ToInt64(f.CompressedSize64)
		v.ArchiveTotalBytes = checkedAddInt64(v.ArchiveTotalBytes, uncomp)
		if len(v.ArchiveEntries) < blobMaxArchiveEntries {
			v.ArchiveEntries = append(v.ArchiveEntries, ArchiveEntryView{
				Name:           f.Name,
				Size:           uncomp,
				CompressedSize: comp,
				HasCompressed:  true,
				IsDir:          f.FileInfo().IsDir(),
			})
		} else {
			v.ArchiveTruncated = true
		}
	}
	sort.Slice(v.ArchiveEntries, func(i, j int) bool { return v.ArchiveEntries[i].Name < v.ArchiveEntries[j].Name })
	v.Summary = fmt.Sprintf("%d entries · %s uncompressed", v.ArchiveTotalFiles, formatBytes(v.ArchiveTotalBytes))
	return v
}

func buildTarGzView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	v := &BlobView{
		Kind:       "archive",
		FormatName: "tar.gz Archive",
	}
	if entry.Size > blobMaxStructuredBytes {
		v.Warning = fmt.Sprintf("Archive is %s (> 16 MiB preview cap).", formatBytes(entry.Size))
		return v
	}
	raw, err := readEntryBytes(ctx, st, entry, blobMaxStructuredBytes+1)
	if err != nil || int64(len(raw)) > blobMaxStructuredBytes {
		v.Warning = "Could not load tar.gz archive."
		return v
	}
	gr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		v.Warning = fmt.Sprintf("Invalid gzip stream: %v", err)
		return v
	}
	defer func() { _ = gr.Close() }()

	// Bound total decompressed bytes so crafted gzip bombs cannot DoS Hub.
	lr := &io.LimitedReader{R: gr, N: blobMaxArchiveDecompress}
	tr := tar.NewReader(lr)
	for {
		hdr, terr := tr.Next()
		if terr == io.EOF {
			break
		}
		if terr != nil {
			if lr.N <= 0 {
				v.ArchiveTruncated = true
				v.Warning = fmt.Sprintf("Archive exceeds %s uncompressed preview budget — showing entries discovered so far.", formatBytes(blobMaxArchiveDecompress))
			} else {
				v.Warning = fmt.Sprintf("Archive read warning: %v", terr)
			}
			break
		}
		if len(v.ArchiveEntries) >= blobMaxArchiveEntries {
			v.ArchiveTruncated = true
			v.Warning = fmt.Sprintf("Showing first %d entries (archive contains additional entries).", blobMaxArchiveEntries)
			break
		}
		sz := hdr.Size
		if sz < 0 {
			sz = 0
		}
		v.ArchiveTotalFiles++
		v.ArchiveTotalBytes = checkedAddInt64(v.ArchiveTotalBytes, sz)
		v.ArchiveEntries = append(v.ArchiveEntries, ArchiveEntryView{
			Name:  hdr.Name,
			Size:  sz,
			IsDir: hdr.Typeflag == tar.TypeDir,
		})
	}
	sort.Slice(v.ArchiveEntries, func(i, j int) bool { return v.ArchiveEntries[i].Name < v.ArchiveEntries[j].Name })
	if v.ArchiveTruncated {
		v.Summary = fmt.Sprintf("%d+ entries · %s+ uncompressed (truncated)", v.ArchiveTotalFiles, formatBytes(v.ArchiveTotalBytes))
	} else {
		v.Summary = fmt.Sprintf("%d entries · %s uncompressed", v.ArchiveTotalFiles, formatBytes(v.ArchiveTotalBytes))
	}
	return v
}

// --- 9. Markdown, JSON & Code ---

func buildMarkdownView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	raw, truncated, err := readEntryPrefix(ctx, st, entry, blobMaxTextBytes)
	if err != nil {
		return &BlobView{Kind: "binary", FormatName: "Binary"}
	}
	raw = trimIncompleteUTF8(raw, truncated)
	if bytes.ContainsRune(raw, 0) || !utf8.Valid(raw) {
		return &BlobView{Kind: "binary", FormatName: "Binary"}
	}
	text := string(raw)
	lines := splitPreviewLines(text)
	return &BlobView{
		Kind:         "markdown",
		FormatName:   "Markdown",
		Summary:      fmt.Sprintf("%d lines", len(lines)),
		Truncated:    truncated,
		TextPreview:  text,
		Lines:        lines,
		LineCount:    len(lines),
		RenderedHTML: renderMarkdownHTML(text),
	}
}

func buildJSONView(ctx context.Context, st store.Store, entry manifest.Entry) *BlobView {
	raw, truncated, err := readEntryPrefix(ctx, st, entry, blobMaxTextBytes)
	if err != nil {
		return &BlobView{Kind: "binary", FormatName: "Binary"}
	}
	raw = trimIncompleteUTF8(raw, truncated)
	if bytes.ContainsRune(raw, 0) || !utf8.Valid(raw) {
		return &BlobView{Kind: "binary", FormatName: "Binary"}
	}
	text := string(raw)
	lines := splitPreviewLines(text)
	v := &BlobView{
		Kind:        "json",
		FormatName:  "JSON",
		Truncated:   truncated,
		TextPreview: text,
		Lines:       lines,
		LineCount:   len(lines),
		Summary:     fmt.Sprintf("%d lines", len(lines)),
	}
	if !truncated {
		var pretty bytes.Buffer
		if json.Indent(&pretty, raw, "", "  ") == nil {
			v.PrettyJSON = pretty.String()
		}
		var anyVal any
		if json.Unmarshal(raw, &anyVal) == nil {
			switch x := anyVal.(type) {
			case map[string]any:
				v.Summary = fmt.Sprintf("JSON object · %d top-level key(s) · %d lines", len(x), len(lines))
			case []any:
				v.Summary = fmt.Sprintf("JSON array · %d element(s) · %d lines", len(x), len(lines))
			}
		}
	}
	return v
}

func buildTextOrBinaryView(ctx context.Context, st store.Store, entry manifest.Entry, filePath string) *BlobView {
	raw, truncated, err := readEntryPrefix(ctx, st, entry, blobMaxTextBytes)
	if err != nil {
		return &BlobView{Kind: "binary", FormatName: "Binary", Warning: "Could not read file preview."}
	}
	raw = trimIncompleteUTF8(raw, truncated)
	if bytes.ContainsRune(raw, 0) || !utf8.Valid(raw) {
		return &BlobView{
			Kind:       "binary",
			FormatName: "Binary",
			Summary:    fmt.Sprintf("Binary blob (%s)", formatBytes(entry.Size)),
		}
	}
	text := string(raw)
	lines := splitPreviewLines(text)
	return &BlobView{
		Kind:        "code",
		FormatName:  detectCodeFormatName(filePath),
		Summary:     fmt.Sprintf("%d lines", len(lines)),
		Truncated:   truncated,
		TextPreview: text,
		Lines:       lines,
		LineCount:   len(lines),
	}
}

func splitPreviewLines(text string) []string {
	if text == "" {
		return nil
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}

func detectCodeFormatName(filePath string) string {
	base := strings.ToLower(path.Base(filePath))
	switch base {
	case "dockerfile":
		return "Dockerfile"
	case "makefile", "justfile":
		return "Makefile"
	}
	switch strings.ToLower(path.Ext(filePath)) {
	case ".go":
		return "Go"
	case ".py":
		return "Python"
	case ".ts", ".tsx":
		return "TypeScript"
	case ".js", ".jsx":
		return "JavaScript"
	case ".rs":
		return "Rust"
	case ".sql":
		return "SQL"
	case ".yaml", ".yml":
		return "YAML"
	case ".toml":
		return "TOML"
	case ".sh", ".bash", ".zsh":
		return "Shell"
	case ".html":
		return "HTML"
	case ".css":
		return "CSS"
	case ".tf":
		return "Terraform"
	case ".view":
		return "furl View"
	default:
		return "Text"
	}
}
