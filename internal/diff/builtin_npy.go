package diff

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
)

type npyHeader struct {
	dtype        string
	fortranOrder bool
	shape        string
	elements     int64
}

var (
	npyDescrRE = regexp.MustCompile(`'descr'\s*:\s*'([^']+)'`)
	npyOrderRE = regexp.MustCompile(`'fortran_order'\s*:\s*(True|False)`)
	npyShapeRE = regexp.MustCompile(`'shape'\s*:\s*\(([^)]*)\)`)
)

const (
	maxNPZEntries         = 2000
	maxNPZHeaderBytes     = 1 << 20  // 1 MiB per .npy header
	maxNPZTotalHeaderRead = 32 << 20 // 32 MiB cumulative .npy header budget per .npz
)

func parseNPYReader(r io.Reader) (*npyHeader, int64, error) {
	var magic [8]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, 0, err
	}
	if !bytes.Equal(magic[:6], []byte("\x93NUMPY")) {
		return nil, 8, fmt.Errorf("not a numpy .npy file")
	}
	major := magic[6]
	var hdrLen uint32
	if major == 1 {
		var l uint16
		if err := binary.Read(r, binary.LittleEndian, &l); err != nil {
			return nil, 8, err
		}
		hdrLen = uint32(l)
	} else {
		if err := binary.Read(r, binary.LittleEndian, &hdrLen); err != nil {
			return nil, 8, err
		}
	}
	if hdrLen == 0 || hdrLen > maxNPZHeaderBytes {
		return nil, 10, fmt.Errorf("invalid npy header length %d", hdrLen)
	}
	// Stream up to hdrLen bytes without pre-allocating untrusted hdrLen up front.
	buf, err := io.ReadAll(io.LimitReader(r, int64(hdrLen)))
	if err != nil {
		return nil, 10 + int64(len(buf)), err
	}
	if uint32(len(buf)) < hdrLen {
		return nil, 10 + int64(len(buf)), io.ErrUnexpectedEOF
	}
	text := string(buf)
	h := &npyHeader{shape: "()", elements: 1}
	if m := npyDescrRE.FindStringSubmatch(text); len(m) == 2 {
		h.dtype = m[1]
	}
	if m := npyOrderRE.FindStringSubmatch(text); len(m) == 2 {
		h.fortranOrder = m[1] == "True"
	}
	if m := npyShapeRE.FindStringSubmatch(text); len(m) == 2 {
		rawDims := strings.Split(m[1], ",")
		var dims []string
		prod := int64(1)
		for _, d := range rawDims {
			d = strings.Trim(d, " \t\r\n")
			if d == "" {
				continue
			}
			dims = append(dims, d)
			var v int64
			if _, err := fmt.Sscanf(d, "%d", &v); err == nil && v >= 0 {
				prod = mulInt64Saturating(prod, v)
			}
		}
		h.shape = "[" + strings.Join(dims, ", ") + "]"
		h.elements = prod
	}
	return h, 10 + int64(len(buf)), nil
}

func readNPYFile(path string) (*npyHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h, _, err := parseNPYReader(f)
	return h, err
}

func readNPZHeaders(path string) (map[string]*npyHeader, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	if len(zr.File) > maxNPZEntries {
		return nil, fmt.Errorf("npz exceeds %d entry cap", maxNPZEntries)
	}
	out := map[string]*npyHeader{}
	var totalRead int64
	for _, f := range zr.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".npy") {
			continue
		}
		if totalRead >= maxNPZTotalHeaderRead {
			return nil, fmt.Errorf("npz headers exceed %d MiB safety cap", maxNPZTotalHeaderRead>>20)
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		h, nRead, err := parseNPYReader(rc)
		_ = rc.Close()
		totalRead += nRead
		if err == nil {
			out[strings.TrimSuffix(f.Name, ".npy")] = h
		}
	}
	return out, nil
}

