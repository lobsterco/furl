package diff

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strings"
)

type svgStats struct {
	viewBox  string
	elements int
	bytes    int64
}

func inspectSVG(path string) svgStats {
	var st svgStats
	if path == "" {
		return st
	}
	if fi, err := os.Stat(path); err == nil {
		st.bytes = fi.Size()
	}
	f, err := os.Open(path)
	if err != nil {
		return st
	}
	defer f.Close()
	dec := xml.NewDecoder(f)
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			break
		}
		if se, ok := tok.(xml.StartElement); ok {
			st.elements++
			if strings.EqualFold(se.Name.Local, "svg") {
				for _, attr := range se.Attr {
					if strings.EqualFold(attr.Name.Local, "viewBox") {
						st.viewBox = attr.Value
					}
				}
			}
		}
	}
	return st
}

// SVGAdapter renders both a visual Before/After SVG preview (sandboxed via
// <img> + CSP in --web) and a unified XML source diff underneath.
func SVGAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	status := fileStatus(oldPath, newPath)
	oldS := inspectSVG(oldPath)
	newS := inspectSVG(newPath)

	summary := fmt.Sprintf("SVG %d → %d elements (%d → %d bytes)", oldS.elements, newS.elements, oldS.bytes, newS.bytes)
	if oldPath == "" {
		summary = fmt.Sprintf("SVG added (%d elements, %d bytes)", newS.elements, newS.bytes)
	} else if newPath == "" {
		summary = fmt.Sprintf("SVG removed (%d elements, %d bytes)", oldS.elements, oldS.bytes)
	}

	fd := NewFileDiff("svg", path, status, summary)
	fd.Stats = map[string]any{
		"elements_before": oldS.elements,
		"elements_after":  newS.elements,
		"viewbox_before":  oldS.viewBox,
		"viewbox_after":   newS.viewBox,
	}
	fd.AddSection(Section{
		Kind:    KindImage,
		Title:   "Vector Preview",
		OldFile: oldPath,
		NewFile: newPath,
	})

	// Include unified XML source hunks right below the visual preview.
	if textDiff, err := TextAdapter(ctx, oldPath, newPath, path, scratch); err == nil {
		for _, s := range textDiff.Sections {
			s.Title = "SVG Source"
			fd.AddSection(s)
		}
	}
	return fd, nil
}
