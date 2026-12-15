package diff

import (
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
)

const (
	maxImageDimension = 16384
	maxImagePixels    = 25_000_000
)

func loadImage(path string) (image.Image, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return nil, "", err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxImageDimension || cfg.Height > maxImageDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return nil, format, fmt.Errorf("image dimensions %dx%d exceed safety limit", cfg.Width, cfg.Height)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, format, err
	}
	img, format, err := image.Decode(f)
	return img, format, err
}

// ImageAdapter reports dimensions, size delta and pixel-level change, and
// writes a highlighted diff PNG into the scratch directory.
func ImageAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	status := StatusModified
	switch {
	case oldPath == "":
		status = StatusAdded
	case newPath == "":
		status = StatusDeleted
	}

	fd := NewFileDiff("image", path, status, "")
	stats := map[string]any{}
	var oldImg, newImg image.Image

	fallback := func(cause error) (*FileDiff, error) {
		bfd, err := BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		if err != nil {
			return nil, err
		}
		bfd.Warning = fmt.Sprintf("image adapter fallback: %v", cause)
		return bfd, nil
	}

	if oldPath != "" {
		img, _, err := loadImage(oldPath)
		if err != nil {
			return fallback(err)
		}
		oldImg = img
		b := img.Bounds()
		stats["width_before"] = b.Dx()
		stats["height_before"] = b.Dy()
	}
	if newPath != "" {
		img, _, err := loadImage(newPath)
		if err != nil {
			return fallback(err)
		}
		newImg = img
		b := img.Bounds()
		stats["width_after"] = b.Dx()
		stats["height_after"] = b.Dy()
	}

	section := Section{Kind: KindImage, OldFile: oldPath, NewFile: newPath}
	if oldImg != nil && newImg != nil {
		ob, nb := oldImg.Bounds(), newImg.Bounds()
		section.Width, section.Height = nb.Dx(), nb.Dy()
		if ob.Dx() == nb.Dx() && ob.Dy() == nb.Dy() {
			pct, diffPath, err := pixelDiff(oldImg, newImg, scratch, path)
			if err == nil {
				section.DiffFile = diffPath
				section.DiffPct = &pct
				stats["diff_pct"] = pct
				fd.Summary = fmt.Sprintf("%.4f%% of pixels changed", pct)
			}
		} else {
			fd.Summary = fmt.Sprintf("dimensions %dx%d → %dx%d", ob.Dx(), ob.Dy(), nb.Dx(), nb.Dy())
		}
	} else if newImg != nil {
		b := newImg.Bounds()
		section.Width, section.Height = b.Dx(), b.Dy()
		fd.Summary = fmt.Sprintf("%dx%d image added", b.Dx(), b.Dy())
	} else if oldImg != nil {
		b := oldImg.Bounds()
		section.Width, section.Height = b.Dx(), b.Dy()
		fd.Summary = fmt.Sprintf("%dx%d image removed", b.Dx(), b.Dy())
	}
	fd.Stats = stats
	fd.AddSection(section)
	return fd, nil
}

func pixelDiff(a, b image.Image, scratch, path string) (float64, string, error) {
	ab, bb := a.Bounds(), b.Bounds()
	w, h := ab.Dx(), bb.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	var changed int64
	total := int64(w) * int64(h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			ar, ag, abl, _ := a.At(ab.Min.X+x, ab.Min.Y+y).RGBA()
			br, bg, bbl, _ := b.At(bb.Min.X+x, bb.Min.Y+y).RGBA()
			if ar != br || ag != bg || abl != bbl {
				changed++
				out.Set(x, y, color.RGBA{R: 255, A: 255})
			} else {
				out.Set(x, y, color.RGBA{R: uint8(ar >> 8), G: uint8(ag >> 8), B: uint8(abl >> 8), A: 255})
			}
		}
	}
	pct := 0.0
	if total > 0 {
		pct = float64(changed) / float64(total) * 100
	}
	if scratch == "" {
		return pct, "", nil
	}
	sum := sha256.Sum256([]byte(path))
	base := filepath.Base(path)
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "image"
	}
	dst := filepath.Join(scratch, fmt.Sprintf("%x-%s.diff.png", sum[:8], base))
	f, err := os.Create(dst)
	if err != nil {
		return pct, "", err
	}
	defer f.Close()
	if err := png.Encode(f, out); err != nil {
		return pct, "", err
	}
	return pct, dst, nil
}
