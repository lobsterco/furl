package diff

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

type pdfSummary struct {
	version  string
	pages    int
	images   int
	fonts    int
	title    string
	author   string
	producer string
	bytes    int64
	text     string
}

var (
	pdfVersionRE = regexp.MustCompile(`%PDF-([0-9]+\.[0-9]+)`)
	pdfPageRE    = regexp.MustCompile(`/Type\s*/Page\b`)
	pdfImageRE   = regexp.MustCompile(`/Subtype\s*/Image\b`)
	pdfFontRE    = regexp.MustCompile(`/Type\s*/Font\b`)
	pdfTitleRE   = regexp.MustCompile(`/Title\s*\(([^)]{0,200})\)`)
	pdfAuthorRE  = regexp.MustCompile(`/Author\s*\(([^)]{0,200})\)`)
	pdfProdRE    = regexp.MustCompile(`/Producer\s*\(([^)]{0,200})\)`)
	pdfTextOpRE  = regexp.MustCompile(`\(([^()\\]*(?:\\.[^()\\]*)*)\)\s*Tj`)
)

func inspectPDF(path string) (pdfSummary, bool) {
	var s pdfSummary
	if path == "" {
		return s, true
	}
	fi, err := os.Stat(path)
	if err != nil {
		return s, false
	}
	s.bytes = fi.Size()
	if fi.Size() > 32<<20 {
		return s, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return s, false
	}
	if !bytes.HasPrefix(raw, []byte("%PDF-")) {
		return s, false
	}
	if m := pdfVersionRE.FindSubmatch(raw[:min(64, len(raw))]); len(m) == 2 {
		s.version = string(m[1])
	}
	s.pages = len(pdfPageRE.FindAllIndex(raw, -1))
	s.images = len(pdfImageRE.FindAllIndex(raw, -1))
	s.fonts = len(pdfFontRE.FindAllIndex(raw, -1))
	if m := pdfTitleRE.FindSubmatch(raw); len(m) == 2 {
		s.title = unescapePDFString(string(m[1]))
	}
	if m := pdfAuthorRE.FindSubmatch(raw); len(m) == 2 {
		s.author = unescapePDFString(string(m[1]))
	}
	if m := pdfProdRE.FindSubmatch(raw); len(m) == 2 {
		s.producer = unescapePDFString(string(m[1]))
	}
	s.text = extractPDFText(raw)
	return s, true
}

const (
	maxPDFStreams          = 256
	maxPDFCumulativeDecomp = 16 << 20 // 16 MiB total inflated bytes across all streams
	maxPDFPerStreamDecomp  = 1 << 20  // 1 MiB per stream
	maxPDFExtractedLines   = 2000
)

