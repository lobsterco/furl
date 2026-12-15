package hub

import (
	"bytes"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"path"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

const (
	ogWidth  = 1200
	ogHeight = 630
)

var (
	ogCream     = color.RGBA{R: 0xFB, G: 0xF7, B: 0xEF, A: 0xFF}
	ogCreamDark = color.RGBA{R: 0xF4, G: 0xEC, B: 0xDC, A: 0xFF}
	ogDot       = color.RGBA{R: 0xE6, G: 0xDA, B: 0xC3, A: 0xFF}
	ogRule      = color.RGBA{R: 0xE4, G: 0xD9, B: 0xC4, A: 0xFF}
	ogRowRule   = color.RGBA{R: 0xEF, G: 0xE7, B: 0xD8, A: 0xFF}
	ogWhite     = color.RGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}
	ogNavy      = color.RGBA{R: 0x14, G: 0x21, B: 0x3D, A: 0xFF}
	ogMuted     = color.RGBA{R: 0x4A, G: 0x56, B: 0x72, A: 0xFF}
	ogCoral     = color.RGBA{R: 0xFF, G: 0x6B, B: 0x4A, A: 0xFF}
	ogTeal      = color.RGBA{R: 0x2E, G: 0xC4, B: 0xB6, A: 0xFF}
	ogYellow    = color.RGBA{R: 0xFF, G: 0xD1, B: 0x66, A: 0xFF}
	ogSky       = color.RGBA{R: 0xBA, G: 0xE6, B: 0xFD, A: 0xFF}
	ogLavender  = color.RGBA{R: 0xDD, G: 0xD6, B: 0xFE, A: 0xFF}
)

//go:embed fonts/BricolageGrotesque-ExtraBold.ttf
var fontBricolageExtraBoldTTF []byte

//go:embed fonts/PlusJakartaSans-Medium.ttf
var fontJakartaMediumTTF []byte

//go:embed fonts/PlusJakartaSans-Bold.ttf
var fontJakartaBoldTTF []byte

//go:embed fonts/JetBrainsMono-Medium.ttf
var fontJetBrainsMediumTTF []byte

//go:embed fonts/JetBrainsMono-Bold.ttf
var fontJetBrainsBoldTTF []byte

type ogFontSet struct {
	display *opentype.Font
	sansMed *opentype.Font
	sansBld *opentype.Font
	monoMed *opentype.Font
	monoBld *opentype.Font
	err     error
}

var (
	ogFontsOnce sync.Once
	ogFonts     ogFontSet
)

func loadOGFonts() (*ogFontSet, error) {
	ogFontsOnce.Do(func() {
		var err error
		if ogFonts.display, err = opentype.Parse(fontBricolageExtraBoldTTF); err != nil {
			ogFonts.err = fmt.Errorf("parse display font: %w", err)
			return
		}
		if ogFonts.sansMed, err = opentype.Parse(fontJakartaMediumTTF); err != nil {
			ogFonts.err = fmt.Errorf("parse sans medium font: %w", err)
			return
		}
		if ogFonts.sansBld, err = opentype.Parse(fontJakartaBoldTTF); err != nil {
			ogFonts.err = fmt.Errorf("parse sans bold font: %w", err)
			return
		}
		if ogFonts.monoMed, err = opentype.Parse(fontJetBrainsMediumTTF); err != nil {
			ogFonts.err = fmt.Errorf("parse mono medium font: %w", err)
			return
		}
		if ogFonts.monoBld, err = opentype.Parse(fontJetBrainsBoldTTF); err != nil {
			ogFonts.err = fmt.Errorf("parse mono bold font: %w", err)
			return
		}
	})
	if ogFonts.err != nil {
		return nil, ogFonts.err
	}
	return &ogFonts, nil
}

// ogPill describes a rounded neo-brutalist metadata pill on an OG card.
type ogPill struct {
	Text string
	BG   color.RGBA
	FG   color.RGBA // defaults to ogNavy when A == 0
}

// ogPreviewRow describes one file or tree row in the right-hand preview card.
type ogPreviewRow struct {
	Badge   string     // short 1-3 char badge ("A", "M", "D", "R", "DIR")
	BadgeBG color.RGBA // defaults to ogCreamDark when A == 0
	BadgeFG color.RGBA // defaults to ogNavy when A == 0
	Path    string     // relative file or directory path
	Meta    string     // compact right-side tag ("PARQUET", "IMAGE", "GO", etc.)
}

type ogCardSpec struct {
	BrandPrefix    string // defaults to "hub.furl"
	BrandSuffix    string // defaults to ".sh"
	Kicker         string
	KickerBG       color.RGBA // defaults to ogTeal when A == 0
	KickerFG       color.RGBA // defaults to ogNavy when A == 0
	SecondaryBadge string
	SecondaryBG    color.RGBA
	SecondaryFG    color.RGBA
	Eyebrow        string
	Title          string
	Description    string
	DescMono       bool // render Description in JetBrains Mono (ideal for branch/ref arrows)
	Pills          []ogPill
	PreviewTitle   string
	PreviewRows    []ogPreviewRow
	PreviewMore    string
	Footer         string
	FooterRight    string
}

type ogFaces struct {
	brandTitle font.Face
	kicker     font.Face
	eyebrow    font.Face
	titleLg    font.Face
	titleMd    font.Face
	titleFull  font.Face
	descSans   font.Face
	descMono   font.Face
	pill       font.Face
	cardHdr    font.Face
	rowBadge   font.Face
	rowPath    font.Face
	rowMeta    font.Face
	cardFoot   font.Face
	footerURL  font.Face
	footerMark font.Face
}

