package diff

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	maxNotebookFileBytes    = 32 << 20 // 32 MiB notebook JSON cap
	maxNotebookEmbedOutputs = 16       // max recursive embedded media diffs per notebook
	maxNotebookEmbedBytes   = 8 << 20  // 8 MiB max decoded payload per embedded output
)

type notebook struct {
	Cells    []notebookCell             `json:"cells"`
	Metadata map[string]json.RawMessage `json:"metadata"`
}

type notebookOutput struct {
	OutputType string                     `json:"output_type"`
	Name       string                     `json:"name"`
	Text       json.RawMessage            `json:"text"`
	Data       map[string]json.RawMessage `json:"data"`
}

type notebookCell struct {
	CellType string           `json:"cell_type"`
	Source   json.RawMessage  `json:"source"`
	Outputs  []notebookOutput `json:"outputs"`
}

func notebookStringField(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var lines []string
	if err := json.Unmarshal(raw, &lines); err == nil {
		return strings.Join(lines, ""), nil
	}
	return "", fmt.Errorf("diff: unexpected notebook string field shape")
}

func loadNotebook(path string) (*notebook, error) {
	if path == "" {
		return &notebook{}, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > maxNotebookFileBytes {
		return nil, fmt.Errorf("diff: notebook exceeds %d MiB cap", maxNotebookFileBytes>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var nb notebook
	if err := json.Unmarshal(data, &nb); err != nil {
		return nil, err
	}
	return &nb, nil
}

type embeddedAsset struct {
	kind string // "png", "jpeg", "svg", "wav", "mp3", "json"
	raw  []byte
}

var htmlDataAudioRE = regexp.MustCompile(`data:audio/(wav|mpeg|mp3|flac);base64,([A-Za-z0-9+/=\r\n]+)`)

func extractCellAssets(c notebookCell) map[string]embeddedAsset {
	out := map[string]embeddedAsset{}
	decodeB64 := func(s string) ([]byte, bool) {
		if len(s) == 0 || len(s) > maxNotebookEmbedBytes*2 {
			return nil, false
		}
		clean := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, s)
		if len(clean) == 0 || base64.StdEncoding.DecodedLen(len(clean)) > maxNotebookEmbedBytes {
			return nil, false
		}
		b, err := base64.StdEncoding.DecodeString(clean)
		if err != nil || len(b) == 0 || len(b) > maxNotebookEmbedBytes {
			return nil, false
		}
		return b, true
	}

	for _, o := range c.Outputs {
		if o.Data == nil {
			continue
		}
		if raw, ok := o.Data["image/png"]; ok {
			if s, err := notebookStringField(raw); err == nil {
				if b, ok := decodeB64(s); ok {
					out["image/png"] = embeddedAsset{kind: "png", raw: b}
				}
			}
		}
		if raw, ok := o.Data["image/jpeg"]; ok {
			if s, err := notebookStringField(raw); err == nil {
				if b, ok := decodeB64(s); ok {
					out["image/jpeg"] = embeddedAsset{kind: "jpeg", raw: b}
				}
			}
		}
		if raw, ok := o.Data["image/svg+xml"]; ok {
			if s, err := notebookStringField(raw); err == nil && len(s) > 0 && len(s) <= maxNotebookEmbedBytes {
				out["image/svg+xml"] = embeddedAsset{kind: "svg", raw: []byte(s)}
			}
		}
		for _, item := range []struct {
			rawMime string
			key     string
			ext     string
		}{
			{"audio/wav", "audio/wav", "wav"},
			{"audio/mpeg", "audio/mpeg", "mp3"},
			{"audio/mp3", "audio/mpeg", "mp3"},
			{"audio/flac", "audio/flac", "flac"},
		} {
			if raw, ok := o.Data[item.rawMime]; ok {
				if s, err := notebookStringField(raw); err == nil {
					if b, ok := decodeB64(s); ok {
						out[item.key] = embeddedAsset{kind: item.ext, raw: b}
					}
				}
			}
		}
		// IPython.display.Audio embeds base64 audio inside text/html <audio src="data:audio/wav;base64,...">
		if raw, ok := o.Data["text/html"]; ok {
			if htmlStr, err := notebookStringField(raw); err == nil && len(htmlStr) <= maxNotebookEmbedBytes*2 {
				if m := htmlDataAudioRE.FindStringSubmatch(htmlStr); len(m) == 3 {
					sub := m[1]
					key, ext := "audio/"+sub, sub
					if sub == "mpeg" || sub == "mp3" {
						key, ext = "audio/mpeg", "mp3"
					}
					if b, ok := decodeB64(m[2]); ok {
						out[key] = embeddedAsset{kind: ext, raw: b}
					}
				}
			}
		}
		if raw, ok := o.Data["application/json"]; ok && len(raw) > 0 && len(raw) <= maxNotebookEmbedBytes {
			out["application/json"] = embeddedAsset{kind: "json", raw: raw}
		}
	}
	return out
}

func extractCellStreamText(c notebookCell) string {
	var parts []string
	for _, o := range c.Outputs {
		if o.OutputType == "stream" && len(o.Text) > 0 {
			if s, err := notebookStringField(o.Text); err == nil && s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "")
}

// IPYNBAdapter diffs notebooks cell by cell, ignoring execution counts and
// metadata noise, and recursively invokes furl's built-in image, SVG, audio,
// and JSON adapters on embedded cell outputs.
func IPYNBAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	oldNB, err := loadNotebook(oldPath)
	if err != nil {
		return nil, err
	}
	newNB, err := loadNotebook(newPath)
	if err != nil {
		return nil, err
	}

	status := fileStatus(oldPath, newPath)
	fd := NewFileDiff("ipynb", path, status, "")
	fd.Stats = map[string]any{
		"cells_before": len(oldNB.Cells),
		"cells_after":  len(newNB.Cells),
	}

	changedCells := 0
	embeddedCount := 0
	ephemeralScratch := false
	workScratch := scratch
	if workScratch == "" {
		if tmpDir, terr := os.MkdirTemp("", "furl-ipynb-*"); terr == nil {
			workScratch = tmpDir
			ephemeralScratch = true
			defer func() { _ = os.RemoveAll(tmpDir) }()
		}
	}
	n := len(oldNB.Cells)
	if len(newNB.Cells) > n {
		n = len(newNB.Cells)
	}

	for i := 0; i < n; i++ {
		var oldCell, newCell notebookCell
		var hasOld, hasNew bool
		var kind string
		if i < len(oldNB.Cells) {
			oldCell = oldNB.Cells[i]
			hasOld = true
		}
		if i < len(newNB.Cells) {
			newCell = newNB.Cells[i]
			hasNew = true
		}
		switch {
		case !hasOld:
			kind = "added " + newCell.CellType
		case !hasNew:
			kind = "deleted " + oldCell.CellType
		default:
			kind = newCell.CellType
		}

		oldSrc, _ := notebookStringField(oldCell.Source)
		newSrc, _ := notebookStringField(newCell.Source)
		oldStream := extractCellStreamText(oldCell)
		newStream := extractCellStreamText(newCell)
		oldAssets := extractCellAssets(oldCell)
		newAssets := extractCellAssets(newCell)

		cellChanged := oldSrc != newSrc || oldStream != newStream
		if !cellChanged {
			if len(oldAssets) != len(newAssets) {
				cellChanged = true
			} else {
				for mime, oa := range oldAssets {
					if na, ok := newAssets[mime]; !ok || !bytes.Equal(oa.raw, na.raw) {
						cellChanged = true
						break
					}
				}
			}
		}
		if !cellChanged {
			continue
		}
		changedCells++

		// 1. Source diff
		if oldSrc != newSrc {
			hunks := buildHunks(diffLines(splitLines(oldSrc), splitLines(newSrc)), 3)
			if len(hunks) > 0 {
				fd.AddSection(Section{
					Kind:  KindText,
					Title: fmt.Sprintf("Cell %d [%s]", i+1, kind),
					Hunks: hunks,
				})
			}
		}

		// 2. Stream stdout/stderr diff
		if oldStream != newStream {
			hunks := buildHunks(diffLines(splitLines(oldStream), splitLines(newStream)), 3)
			if len(hunks) > 0 {
				fd.AddSection(Section{
					Kind:  KindText,
					Title: fmt.Sprintf("Cell %d stdout", i+1),
					Hunks: hunks,
				})
			}
		}

		// 3. Recursive semantic diff of embedded media & structured outputs
		mimeOrder := []string{"image/png", "image/jpeg", "image/svg+xml", "audio/wav", "audio/mpeg", "audio/flac", "application/json"}
		for _, mime := range mimeOrder {
			if embeddedCount >= maxNotebookEmbedOutputs {
				break
			}
			oa, okO := oldAssets[mime]
			na, okN := newAssets[mime]
			if !okO && !okN {
				continue
			}
			if okO && okN && bytes.Equal(oa.raw, na.raw) {
				continue
			}
			ext := na.kind
			if ext == "" {
				ext = oa.kind
			}
			var oldAssetPath, newAssetPath string
			if workScratch != "" {
				base := fmt.Sprintf("nb-%s-cell%d-%s", sanitizeAssetName(path), i+1, ext)
				if okO {
					p := filepath.Join(workScratch, base+"-old."+ext)
					if err := os.WriteFile(p, oa.raw, 0o600); err == nil {
						oldAssetPath = p
					}
				}
				if okN {
					p := filepath.Join(workScratch, base+"-new."+ext)
					if err := os.WriteFile(p, na.raw, 0o600); err == nil {
						newAssetPath = p
					}
				}
			}
			if oldAssetPath == "" && newAssetPath == "" {
				continue
			}
			embeddedCount++
			subName := fmt.Sprintf("nb-%s-cell%d.%s", sanitizeAssetName(path), i+1, ext)
			subScratch := workScratch
			if ephemeralScratch {
				subScratch = ""
			}
			var subFD *FileDiff
			var subErr error
			switch ext {
			case "png", "jpeg":
				subFD, subErr = ImageAdapter(ctx, oldAssetPath, newAssetPath, subName, subScratch)
			case "svg":
				subFD, subErr = SVGAdapter(ctx, oldAssetPath, newAssetPath, subName, subScratch)
			case "wav", "mp3", "flac":
				subFD, subErr = AudioAdapter(ctx, oldAssetPath, newAssetPath, subName, subScratch)
			case "json":
				subFD, subErr = JSONAdapter(ctx, oldAssetPath, newAssetPath, subName, subScratch)
			}
			if subErr != nil || subFD == nil {
				continue
			}
			for _, sec := range subFD.Sections {
				// For SVG inside notebooks, skip redundant raw XML source if visual preview is present.
				if ext == "svg" && sec.Kind == KindText {
					continue
				}
				if ephemeralScratch && (sec.Kind == KindImage || sec.Kind == KindAudio) {
					sec.OldFile = ""
					sec.NewFile = ""
					sec.DiffFile = ""
				}
				label := fmt.Sprintf("Cell %d output (%s)", i+1, mime)
				if subFD.Summary != "" && (sec.Kind == KindImage || sec.Kind == KindAudio || sec.Kind == KindKV) {
					label = fmt.Sprintf("Cell %d output (%s) — %s", i+1, mime, subFD.Summary)
				}
				sec.Title = label
				fd.AddSection(sec)
			}
		}
	}

	if embeddedCount > 0 {
		fd.Summary = fmt.Sprintf("%d cell(s) changed (%d embedded output diff(s))", changedCells, embeddedCount)
	} else {
		fd.Summary = fmt.Sprintf("%d cell(s) changed", changedCells)
	}
	return fd, nil
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	out := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}