func extractPDFText(raw []byte) string {
	var lines []string
	collect := func(buf []byte) {
		for _, m := range pdfTextOpRE.FindAllSubmatch(buf, -1) {
			if len(lines) >= maxPDFExtractedLines {
				return
			}
			txt := strings.Trim(unescapePDFString(string(m[1])), " \t\r\n")
			if txt != "" {
				lines = append(lines, txt)
			}
		}
	}

	// Scan uncompressed streams and FlateDecode streams within strict caps.
	collect(raw)
	pos := 0
	var totalDecomp int64
	streams := 0
	for len(lines) < maxPDFExtractedLines && streams < maxPDFStreams && totalDecomp < maxPDFCumulativeDecomp {
		idx := bytes.Index(raw[pos:], []byte("stream"))
		if idx < 0 {
			break
		}
		streams++
		start := pos + idx + len("stream")
		if start < len(raw) && raw[start] == '\r' {
			start++
		}
		if start < len(raw) && raw[start] == '\n' {
			start++
		}
		endIdx := bytes.Index(raw[start:], []byte("endstream"))
		if endIdx < 0 {
			break
		}
		chunk := bytes.TrimRight(raw[start:start+endIdx], "\r\n")
		pos = start + endIdx + len("endstream")
		if zr, err := zlib.NewReader(bytes.NewReader(chunk)); err == nil {
			rem := maxPDFCumulativeDecomp - totalDecomp
			capN := int64(maxPDFPerStreamDecomp)
			if rem < capN {
				capN = rem
			}
			decoded, err := io.ReadAll(io.LimitReader(zr, capN))
			_ = zr.Close()
			totalDecomp += int64(len(decoded))
			if err == nil && len(decoded) > 0 {
				collect(decoded)
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func unescapePDFString(s string) string {
	r := strings.NewReplacer(`\(`, `(`, `\)`, `)`, `\\`, `\`, `\n`, "\n", `\r`, "\r", `\t`, "\t")
	return r.Replace(s)
}

// PDFAdapter extracts PDF version, page count, metadata, embedded object
// counts, and text-stream deltas in pure Go (zero CGo / Poppler).
func PDFAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	status := fileStatus(oldPath, newPath)
	oldS, okOld := inspectPDF(oldPath)
	newS, okNew := inspectPDF(newPath)
	if !okOld || !okNew {
		return BinaryAdapter(ctx, oldPath, newPath, path, scratch)
	}

	var items []KVItem
	addKV := func(k, ov, nv string) {
		switch {
		case ov == "" && nv == "":
			return
		case ov == "":
			items = append(items, KVItem{Op: "add", Key: k, Value: nv})
		case nv == "":
			items = append(items, KVItem{Op: "del", Key: k, OldValue: ov})
		case ov != nv:
			items = append(items, KVItem{Op: "mod", Key: k, OldValue: ov, Value: nv})
		}
	}
	fmtInt := func(n int, present bool) string {
		if !present {
			return ""
		}
		return fmt.Sprintf("%d", n)
	}
	addKV("pdf_version", oldS.version, newS.version)
	addKV("pages", fmtInt(oldS.pages, oldPath != ""), fmtInt(newS.pages, newPath != ""))
	addKV("images", fmtInt(oldS.images, oldPath != "" && (oldS.images > 0 || newS.images > 0)), fmtInt(newS.images, newPath != "" && (oldS.images > 0 || newS.images > 0)))
	addKV("fonts", fmtInt(oldS.fonts, oldPath != "" && (oldS.fonts > 0 || newS.fonts > 0)), fmtInt(newS.fonts, newPath != "" && (oldS.fonts > 0 || newS.fonts > 0)))
	addKV("title", oldS.title, newS.title)
	addKV("author", oldS.author, newS.author)
	addKV("producer", oldS.producer, newS.producer)
	addKV("size", fmtBytesInt(oldS.bytes), fmtBytesInt(newS.bytes))

	summary := fmt.Sprintf("PDF %d → %d page(s) (%s → %s)", oldS.pages, newS.pages, fmtBytesInt(oldS.bytes), fmtBytesInt(newS.bytes))
	if oldPath == "" {
		summary = fmt.Sprintf("PDF added (%d page(s), %s)", newS.pages, fmtBytesInt(newS.bytes))
	} else if newPath == "" {
		summary = fmt.Sprintf("PDF removed (%d page(s))", oldS.pages)
	}

	fd := NewFileDiff("pdf", path, status, summary)
	fd.Stats = map[string]any{
		"pages_before": oldS.pages,
		"pages_after":  newS.pages,
	}
	if len(items) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Document Metadata", Items: items})
	}

	if oldS.text != newS.text && (oldS.text != "" || newS.text != "") {
		splitPDF := func(t string) []string {
			t = strings.TrimSuffix(t, "\n")
			if t == "" {
				return nil
			}
			return strings.Split(t, "\n")
		}
		hunks := buildHunks(diffLines(splitPDF(oldS.text), splitPDF(newS.text)), 3)
		if len(hunks) > 0 {
			fd.AddSection(Section{Kind: KindText, Title: "Extracted Text", Hunks: hunks})
		}
	}
	return fd, nil
}