func newOGFaces(fs *ogFontSet) (*ogFaces, error) {
	mk := func(f *opentype.Font, size float64) (font.Face, error) {
		return opentype.NewFace(f, &opentype.FaceOptions{
			Size:    size,
			DPI:     72,
			Hinting: font.HintingFull,
		})
	}
	out := &ogFaces{}
	var err error
	specs := []struct {
		dst  *font.Face
		f    *opentype.Font
		size float64
	}{
		{&out.brandTitle, fs.display, 29},
		{&out.kicker, fs.monoBld, 15},
		{&out.eyebrow, fs.monoBld, 17},
		{&out.titleLg, fs.display, 44},
		{&out.titleMd, fs.display, 37},
		{&out.titleFull, fs.display, 50},
		{&out.descSans, fs.sansMed, 21},
		{&out.descMono, fs.monoMed, 19},
		{&out.pill, fs.sansBld, 15.5},
		{&out.cardHdr, fs.monoBld, 13.5},
		{&out.rowBadge, fs.monoBld, 13},
		{&out.rowPath, fs.monoMed, 14.5},
		{&out.rowMeta, fs.monoBld, 11.5},
		{&out.cardFoot, fs.monoMed, 13},
		{&out.footerURL, fs.monoMed, 19},
		{&out.footerMark, fs.display, 22},
	}
	for _, sp := range specs {
		*sp.dst, err = mk(sp.f, sp.size)
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func (f *ogFaces) Close() {
	if f == nil {
		return
	}
	for _, fc := range []font.Face{
		f.brandTitle, f.kicker, f.eyebrow, f.titleLg, f.titleMd, f.titleFull,
		f.descSans, f.descMono, f.pill, f.cardHdr, f.rowBadge, f.rowPath,
		f.rowMeta, f.cardFoot, f.footerURL, f.footerMark,
	} {
		if fc != nil {
			_ = fc.Close()
		}
	}
}

// renderOGPNG produces a crisp, anti-aliased 1200x630 OpenGraph PNG card using
// embedded SIL-OFL TrueType fonts and pure-Go vector rasterization (zero CGo).
func renderOGPNG(spec ogCardSpec) ([]byte, error) {
	fs, err := loadOGFonts()
	if err != nil {
		return nil, err
	}
	faces, err := newOGFaces(fs)
	if err != nil {
		return nil, err
	}
	defer faces.Close()

	img := image.NewRGBA(image.Rect(0, 0, ogWidth, ogHeight))

	// Warm cream background with subtle editorial dot texture above the footer.
	draw.Draw(img, img.Bounds(), image.NewUniform(ogCream), image.Point{}, draw.Src)
	drawOGDotGrid(img, 0, 0, ogWidth, ogHeight-78, 28, ogDot)

	// Main rounded neo-brutalist inner frame.
	drawBrutalistBox(img, 24, 22, ogWidth-48, 512, 18, 0, 3, ogCream, ogNavy)

	// Top header: sailboat brand square + "hub.furl.sh" wordmark + right status badges.
	drawBrutalistBox(img, 54, 44, 54, 54, 12, 4, 3, ogYellow, ogNavy)
	drawSailboatMark(img, 61, 50, 40)

	brandPrefix := spec.BrandPrefix
	brandSuffix := spec.BrandSuffix
	if brandPrefix == "" && brandSuffix == "" {
		brandPrefix = "hub.furl"
		brandSuffix = ".sh"
	}
	brandX := 124
	brandY := 81
	brandX = drawTTText(img, faces.brandTitle, brandX, brandY, brandPrefix, ogNavy)
	drawTTText(img, faces.brandTitle, brandX, brandY, brandSuffix, ogCoral)

	// Right-aligned header badges (secondary CI pill + primary kicker pill).
	rightCursor := ogWidth - 54
	if sec := ogCleanText(spec.SecondaryBadge); sec != "" {
		bg := ogColorOr(spec.SecondaryBG, ogYellow)
		fg := ogColorOr(spec.SecondaryFG, ogNavy)
		w := ogMeasurePill(faces.kicker, sec, 16)
		rightCursor -= w
		drawTTPill(img, faces.kicker, rightCursor, 52, sec, 16, 38, 10, 3, 2.5, bg, fg)
		rightCursor -= 12
	}
	if kicker := ogCleanText(spec.Kicker); kicker != "" {
		bg := ogColorOr(spec.KickerBG, ogTeal)
		fg := ogColorOr(spec.KickerFG, ogNavy)
		w := ogMeasurePill(faces.kicker, kicker, 16)
		rightCursor -= w
		drawTTPill(img, faces.kicker, rightCursor, 52, kicker, 16, 38, 10, 3, 2.5, bg, fg)
	}

	// Subtle divider rule separating top header from body.
	fillOGRect(img, 54, 114, ogWidth-108, 2, ogRule)

	hasPreview := len(spec.PreviewRows) > 0
	leftX := 54
	leftW := ogWidth - 108
	if hasPreview {
		leftW = 636
	}

	// Measure left column height first so short 1-2 line cards sit with balanced
	// vertical rhythm instead of hugging the top divider.
	eyebrow := ogCleanText(spec.Eyebrow)
	titleText := ogCleanText(spec.Title)
	if titleText == "" {
		titleText = "furl Hub"
	}
	titleFace := faces.titleLg
	titleLineStep := 52
	if !hasPreview {
		titleFace = faces.titleFull
		titleLineStep = 58
	}
	titleLines := ogWrapTT(titleFace, titleText, leftW, 3)
	// Step down slightly if a long 3-line title would crowd the pills in two-column mode.
	if hasPreview && len(titleLines) >= 3 {
		titleFace = faces.titleMd
		titleLineStep = 44
		titleLines = ogWrapTT(titleFace, titleText, leftW, 3)
	}

	desc := ogCleanText(spec.Description)
	dFace := faces.descSans
	dStep := 30
	if spec.DescMono {
		dFace = faces.descMono
		dStep = 28
	}
	maxDescLines := 2
	if !hasPreview {
		maxDescLines = 3
	}
	var descLines []string
	if desc != "" {
		descLines = ogWrapTT(dFace, desc, leftW, maxDescLines)
	}

	// Estimate pill rows (1 or 2) so vertical centering accounts for pills.
	const pillH = 36
	pillRows := 0
	if len(spec.Pills) > 0 {
		px := 0
		pr := 1
		for _, p := range spec.Pills {
			lbl := ogCleanText(p.Text)
			if lbl == "" {
				continue
			}
			w := ogMeasurePill(faces.pill, ogTruncateTT(faces.pill, lbl, leftW-32), 15)
			if px > 0 && px+w > leftW {
				if pr >= 2 {
					break
				}
				pr++
				px = w + 10
			} else {
				px += w + 10
			}
		}
		pillRows = pr
	}

	blockH := 0
	if eyebrow != "" {
		blockH += 34
	}
	if len(titleLines) > 0 {
		blockH += len(titleLines)*titleLineStep + 10
	}
	if len(descLines) > 0 {
		blockH += len(descLines)*dStep + 20
	}
	if pillRows > 0 {
		blockH += pillRows*pillH + (pillRows-1)*11
	}

	const bodyTopY = 136
	const bodyBotY = 508
	cursorY := bodyTopY + (bodyBotY-bodyTopY-blockH)/2
	if cursorY < bodyTopY+6 {
		cursorY = bodyTopY + 6
	}
	if cursorY > bodyTopY+58 {
		cursorY = bodyTopY + 58
	}

	// Body left column: eyebrow, title, description, metadata pills.
	if eyebrow != "" {
		eyebrow = ogTruncateTT(faces.eyebrow, eyebrow, leftW)
		drawTTText(img, faces.eyebrow, leftX, cursorY+18, eyebrow, ogMuted)
		cursorY += 34
	}

	titleAscent := titleFace.Metrics().Ascent.Ceil()
	for i, line := range titleLines {
		drawTTText(img, titleFace, leftX, cursorY+titleAscent+i*titleLineStep, line, ogNavy)
	}
	if len(titleLines) > 0 {
		cursorY += len(titleLines)*titleLineStep + 10
	}

	if len(descLines) > 0 {
		dAscent := dFace.Metrics().Ascent.Ceil()
		for i, line := range descLines {
			drawTTText(img, dFace, leftX, cursorY+dAscent+i*dStep, line, ogMuted)
		}
		cursorY += len(descLines)*dStep + 20
	}

	// Metadata pills (up to 2 rows, never overlapping bottom frame).
	defaultPillPalette := []color.RGBA{ogYellow, ogSky, ogTeal, ogCreamDark, ogLavender}
	pillX := leftX
	pillY := cursorY
	pillRow := 0
	for i, p := range spec.Pills {
		label := ogCleanText(p.Text)
		if label == "" {
			continue
		}
		maxPillTextW := leftW - 32
		label = ogTruncateTT(faces.pill, label, maxPillTextW)
		w := ogMeasurePill(faces.pill, label, 15)
		if pillX+w > leftX+leftW {
			if pillRow >= 1 {
				break
			}
			pillRow++
			pillX = leftX
			pillY += pillH + 11
		}
		if pillY+pillH > 514 {
			break
		}
		bg := ogColorOr(p.BG, defaultPillPalette[i%len(defaultPillPalette)])
		fg := ogColorOr(p.FG, ogNavy)
		drawTTPill(img, faces.pill, pillX, pillY, label, 15, pillH, 9, 3, 2.5, bg, fg)
		pillX += w + 10
	}

	// Body right column: neo-brutalist changed-files / repo-tree preview card.
	if hasPreview {
		cardH := ogPreviewCardHeight(len(spec.PreviewRows), spec.PreviewMore)
		cardY := bodyTopY + (bodyBotY-bodyTopY-cardH)/2
		if cardY < bodyTopY {
			cardY = bodyTopY
		}
		drawOGPreviewCard(img, faces, 718, cardY, 428, cardH, spec.PreviewTitle, spec.PreviewRows, spec.PreviewMore)
	}

	// Footer band: coral accent stripe + solid navy bar.
	fillOGRect(img, 0, ogHeight-78, ogWidth, 6, ogCoral)
	fillOGRect(img, 0, ogHeight-72, ogWidth, 72, ogNavy)

	footer := ogCleanText(spec.Footer)
	if footer == "" {
		footer = "hub.furl.sh"
	}
	footerRight := ogCleanText(spec.FooterRight)
	if footerRight == "" {
		footerRight = "furl.sh"
	}
	rightW := ogMeasureTT(faces.footerMark, footerRight)
	maxFooterW := ogWidth - 108 - rightW - 36
	footer = ogTruncateTT(faces.footerURL, footer, maxFooterW)

	footerBaseY := ogHeight - 72 + (72+faces.footerURL.Metrics().Ascent.Ceil()-faces.footerURL.Metrics().Descent.Ceil())/2
	drawTTText(img, faces.footerURL, 54, footerBaseY, footer, ogCream)

	rightBaseY := ogHeight - 72 + (72+faces.footerMark.Metrics().Ascent.Ceil()-faces.footerMark.Metrics().Descent.Ceil())/2
	drawTTText(img, faces.footerMark, ogWidth-54-rightW, rightBaseY, footerRight, ogYellow)

	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func ogPreviewCardHeight(rowCount int, more string) int {
	if rowCount > 6 {
		rowCount = 6
	}
	if rowCount < 1 {
		rowCount = 1
	}
	const hdrH = 42
	const rowH = 47
	footH := 0
	if ogCleanText(more) != "" {
		footH = 38
	}
	h := hdrH + 2 + rowCount*rowH + footH + 6
	if h > 372 {
		h = 372
	}
	return h
}

func drawOGPreviewCard(img *image.RGBA, faces *ogFaces, x, y, w, h int, title string, rows []ogPreviewRow, more string) {
	// Outer card with solid navy neo-brutalist drop shadow.
	drawBrutalistBox(img, x, y, w, h, 14, 6, 3, ogWhite, ogNavy)

	// Header strip inside card (cream-dark top section).
	const hdrH = 42
	fillRoundedTopRect(img, x+3, y+3, w-6, hdrH-3, 11, ogCreamDark)
	fillOGRect(img, x+3, y+hdrH, w-6, 2, ogNavy)

	hdrLabel := ogCleanText(title)
	if hdrLabel == "" {
		hdrLabel = "FILES"
	}
	hdrLabel = ogTruncateTT(faces.cardHdr, hdrLabel, w-92)
	hdrBaseY := y + 3 + (hdrH-3+faces.cardHdr.Metrics().Ascent.Ceil()-faces.cardHdr.Metrics().Descent.Ceil())/2
	drawTTText(img, faces.cardHdr, x+16, hdrBaseY, hdrLabel, ogNavy)

	// Three small brand dots on top-right of the preview header.
	fillAACircle(img, float32(x+w-54), float32(y+hdrH/2+1), 4.8, ogCoral)
	fillAACircle(img, float32(x+w-38), float32(y+hdrH/2+1), 4.8, ogYellow)
	fillAACircle(img, float32(x+w-22), float32(y+hdrH/2+1), 4.8, ogTeal)

	// Calculate row geometry.
	const maxRows = 6
	showRows := rows
	if len(showRows) > maxRows {
		showRows = showRows[:maxRows]
	}
	more = ogCleanText(more)
	footH := 0
	if more != "" {
		footH = 38
	}
	bodyTop := y + hdrH + 2
	bodyH := h - hdrH - 5 - footH
	rowH := 47
	if len(showRows) > 0 && len(showRows)*rowH > bodyH {
		rowH = bodyH / len(showRows)
	}

	for i, row := range showRows {
		ry := bodyTop + i*rowH
		if i > 0 {
			fillOGRect(img, x+14, ry, w-28, 1, ogRowRule)
		}

		// Left status/type badge.
		badgeTxt := ogCleanText(row.Badge)
		if badgeTxt == "" {
			badgeTxt = "•"
		}
		badgeBG := ogColorOr(row.BadgeBG, ogCreamDark)
		badgeFG := ogColorOr(row.BadgeFG, ogNavy)
		badgeW := 26
		if len([]rune(badgeTxt)) > 1 {
			badgeW = max(34, ogMeasureTT(faces.rowBadge, badgeTxt)+12)
		}
		badgeH := 24
		bx := x + 14
		by := ry + (rowH-badgeH)/2
		drawBrutalistBox(img, bx, by, badgeW, badgeH, 6, 0, 1.8, badgeBG, ogNavy)
		bw := ogMeasureTT(faces.rowBadge, badgeTxt)
		bBaseY := by + (badgeH+faces.rowBadge.Metrics().Ascent.Ceil()-faces.rowBadge.Metrics().Descent.Ceil())/2
		drawTTText(img, faces.rowBadge, bx+(badgeW-bw)/2, bBaseY, badgeTxt, badgeFG)

		// Optional right-side compact format/kind tag.
		rightEdge := x + w - 14
		if meta := ogCleanText(row.Meta); meta != "" {
			mw := ogMeasureTT(faces.rowMeta, meta)
			tagW := mw + 14
			if tagW > 106 {
				meta = ogTruncateTT(faces.rowMeta, meta, 92)
				mw = ogMeasureTT(faces.rowMeta, meta)
				tagW = mw + 14
			}
			tagH := 22
			tx := rightEdge - tagW
			ty := ry + (rowH-tagH)/2
			fillRoundedRect(img, float32(tx), float32(ty), float32(tagW), float32(tagH), 6, ogCreamDark)
			tBaseY := ty + (tagH+faces.rowMeta.Metrics().Ascent.Ceil()-faces.rowMeta.Metrics().Descent.Ceil())/2
			drawTTText(img, faces.rowMeta, tx+(tagW-mw)/2, tBaseY, meta, ogMuted)
			rightEdge = tx - 10
		}

		// Middle file path with tail-preserving smart truncation.
		pathX := bx + badgeW + 10
		maxPathW := rightEdge - pathX
		if maxPathW > 20 {
			label := ogTruncatePathTT(faces.rowPath, ogCleanText(row.Path), maxPathW)
			pBaseY := ry + (rowH+faces.rowPath.Metrics().Ascent.Ceil()-faces.rowPath.Metrics().Descent.Ceil())/2
			drawTTText(img, faces.rowPath, pathX, pBaseY, label, ogNavy)
		}
	}

	if more != "" {
		fy := y + h - 3 - footH
		fillOGRect(img, x+14, fy, w-28, 1, ogRule)
		more = ogTruncateTT(faces.cardFoot, more, w-32)
		fBaseY := fy + (footH+faces.cardFoot.Metrics().Ascent.Ceil()-faces.cardFoot.Metrics().Descent.Ceil())/2
		drawTTText(img, faces.cardFoot, x+16, fBaseY, more, ogMuted)
	}
}

// --- Brand Sailboat Vector Mark (exact geometry of internal/hub/static/favicon.svg) ---

func drawSailboatMark(img *image.RGBA, x, y, size int) {
	s := float32(size) / 64.0
	ox, oy := float32(x), float32(y)
	tx := func(vx float32) float32 { return ox + vx*s }
	ty := func(vy float32) float32 { return oy + vy*s }
	strokeW := float32(3.8) * s
	if strokeW < 1.8 {
		strokeW = 1.8
	}
	bounds := image.Rect(x-4, y-4, x+size+4, y+size+4).Intersect(img.Bounds())

	// 1. Coral main sail: M33 4 C48.5 10.5 55.5 25 53.5 38 H33 V4 Z
	mainSail := sampleClosedPath([]pathSeg{
		{kind: segMove, x: tx(33), y: ty(4)},
		{kind: segCube, c1x: tx(48.5), c1y: ty(10.5), c2x: tx(55.5), c2y: ty(25), x: tx(53.5), y: ty(38)},
		{kind: segLine, x: tx(33), y: ty(38)},
		{kind: segLine, x: tx(33), y: ty(4)},
	})
	fillPolygonAA(img, bounds, mainSail, ogCoral)
	strokePolylineAA(img, bounds, mainSail, strokeW, true, ogNavy)

	// 2. Cream jib sail: M28 13 C18.5 19.5 14 29 15 38 H28 V13 Z
	jibSail := sampleClosedPath([]pathSeg{
		{kind: segMove, x: tx(28), y: ty(13)},
		{kind: segCube, c1x: tx(18.5), c1y: ty(19.5), c2x: tx(14), c2y: ty(29), x: tx(15), y: ty(38)},
		{kind: segLine, x: tx(28), y: ty(38)},
		{kind: segLine, x: tx(28), y: ty(13)},
	})
	fillPolygonAA(img, bounds, jibSail, ogCream)
	strokePolylineAA(img, bounds, jibSail, strokeW, true, ogNavy)

	// 3. Smiling teal bucket hull: M7 40.5 H57 L51.3 56.2 C50.4 58.6 48.1 60 45.5 60 H18.5 C15.9 60 13.6 58.6 12.7 56.2 L7 40.5 Z
	hull := sampleClosedPath([]pathSeg{
		{kind: segMove, x: tx(7), y: ty(40.5)},
		{kind: segLine, x: tx(57), y: ty(40.5)},
		{kind: segLine, x: tx(51.3), y: ty(56.2)},
		{kind: segCube, c1x: tx(50.4), c1y: ty(58.6), c2x: tx(48.1), c2y: ty(60), x: tx(45.5), y: ty(60)},
		{kind: segLine, x: tx(18.5), y: ty(60)},
		{kind: segCube, c1x: tx(15.9), c1y: ty(60), c2x: tx(13.6), c2y: ty(58.6), x: tx(12.7), y: ty(56.2)},
		{kind: segLine, x: tx(7), y: ty(40.5)},
	})
	fillPolygonAA(img, bounds, hull, ogTeal)
	strokePolylineAA(img, bounds, hull, strokeW, true, ogNavy)

	// 4. Cute eyes & smile.
	fillAACircle(img, tx(24.5), ty(48.8), 2.7*s, ogNavy)
	fillAACircle(img, tx(39.5), ty(48.8), 2.7*s, ogNavy)
	smile := sampleClosedPath([]pathSeg{
		{kind: segMove, x: tx(27.8), y: ty(53)},
		{kind: segCube, c1x: tx(30), c1y: ty(55.8), c2x: tx(34), c2y: ty(55.8), x: tx(36.2), y: ty(53)},
	})
	strokePolylineAA(img, bounds, smile, float32(2.8)*s, false, ogNavy)
}

// --- Pure-Go Anti-Aliased Vector Helpers ---

type segKind int

const (
	segMove segKind = iota
	segLine
	segCube
)

type pathSeg struct {
	kind     segKind
	c1x, c1y float32
	c2x, c2y float32
	x, y     float32
}

type vecPt struct{ x, y float32 }

func sampleClosedPath(segs []pathSeg) []vecPt {
	var pts []vecPt
	var cur vecPt
	for _, seg := range segs {
		switch seg.kind {
		case segMove:
			cur = vecPt{seg.x, seg.y}
			pts = append(pts, cur)
		case segLine:
			cur = vecPt{seg.x, seg.y}
			pts = append(pts, cur)
		case segCube:
			const steps = 16
			for i := 1; i <= steps; i++ {
				t := float32(i) / float32(steps)
				u := 1 - t
				px := u*u*u*cur.x + 3*u*u*t*seg.c1x + 3*u*t*t*seg.c2x + t*t*t*seg.x
				py := u*u*u*cur.y + 3*u*u*t*seg.c1y + 3*u*t*t*seg.c2y + t*t*t*seg.y
				pts = append(pts, vecPt{px, py})
			}
			cur = vecPt{seg.x, seg.y}
		}
	}
	return pts
}

func rasterizeInBounds(img *image.RGBA, bounds image.Rectangle, col color.RGBA, drawPath func(r *vector.Rasterizer, ox, oy float32)) {
	rect := bounds.Intersect(img.Bounds())
	if rect.Empty() {
		return
	}
	var r vector.Rasterizer
	r.Reset(rect.Dx(), rect.Dy())
	r.DrawOp = draw.Over
	drawPath(&r, float32(rect.Min.X), float32(rect.Min.Y))
	r.Draw(img, rect, image.NewUniform(col), image.Point{})
}

func fillPolygonAA(img *image.RGBA, bounds image.Rectangle, pts []vecPt, col color.RGBA) {
	if len(pts) < 3 {
		return
	}
	rasterizeInBounds(img, bounds, col, func(r *vector.Rasterizer, ox, oy float32) {
		r.MoveTo(pts[0].x-ox, pts[0].y-oy)
		for i := 1; i < len(pts); i++ {
			r.LineTo(pts[i].x-ox, pts[i].y-oy)
		}
		r.ClosePath()
	})
}

func strokePolylineAA(img *image.RGBA, bounds image.Rectangle, pts []vecPt, width float32, closed bool, col color.RGBA) {
	if len(pts) < 2 || width <= 0 {
		return
	}
	half := width / 2
	n := len(pts)
	segCount := n - 1
	if closed {
		segCount = n
	}
	for i := 0; i < segCount; i++ {
		a := pts[i]
		b := pts[(i+1)%n]
		dx := b.x - a.x
		dy := b.y - a.y
		dist := float32(math.Hypot(float64(dx), float64(dy)))
		if dist < 0.001 {
			continue
		}
		nx := -dy / dist * half
		ny := dx / dist * half
		quad := []vecPt{
			{a.x + nx, a.y + ny},
			{b.x + nx, b.y + ny},
			{b.x - nx, b.y - ny},
			{a.x - nx, a.y - ny},
		}
		fillPolygonAA(img, bounds, quad, col)
		fillAACircle(img, a.x, a.y, half, col)
	}
	if !closed {
		last := pts[n-1]
		fillAACircle(img, last.x, last.y, half, col)
	}
}

func fillAACircle(img *image.RGBA, cx, cy, radius float32, col color.RGBA) {
	if radius <= 0 {
		return
	}
	bounds := image.Rect(
		int(math.Floor(float64(cx-radius-1))),
		int(math.Floor(float64(cy-radius-1))),
		int(math.Ceil(float64(cx+radius+1))),
		int(math.Ceil(float64(cy+radius+1))),
	)
	const k = 0.55228475
	kr := radius * k
	rasterizeInBounds(img, bounds, col, func(r *vector.Rasterizer, ox, oy float32) {
		x, y := cx-ox, cy-oy
		r.MoveTo(x, y-radius)
		r.CubeTo(x+kr, y-radius, x+radius, y-kr, x+radius, y)
		r.CubeTo(x+radius, y+kr, x+kr, y+radius, x, y+radius)
		r.CubeTo(x-kr, y+radius, x-radius, y+kr, x-radius, y)
		r.CubeTo(x-radius, y-kr, x-kr, y-radius, x, y-radius)
		r.ClosePath()
	})
}

func traceRoundedRect(r *vector.Rasterizer, x, y, w, h, rad float32) {
	if rad*2 > w {
		rad = w / 2
	}
	if rad*2 > h {
		rad = h / 2
	}
	if rad < 0 {
		rad = 0
	}
	const k = 0.55228475
	kr := rad * k
	r.MoveTo(x+rad, y)
	r.LineTo(x+w-rad, y)
	r.CubeTo(x+w-rad+kr, y, x+w, y+rad-kr, x+w, y+rad)
	r.LineTo(x+w, y+h-rad)
	r.CubeTo(x+w, y+h-rad+kr, x+w-rad+kr, y+h, x+w-rad, y+h)
	r.LineTo(x+rad, y+h)
	r.CubeTo(x+rad-kr, y+h, x, y+h-rad+kr, x, y+h-rad)
	r.LineTo(x, y+rad)
	r.CubeTo(x, y+rad-kr, x+rad-kr, y, x+rad, y)
	r.ClosePath()
}

func fillRoundedRect(img *image.RGBA, x, y, w, h, rad float32, col color.RGBA) {
	if w <= 0 || h <= 0 {
		return
	}
	bounds := image.Rect(
		int(math.Floor(float64(x-1))),
		int(math.Floor(float64(y-1))),
		int(math.Ceil(float64(x+w+1))),
		int(math.Ceil(float64(y+h+1))),
	)
	rasterizeInBounds(img, bounds, col, func(r *vector.Rasterizer, ox, oy float32) {
		traceRoundedRect(r, x-ox, y-oy, w, h, rad)
	})
}

func fillRoundedTopRect(img *image.RGBA, x, y, w, h int, rad float32, col color.RGBA) {
	if w <= 0 || h <= 0 {
		return
	}
	bounds := image.Rect(x-1, y-1, x+w+1, y+h+1)
	fw, fh := float32(w), float32(h)
	if rad*2 > fw {
		rad = fw / 2
	}
	if rad > fh {
		rad = fh
	}
	const k = 0.55228475
	kr := rad * k
	rasterizeInBounds(img, bounds, col, func(r *vector.Rasterizer, ox, oy float32) {
		rx, ry := float32(x)-ox, float32(y)-oy
		r.MoveTo(rx+rad, ry)
		r.LineTo(rx+fw-rad, ry)
		r.CubeTo(rx+fw-rad+kr, ry, rx+fw, ry+rad-kr, rx+fw, ry+rad)
		r.LineTo(rx+fw, ry+fh)
		r.LineTo(rx, ry+fh)
		r.LineTo(rx, ry+rad)
		r.CubeTo(rx, ry+rad-kr, rx+rad-kr, ry, rx+rad, ry)
		r.ClosePath()
	})
}

func drawBrutalistBox(img *image.RGBA, x, y, w, h int, rad, shadowOff, borderW float32, fill, border color.RGBA) {
	if shadowOff > 0 {
		fillRoundedRect(img, float32(x)+shadowOff, float32(y)+shadowOff, float32(w), float32(h), rad, border)
	}
	if borderW > 0 {
		fillRoundedRect(img, float32(x), float32(y), float32(w), float32(h), rad, border)
		innerRad := rad - borderW
		if innerRad < 1 {
			innerRad = 1
		}
		fillRoundedRect(img, float32(x)+borderW, float32(y)+borderW, float32(w)-2*borderW, float32(h)-2*borderW, innerRad, fill)
		return
	}
	fillRoundedRect(img, float32(x), float32(y), float32(w), float32(h), rad, fill)
}

func drawOGDotGrid(img *image.RGBA, x, y, w, h, step int, col color.RGBA) {
	if step <= 0 {
		return
	}
	for py := y + step/2; py < y+h; py += step {
		for px := x + step/2; px < x+w; px += step {
			fillOGRect(img, px, py, 2, 2, col)
		}
	}
}

func fillOGRect(img *image.RGBA, x, y, w, h int, c color.RGBA) {
	if w <= 0 || h <= 0 {
		return
	}
	rect := image.Rect(x, y, x+w, y+h).Intersect(img.Bounds())
	if rect.Empty() {
		return
	}
	draw.Draw(img, rect, image.NewUniform(c), image.Point{}, draw.Src)
}

func ogColorOr(c, fallback color.RGBA) color.RGBA {
	if c.A == 0 {
		return fallback
	}
	return c
}

// --- TrueType Text Layout & Drawing Helpers ---

func drawTTText(img *image.RGBA, face font.Face, x, baselineY int, text string, col color.RGBA) int {
	if text == "" {
		return x
	}
	d := &font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(col),
		Face: face,
		Dot:  fixed.P(x, baselineY),
	}
	d.DrawString(text)
	return d.Dot.X.Ceil()
}

func ogMeasureTT(face font.Face, text string) int {
	if text == "" {
		return 0
	}
	d := &font.Drawer{Face: face}
	return d.MeasureString(text).Ceil()
}

func ogMeasurePill(face font.Face, text string, padX int) int {
	return ogMeasureTT(face, text) + 2*padX
}

func drawTTPill(img *image.RGBA, face font.Face, x, y int, text string, padX, h int, rad, shadowOff, borderW float32, bg, fg color.RGBA) int {
	w := ogMeasurePill(face, text, padX)
	drawBrutalistBox(img, x, y, w, h, rad, shadowOff, borderW, bg, ogNavy)
	baseY := y + (h+face.Metrics().Ascent.Ceil()-face.Metrics().Descent.Ceil())/2
	drawTTText(img, face, x+padX, baseY, text, fg)
	return w
}

// ogCleanText strips control characters and normalizes whitespace while
// preserving real Unicode characters (mixed case, arrows, punctuation, etc.).
func ogCleanText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

func ogTruncateTT(face font.Face, text string, maxWidth int) string {
	if maxWidth <= 0 || text == "" {
		return ""
	}
	if ogMeasureTT(face, text) <= maxWidth {
		return text
	}
	const ell = "…"
	ellW := ogMeasureTT(face, ell)
	if ellW >= maxWidth {
		return ""
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if ogMeasureTT(face, string(runes[:mid]))+ellW <= maxWidth {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return strings.TrimRight(string(runes[:lo]), " ") + ell
}

// ogTruncatePathTT preserves the trailing filename when shortening deep paths
// (e.g. "…/weights/model_v2.safetensors") so changed-file previews stay readable.
func ogTruncatePathTT(face font.Face, p string, maxWidth int) string {
	if ogMeasureTT(face, p) <= maxWidth {
		return p
	}
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 && idx < len(p)-1 {
		tail := "…/" + p[idx+1:]
		if ogMeasureTT(face, tail) <= maxWidth {
			// Fit as much prefix as possible before "/…/filename" if space allows, else "…/filename".
			return tail
		}
		return ogTruncateTT(face, tail, maxWidth)
	}
	return ogTruncateTT(face, p, maxWidth)
}

func ogWrapTT(face font.Face, text string, maxWidth, maxLines int) []string {
	if maxLines <= 0 || maxWidth <= 0 {
		return nil
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	cur := ""
	for i, w := range words {
		candidate := w
		if cur != "" {
			candidate = cur + " " + w
		}
		if ogMeasureTT(face, candidate) <= maxWidth {
			cur = candidate
			continue
		}
		if cur != "" {
			lines = append(lines, cur)
			if len(lines) == maxLines {
				rest := strings.Join(words[i:], " ")
				lines[maxLines-1] = ogTruncateTT(face, lines[maxLines-1]+" "+rest, maxWidth)
				return lines
			}
		}
		if ogMeasureTT(face, w) <= maxWidth {
			cur = w
		} else {
			// Single long token (e.g. owner/very-long-repo-name): break cleanly.
			cur = ogTruncateTT(face, w, maxWidth)
			if len(lines)+1 == maxLines {
				lines = append(lines, cur)
				return lines
			}
			lines = append(lines, cur)
			cur = ""
		}
	}
	if cur != "" && len(lines) < maxLines {
		lines = append(lines, cur)
	}
	return lines
}

// ogFileFormatTag maps a repository file path to a compact uppercase badge
// without reading blob bytes (ideal for cheap manifest-only OG cards).
func ogFileFormatTag(filePath string) string {
	ext := strings.ToLower(path.Ext(filePath))
	switch ext {
	case ".parquet", ".pq":
		return "PARQUET"
	case ".ipynb":
		return "IPYNB"
	case ".safetensors":
		return "TENSORS"
	case ".npz", ".npy":
		return "NUMPY"
	case ".sqlite", ".sqlite3", ".db":
		return "SQLITE"
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return "IMAGE"
	case ".svg":
		return "SVG"
	case ".wav", ".mp3", ".ogg", ".flac", ".m4a":
		return "AUDIO"
	case ".pdf":
		return "PDF"
	case ".json", ".jsonl":
		return "JSON"
	case ".csv", ".tsv":
		return "CSV"
	case ".md", ".mdx":
		return "MD"
	case ".zip", ".tar", ".gz", ".tgz":
		return "ARCHIVE"
	case ".go":
		return "GO"
	case ".py":
		return "PY"
	case ".ts", ".tsx":
		return "TS"
	case ".js", ".jsx":
		return "JS"
	case ".rs":
		return "RUST"
	case ".sql":
		return "SQL"
	case ".yaml", ".yml":
		return "YAML"
	case ".toml":
		return "TOML"
	case ".sh":
		return "SH"
	case ".html":
		return "HTML"
	case ".css":
		return "CSS"
	default:
		if ext != "" && len(ext) <= 6 {
			return strings.ToUpper(strings.TrimPrefix(ext, "."))
		}
		return "FILE"
	}
}

func ogChangeBadge(status string) (badge string, bg, fg color.RGBA) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "added", "add", "a":
		return "A", ogTeal, ogNavy
	case "deleted", "delete", "removed", "d":
		return "D", ogCoral, ogWhite
	case "renamed", "r":
		return "R", ogSky, ogNavy
	default:
		return "M", ogYellow, ogNavy
	}
}

func hubHomeOGSpec(host string) ogCardSpec {
	if strings.TrimSpace(host) == "" {
		host = "hub.furl.sh"
	}
	return ogCardSpec{
		BrandPrefix: "hub.furl",
		BrandSuffix: ".sh",
		Kicker:      "BLOB-NATIVE VCS HUB",
		KickerBG:    ogYellow,
		KickerFG:    ogNavy,
		Eyebrow:     "Apache-2.0 · Direct to S3 / R2 / GCS",
		Title:       "Version control for code, datasets & ML workspaces",
		Description: "Object-storage-native repositories, semantic PR diffs across 16 formats, and manifest-only 3-way web merge.",
		Pills: []ogPill{
			{Text: "S3 · R2 · GCS", BG: ogSky, FG: ogNavy},
			{Text: "Semantic PRs", BG: ogTeal, FG: ogNavy},
			{Text: "Zero Git LFS", BG: ogCreamDark, FG: ogNavy},
		},
		PreviewTitle: "MULTIMODAL DIFFS",
		PreviewRows: []ogPreviewRow{
			{Badge: "M", BadgeBG: ogYellow, Path: "models/weights.safetensors", Meta: "TENSORS"},
			{Badge: "M", BadgeBG: ogYellow, Path: "data/eval_metrics.parquet", Meta: "PARQUET"},
			{Badge: "A", BadgeBG: ogTeal, Path: "notebooks/ablation.ipynb", Meta: "IPYNB"},
			{Badge: "M", BadgeBG: ogYellow, Path: "audio/sample_48khz.wav", Meta: "AUDIO"},
			{Badge: "M", BadgeBG: ogYellow, Path: "plots/loss_curve.png", Meta: "IMAGE"},
			{Badge: "A", BadgeBG: ogTeal, Path: "store/index.sqlite", Meta: "SQLITE"},
		},
		PreviewMore: "Presigned direct I/O · Manifest-only merge",
		Footer:      host,
		FooterRight: "furl.sh",
	}
}

func webHomeOGSpec() ogCardSpec {
	return ogCardSpec{
		BrandPrefix: "furl",
		BrandSuffix: ".sh",
		Kicker:      "BLOB-NATIVE VCS",
		KickerBG:    ogTeal,
		KickerFG:    ogNavy,
		Eyebrow:     "Apache-2.0 · Single Zero-CGo Binary",
		Title:       "Git-like workspaces backed directly by S3, R2, or GCS",
		Description: "Any file size works natively with FastCDC packs, sparse views, age/SSH encryption, and semantic diffs.",
		Pills: []ogPill{
			{Text: "S3 · R2 · GCS", BG: ogYellow, FG: ogNavy},
			{Text: "Sparse views", BG: ogSky, FG: ogNavy},
			{Text: "age encryption", BG: ogCreamDark, FG: ogNavy},
		},
		PreviewTitle: "WORKSPACE SNAPSHOT",
		PreviewRows: []ogPreviewRow{
			{Badge: "M", BadgeBG: ogYellow, Path: "models/lora_v2.safetensors", Meta: "TENSORS"},
			{Badge: "M", BadgeBG: ogYellow, Path: "data/train_2026.parquet", Meta: "PARQUET"},
			{Badge: "A", BadgeBG: ogTeal, Path: "notebooks/eval.ipynb", Meta: "IPYNB"},
			{Badge: "M", BadgeBG: ogYellow, Path: "samples/voice_01.wav", Meta: "AUDIO"},
			{Badge: "A", BadgeBG: ogTeal, Path: "figures/pr_curve.png", Meta: "IMAGE"},
			{Badge: "F", BadgeBG: ogCreamDark, Path: "src/train.py", Meta: "PY"},
		},
		PreviewMore: "No server required · Straight to your bucket",
		Footer:      "curl -fsSL https://furl.sh/install.sh | sh",
		FooterRight: "furl.sh",
	}
}

var (
	hubHomeOGOnce  sync.Once
	hubHomeOGBytes []byte
	hubHomeOGErr   error
)

func renderDefaultHubHomeOGPNG() ([]byte, error) {
	hubHomeOGOnce.Do(func() {
		hubHomeOGBytes, hubHomeOGErr = renderOGPNG(hubHomeOGSpec("hub.furl.sh"))
	})
	return hubHomeOGBytes, hubHomeOGErr
}
