package diff

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type notebook struct {
	Cells    []notebookCell             `json:"cells"`
	Metadata map[string]json.RawMessage `json:"metadata"`
}

type notebookCell struct {
	CellType string          `json:"cell_type"`
	Source   json.RawMessage `json:"source"`
	Outputs  []struct {
		OutputType string                     `json:"output_type"`
		Data       map[string]json.RawMessage `json:"data"`
	} `json:"outputs"`
}

func notebookSource(raw json.RawMessage) (string, error) {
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
	return "", fmt.Errorf("diff: unexpected notebook source shape")
}

func loadNotebook(path string) (*notebook, error) {
	if path == "" {
		return &notebook{}, nil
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

func notebookImage(c notebookCell) string {
	for _, out := range c.Outputs {
		raw, ok := out.Data["image/png"]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return ""
}

// IPYNBAdapter diffs notebooks cell by cell, ignoring execution counts and
// other noise that would otherwise dominate the diff.
func IPYNBAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	oldNB, err := loadNotebook(oldPath)
	if err != nil {
		return nil, err
	}
	newNB, err := loadNotebook(newPath)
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

	fd := NewFileDiff("ipynb", path, status, "")
	fd.Stats = map[string]any{
		"cells_before": len(oldNB.Cells),
		"cells_after":  len(newNB.Cells),
	}

	changed := 0
	n := len(oldNB.Cells)
	if len(newNB.Cells) > n {
		n = len(newNB.Cells)
	}
	for i := 0; i < n; i++ {
		var oldSrc, newSrc string
		var kind string
		switch {
		case i >= len(oldNB.Cells):
			newSrc, _ = notebookSource(newNB.Cells[i].Source)
			kind = "added"
		case i >= len(newNB.Cells):
			oldSrc, _ = notebookSource(oldNB.Cells[i].Source)
			kind = "deleted"
		default:
			oldSrc, _ = notebookSource(oldNB.Cells[i].Source)
			newSrc, _ = notebookSource(newNB.Cells[i].Source)
			kind = newNB.Cells[i].CellType
		}
		if oldSrc == newSrc {
			continue
		}
		changed++
		oldLines := splitLines(oldSrc)
		newLines := splitLines(newSrc)
		hunks := buildHunks(diffLines(oldLines, newLines), 3)
		if len(hunks) > 0 {
			fd.AddSection(Section{
				Kind:  KindText,
				Title: fmt.Sprintf("Cell %d [%s]", i+1, kind),
				Hunks: hunks,
			})
		}
	}

	// Surface changed embedded plots.
	if oldPath != "" && newPath != "" {
		n = len(oldNB.Cells)
		if len(newNB.Cells) < n {
			n = len(newNB.Cells)
		}
		for i := 0; i < n; i++ {
			before, after := notebookImage(oldNB.Cells[i]), notebookImage(newNB.Cells[i])
			if before == after || after == "" {
				continue
			}
			imgPath, err := writeBase64PNG(scratch, fmt.Sprintf("cell-%d", i+1), after)
			if err != nil {
				continue
			}
			fd.AddSection(Section{
				Kind:    KindImage,
				Title:   fmt.Sprintf("Cell %d output", i+1),
				NewFile: imgPath,
			})
		}
	}

	fd.Summary = fmt.Sprintf("%d cell(s) changed", changed)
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

func writeBase64PNG(dir, name, b64 string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("diff: no scratch dir")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name+".png")
	return dst, os.WriteFile(dst, raw, 0o644)
}
