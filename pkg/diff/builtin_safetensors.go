package diff

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
)

const maxSafetensorsHeaderBytes = 64 << 20 // 64 MiB safety cap

func mulInt64Saturating(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

func addInt64Saturating(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

type safetensorsHeader struct {
	metadata map[string]string
	tensors  map[string]safetensorMeta
}

type safetensorMeta struct {
	DType       string  `json:"dtype"`
	Shape       []int64 `json:"shape"`
	DataOffsets []int64 `json:"data_offsets"`
}

func (m safetensorMeta) paramCount() int64 {
	if len(m.Shape) == 0 {
		return 1
	}
	n := int64(1)
	for _, d := range m.Shape {
		if d < 0 {
			return 0
		}
		n = mulInt64Saturating(n, d)
	}
	return n
}

func (m safetensorMeta) shapeStr() string {
	parts := make([]string, len(m.Shape))
	for i, d := range m.Shape {
		parts[i] = fmt.Sprintf("%d", d)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func (m safetensorMeta) byteLen() int64 {
	if len(m.DataOffsets) == 2 && m.DataOffsets[0] >= 0 && m.DataOffsets[1] >= m.DataOffsets[0] {
		return m.DataOffsets[1] - m.DataOffsets[0]
	}
	return 0
}

func readSafetensorsHeader(path string) (*safetensorsHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() < 8 {
		return nil, fmt.Errorf("safetensors file too small (%d bytes)", fi.Size())
	}

	var hdrLen uint64
	if err := binary.Read(f, binary.LittleEndian, &hdrLen); err != nil {
		return nil, fmt.Errorf("read header length: %w", err)
	}
	maxAvail := uint64(fi.Size() - 8)
	if hdrLen == 0 || hdrLen > maxSafetensorsHeaderBytes || hdrLen > maxAvail {
		return nil, fmt.Errorf("invalid safetensors header length %d", hdrLen)
	}
	buf := make([]byte, hdrLen)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, fmt.Errorf("read header json: %w", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(buf, &raw); err != nil {
		return nil, fmt.Errorf("parse header json: %w", err)
	}
	h := &safetensorsHeader{
		metadata: map[string]string{},
		tensors:  map[string]safetensorMeta{},
	}
	for k, v := range raw {
		if k == "__metadata__" {
			_ = json.Unmarshal(v, &h.metadata)
			continue
		}
		var tm safetensorMeta
		if err := json.Unmarshal(v, &tm); err == nil {
			h.tensors[k] = tm
		}
	}
	return h, nil
}

func totalParams(h *safetensorsHeader) int64 {
	if h == nil {
		return 0
	}
	var sum int64
	for _, t := range h.tensors {
		sum = addInt64Saturating(sum, t.paramCount())
	}
	return sum
}

func formatParams(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1_000_000_000)
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// SafetensorsAdapter reads only the 8-byte length-prefixed JSON header of
// .safetensors checkpoints (O(1) regardless of checkpoint size) and diffs
// parameter counts, metadata, and per-tensor dtypes/shapes.
func SafetensorsAdapter(_ context.Context, oldPath, newPath, path, _ string) (*FileDiff, error) {
	status := fileStatus(oldPath, newPath)
	var oldH, newH *safetensorsHeader
	var err error
	if oldPath != "" {
		oldH, err = readSafetensorsHeader(oldPath)
		if err != nil {
			return BinaryAdapter(context.Background(), oldPath, newPath, path, "")
		}
	}
	if newPath != "" {
		newH, err = readSafetensorsHeader(newPath)
		if err != nil {
			return BinaryAdapter(context.Background(), oldPath, newPath, path, "")
		}
	}
	if oldH == nil {
		oldH = &safetensorsHeader{metadata: map[string]string{}, tensors: map[string]safetensorMeta{}}
	}
	if newH == nil {
		newH = &safetensorsHeader{metadata: map[string]string{}, tensors: map[string]safetensorMeta{}}
	}

	oldParams := totalParams(oldH)
	newParams := totalParams(newH)

	// Diff __metadata__
	metaKeys := unionStringKeys(oldH.metadata, newH.metadata)
	var metaItems []KVItem
	for _, k := range metaKeys {
		ov, okO := oldH.metadata[k]
		nv, okN := newH.metadata[k]
		switch {
		case !okO:
			metaItems = append(metaItems, KVItem{Op: "add", Key: k, Value: nv})
		case !okN:
			metaItems = append(metaItems, KVItem{Op: "del", Key: k, OldValue: ov})
		case ov != nv:
			metaItems = append(metaItems, KVItem{Op: "mod", Key: k, OldValue: ov, Value: nv})
		}
	}

	// Diff tensors
	keySet := map[string]struct{}{}
	for k := range oldH.tensors {
		keySet[k] = struct{}{}
	}
	for k := range newH.tensors {
		keySet[k] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	const maxRows = 200
	var rows [][]string
	added, removed, changed := 0, 0, 0
	truncated := false
	for _, k := range keys {
		ot, okO := oldH.tensors[k]
		nt, okN := newH.tensors[k]
		var row []string
		switch {
		case !okO:
			added++
			row = []string{"+", k, nt.DType, nt.shapeStr(), formatParams(nt.paramCount())}
		case !okN:
			removed++
			row = []string{"-", k, ot.DType, ot.shapeStr(), formatParams(ot.paramCount())}
		case ot.DType != nt.DType || ot.shapeStr() != nt.shapeStr() || ot.byteLen() != nt.byteLen():
			changed++
			dtype := nt.DType
			if ot.DType != nt.DType {
				dtype = ot.DType + " → " + nt.DType
			}
			shape := nt.shapeStr()
			if ot.shapeStr() != nt.shapeStr() {
				shape = ot.shapeStr() + " → " + nt.shapeStr()
			}
			params := formatParams(nt.paramCount())
			if ot.paramCount() != nt.paramCount() {
				params = formatParams(ot.paramCount()) + " → " + formatParams(nt.paramCount())
			}
			row = []string{"~", k, dtype, shape, params}
		}
		if row != nil {
			if len(rows) < maxRows {
				rows = append(rows, row)
			} else {
				truncated = true
			}
		}
	}

	summary := fmt.Sprintf("%s → %s params (%d → %d tensors; +%d -%d ~%d)",
		formatParams(oldParams), formatParams(newParams), len(oldH.tensors), len(newH.tensors), added, removed, changed)
	if oldPath == "" {
		summary = fmt.Sprintf("%s params across %d tensor(s)", formatParams(newParams), len(newH.tensors))
	} else if newPath == "" {
		summary = fmt.Sprintf("removed %s params across %d tensor(s)", formatParams(oldParams), len(oldH.tensors))
	} else if added == 0 && removed == 0 && changed == 0 && len(metaItems) == 0 {
		summary = fmt.Sprintf("%s params (%d tensors, weight values updated; shapes/dtypes unchanged)", formatParams(newParams), len(newH.tensors))
	}

	fd := NewFileDiff("safetensors", path, status, summary)
	fd.Stats = map[string]any{
		"params_before":  oldParams,
		"params_after":   newParams,
		"tensors_before": len(oldH.tensors),
		"tensors_after":  len(newH.tensors),
	}
	if len(metaItems) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Metadata", Items: metaItems})
	}
	if len(rows) > 0 {
		fd.AddSection(Section{
			Kind:      KindTable,
			Title:     "Tensors",
			Columns:   []string{"Op", "Tensor", "DType", "Shape", "Params"},
			Rows:      rows,
			Truncated: truncated,
		})
	}
	return fd, nil
}

func fileStatus(oldPath, newPath string) string {
	switch {
	case oldPath == "":
		return StatusAdded
	case newPath == "":
		return StatusDeleted
	default:
		return StatusModified
	}
}

func unionStringKeys(a, b map[string]string) []string {
	m := map[string]struct{}{}
	for k := range a {
		m[k] = struct{}{}
	}
	for k := range b {
		m[k] = struct{}{}
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
