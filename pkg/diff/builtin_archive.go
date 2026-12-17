package diff

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxArchiveEntries       = 50000
	maxTarDecompressedBytes = 128 << 20 // 128 MiB decompression bomb cap
)

type archiveEntry struct {
	size   int64
	crc32  uint32
	hasCRC bool
}

func readArchiveManifest(diskPath, hintPath string) (map[string]archiveEntry, error) {
	probe := strings.ToLower(hintPath)
	if probe == "" {
		probe = strings.ToLower(diskPath)
	}
	switch {
	case strings.HasSuffix(probe, ".zip") || strings.HasSuffix(probe, ".whl") || strings.HasSuffix(probe, ".jar"):
		return readZipManifest(diskPath)
	case strings.HasSuffix(probe, ".tar.gz") || strings.HasSuffix(probe, ".tgz"):
		return readTarManifest(diskPath, true)
	case strings.HasSuffix(probe, ".tar"):
		return readTarManifest(diskPath, false)
	default:
		return nil, fmt.Errorf("unsupported archive format %s", filepath.Ext(probe))
	}
}

func readZipManifest(path string) (map[string]archiveEntry, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	if len(zr.File) > maxArchiveEntries {
		return nil, fmt.Errorf("zip exceeds %d entry cap", maxArchiveEntries)
	}
	out := make(map[string]archiveEntry, len(zr.File))
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		out[f.Name] = archiveEntry{size: int64(f.UncompressedSize64), crc32: f.CRC32, hasCRC: true}
	}
	return out, nil
}

func readTarManifest(path string, gz bool) (map[string]archiveEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var r io.Reader = f
	if gz {
		gr, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer gr.Close()
		r = gr
	}
	lr := &io.LimitedReader{R: r, N: maxTarDecompressedBytes + 1}
	tr := tar.NewReader(lr)
	out := map[string]archiveEntry{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if lr.N <= 0 {
			return nil, fmt.Errorf("tar stream exceeds %d MiB safety cap", maxTarDecompressedBytes>>20)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if len(out) >= maxArchiveEntries {
			return nil, fmt.Errorf("tar exceeds %d entry cap", maxArchiveEntries)
		}
		out[hdr.Name] = archiveEntry{size: hdr.Size}
	}
	return out, nil
}

// ArchiveAdapter compares member files inside .zip, .whl, .jar, .tar, and
// .tar.gz / .tgz archives without extracting them to disk.
func ArchiveAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	status := fileStatus(oldPath, newPath)
	oldEntries := map[string]archiveEntry{}
	newEntries := map[string]archiveEntry{}
	var err error
	if oldPath != "" {
		oldEntries, err = readArchiveManifest(oldPath, path)
		if err != nil {
			return BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		}
	}
	if newPath != "" {
		newEntries, err = readArchiveManifest(newPath, path)
		if err != nil {
			return BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		}
	}

	keySet := map[string]struct{}{}
	for k := range oldEntries {
		keySet[k] = struct{}{}
	}
	for k := range newEntries {
		keySet[k] = struct{}{}
	}
	names := make([]string, 0, len(keySet))
	for k := range keySet {
		names = append(names, k)
	}
	sort.Strings(names)

	const maxRows = 200
	var rows [][]string
	added, removed, changed := 0, 0, 0
	truncated := false
	for _, name := range names {
		oe, okO := oldEntries[name]
		ne, okN := newEntries[name]
		var row []string
		switch {
		case !okO:
			added++
			row = []string{"+", name, fmtBytesZero(ne.size)}
		case !okN:
			removed++
			row = []string{"-", name, fmtBytesZero(oe.size)}
		case oe.size != ne.size || (oe.hasCRC && ne.hasCRC && oe.crc32 != ne.crc32):
			changed++
			sz := fmtBytesZero(ne.size)
			if oe.size != ne.size {
				sz = fmtBytesZero(oe.size) + " → " + fmtBytesZero(ne.size)
			} else {
				sz = fmtBytesZero(ne.size) + " (CRC changed)"
			}
			row = []string{"~", name, sz}
		}
		if row != nil {
			if len(rows) < maxRows {
				rows = append(rows, row)
			} else {
				truncated = true
			}
		}
	}

	summary := fmt.Sprintf("%d → %d entries (+%d -%d ~%d)", len(oldEntries), len(newEntries), added, removed, changed)
	if oldPath == "" {
		summary = fmt.Sprintf("archive added (%d entries)", len(newEntries))
	} else if newPath == "" {
		summary = fmt.Sprintf("archive removed (%d entries)", len(oldEntries))
	}

	fd := NewFileDiff("archive", path, status, summary)
	fd.Stats = map[string]any{
		"entries_before": len(oldEntries),
		"entries_after":  len(newEntries),
		"added":          added,
		"removed":        removed,
		"changed":        changed,
	}
	if len(rows) > 0 {
		fd.AddSection(Section{
			Kind:      KindTable,
			Title:     "Archive Contents",
			Columns:   []string{"Op", "Entry", "Size"},
			Rows:      rows,
			Truncated: truncated,
		})
	}
	return fd, nil
}