// NPYAdapter parses NumPy .npy tensors and .npz archives in pure Go (O(1)
// header reads, zero external deps).
func NPYAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	status := fileStatus(oldPath, newPath)
	if strings.HasSuffix(strings.ToLower(path), ".npz") {
		return diffNPZ(ctx, oldPath, newPath, path, scratch, status)
	}
	var oldH, newH *npyHeader
	var err error
	if oldPath != "" {
		oldH, err = readNPYFile(oldPath)
		if err != nil {
			return BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		}
	}
	if newPath != "" {
		newH, err = readNPYFile(newPath)
		if err != nil {
			return BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		}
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
	var oDtype, nDtype, oShape, nShape, oElem, nElem string
	if oldH != nil {
		oDtype, oShape, oElem = oldH.dtype, oldH.shape, formatParams(oldH.elements)
	}
	if newH != nil {
		nDtype, nShape, nElem = newH.dtype, newH.shape, formatParams(newH.elements)
	}
	addKV("dtype", oDtype, nDtype)
	addKV("shape", oShape, nShape)
	addKV("elements", oElem, nElem)

	summary := fmt.Sprintf("ndarray %s %s → %s %s", oDtype, oShape, nDtype, nShape)
	if oldPath == "" {
		summary = fmt.Sprintf("ndarray added (%s %s, %s elems)", nDtype, nShape, nElem)
	} else if newPath == "" {
		summary = fmt.Sprintf("ndarray removed (%s %s)", oDtype, oShape)
	} else if len(items) == 0 {
		summary = fmt.Sprintf("ndarray %s %s (values updated; shape & dtype unchanged)", nDtype, nShape)
	}

	fd := NewFileDiff("npy", path, status, summary)
	if len(items) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Array Header", Items: items})
	}
	return fd, nil
}

func diffNPZ(ctx context.Context, oldPath, newPath, path, scratch, status string) (*FileDiff, error) {
	oldM := map[string]*npyHeader{}
	newM := map[string]*npyHeader{}
	var err error
	if oldPath != "" {
		oldM, err = readNPZHeaders(oldPath)
		if err != nil {
			return BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		}
	}
	if newPath != "" {
		newM, err = readNPZHeaders(newPath)
		if err != nil {
			return BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		}
	}

	keySet := map[string]struct{}{}
	for k := range oldM {
		keySet[k] = struct{}{}
	}
	for k := range newM {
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
	for _, k := range names {
		oh, okO := oldM[k]
		nh, okN := newM[k]
		var row []string
		switch {
		case !okO:
			added++
			row = []string{"+", k, nh.dtype, nh.shape, formatParams(nh.elements)}
		case !okN:
			removed++
			row = []string{"-", k, oh.dtype, oh.shape, formatParams(oh.elements)}
		case oh.dtype != nh.dtype || oh.shape != nh.shape:
			changed++
			dt := nh.dtype
			if oh.dtype != nh.dtype {
				dt = oh.dtype + " → " + nh.dtype
			}
			sh := nh.shape
			if oh.shape != nh.shape {
				sh = oh.shape + " → " + nh.shape
			}
			row = []string{"~", k, dt, sh, formatParams(oh.elements) + " → " + formatParams(nh.elements)}
		}
		if row != nil {
			if len(rows) < maxRows {
				rows = append(rows, row)
			} else {
				truncated = true
			}
		}
	}
	summary := fmt.Sprintf("NPZ %d → %d arrays (+%d -%d ~%d)", len(oldM), len(newM), added, removed, changed)
	fd := NewFileDiff("npy", path, status, summary)
	if len(rows) > 0 {
		fd.AddSection(Section{
			Kind:      KindTable,
			Title:     "NumPy Arrays",
			Columns:   []string{"Op", "Array", "DType", "Shape", "Elements"},
			Rows:      rows,
			Truncated: truncated,
		})
	}
	return fd, nil
}
