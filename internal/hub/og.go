package hub

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"unicode"
)

const (
	ogWidth  = 1200
	ogHeight = 630
)

var (
	ogCream     = color.RGBA{R: 0xFB, G: 0xF7, B: 0xEF, A: 0xFF}
	ogCreamDark = color.RGBA{R: 0xF4, G: 0xEC, B: 0xDC, A: 0xFF}
	ogNavy      = color.RGBA{R: 0x14, G: 0x21, B: 0x3D, A: 0xFF}
	ogMuted     = color.RGBA{R: 0x4A, G: 0x56, B: 0x72, A: 0xFF}
	ogCoral     = color.RGBA{R: 0xFF, G: 0x6B, B: 0x4A, A: 0xFF}
	ogTeal      = color.RGBA{R: 0x2E, G: 0xC4, B: 0xB6, A: 0xFF}
	ogYellow    = color.RGBA{R: 0xFF, G: 0xD1, B: 0x66, A: 0xFF}
	ogSky       = color.RGBA{R: 0xBA, G: 0xE6, B: 0xFD, A: 0xFF}
)

type ogCardSpec struct {
	Kicker      string
	Title       string
	Description string
	Pills       []string
	Footer      string
}

// renderOGPNG produces a branded 1200x630 PNG card using only the Go standard
// library (zero CGo, zero external dependencies).
func renderOGPNG(spec ogCardSpec) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, ogWidth, ogHeight))
	draw.Draw(img, img.Bounds(), image.NewUniform(ogCream), image.Point{}, draw.Src)

	// Subtle frame and decorative brand dots.
	strokeOGRect(img, 22, 22, ogWidth-44, ogHeight-44, 4, ogNavy)
	fillOGCircle(img, 1136, 78, 28, ogCoral)
	fillOGCircle(img, 1076, 78, 17, ogYellow)
	fillOGCircle(img, 1136, 138, 17, ogTeal)

	// Wordmark badge.
	drawOGRectShadow(img, 64, 52, 204, 72, 5, ogYellow)
	strokeOGRect(img, 64, 52, 204, 72, 4, ogNavy)
	wordmark := "furl"
	wordW := ogTextWidth(wordmark, 5)
	drawOGText(img, 64+(204-wordW)/2, 52+(72-7*5)/2, wordmark, 5, ogNavy)

	// Kicker pill next to the badge.
	kicker := strings.TrimSpace(spec.Kicker)
	if kicker != "" {
		drawOGPill(img, 292, 66, kicker, 2, ogTeal)
	}

	maxTextWidth := ogWidth - 128
	y := 168

	// Title.
	titleLines := ogWrapText(spec.Title, maxTextWidth, 7, 2)
	for _, line := range titleLines {
		drawOGText(img, 64, y, line, 7, ogNavy)
		y += 7*7 + 14
	}
	if len(titleLines) > 0 {
		y += 6
	}

	// Description / subtitle.
	if desc := strings.TrimSpace(spec.Description); desc != "" {
		descLines := ogWrapText(desc, maxTextWidth, 3, 2)
		for _, line := range descLines {
			drawOGText(img, 64, y, line, 3, ogMuted)
			y += 7*3 + 8
		}
		y += 10
	}

	// Pills (up to 2 rows, never overlapping the footer).
	pillColors := []color.RGBA{ogYellow, ogSky, ogTeal, ogCreamDark}
	pillX := 64
	pillY := y
	row := 0
	for i, label := range spec.Pills {
		label = strings.TrimSpace(label)
		if label == "" {
			continue
		}
		label = ogTransformText(label)
		textW := ogTextWidth(label, 3)
		maxTextW := maxTextWidth - 30
		if textW > maxTextW {
			label = ogTruncateText(label, maxTextW, 3)
			textW = ogTextWidth(label, 3)
		}
		w := textW + 28
		h := 7*3 + 18
		if pillX+w > 64+maxTextWidth {
			if row >= 1 {
				break
			}
			row++
			pillX = 64
			pillY += h + 12
		}
		if pillY+h > 546 {
			break
		}
		fill := pillColors[i%len(pillColors)]
		drawOGPill(img, pillX, pillY, label, 3, fill)
		pillX += w + 12
	}

	// Footer band.
	fillOGRect(img, 0, ogHeight-78, ogWidth, 6, ogCoral)
	fillOGRect(img, 0, ogHeight-72, ogWidth, 72, ogNavy)
	footer := strings.TrimSpace(spec.Footer)
	if footer == "" {
		footer = "hub.furl.sh"
	}
	footer = ogTruncateText(ogTransformText(footer), ogWidth-260, 3)
	drawOGText(img, 64, ogHeight-72+(72-7*3)/2, footer, 3, ogCream)
	right := "FURL.SH"
	rw := ogTextWidth(right, 2)
	drawOGText(img, ogWidth-64-rw, ogHeight-72+(72-7*2)/2, right, 2, ogYellow)

	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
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

func strokeOGRect(img *image.RGBA, x, y, w, h, thickness int, c color.RGBA) {
	if thickness <= 0 {
		return
	}
	fillOGRect(img, x, y, w, thickness, c)
	fillOGRect(img, x, y+h-thickness, w, thickness, c)
	fillOGRect(img, x, y, thickness, h, c)
	fillOGRect(img, x+w-thickness, y, thickness, h, c)
}

func drawOGRectShadow(img *image.RGBA, x, y, w, h, offset int, c color.RGBA) {
	fillOGRect(img, x+offset, y+offset, w, h, ogNavy)
	fillOGRect(img, x, y, w, h, c)
}

func fillOGCircle(img *image.RGBA, cx, cy, r int, c color.RGBA) {
	for dy := -r; dy <= r; dy++ {
		for dx := -r; dx <= r; dx++ {
			if dx*dx+dy*dy <= r*r {
				px, py := cx+dx, cy+dy
				if px >= 0 && px < ogWidth && py >= 0 && py < ogHeight {
					img.SetRGBA(px, py, c)
				}
			}
		}
	}
}

func drawOGPill(img *image.RGBA, x, y int, text string, scale int, fill color.RGBA) int {
	textW := ogTextWidth(text, scale)
	padX := 14
	padY := 9
	w := textW + 2*padX
	h := 7*scale + 2*padY
	fillOGRect(img, x+4, y+4, w, h, ogNavy)
	fillOGRect(img, x, y, w, h, ogNavy)
	fillOGRect(img, x+3, y+3, w-6, h-6, fill)
	drawOGText(img, x+padX, y+padY, text, scale, ogNavy)
	return w
}

func drawOGText(img *image.RGBA, x, y int, text string, scale int, c color.RGBA) {
	text = ogTransformText(text)
	cursor := x
	for _, r := range text {
		glyph := ogGlyph(r)
		for row := 0; row < 7; row++ {
			for col := 0; col < 5; col++ {
				if glyph[row][col] != '#' {
					continue
				}
				px := cursor + col*scale
				py := y + row*scale
				fillOGRect(img, px, py, scale, scale, c)
			}
		}
		cursor += 6 * scale
	}
}

func ogTextWidth(text string, scale int) int {
	n := len([]rune(ogTransformText(text)))
	if n == 0 {
		return 0
	}
	return (n*6 - 1) * scale
}

func ogTruncateText(text string, maxWidth, scale int) string {
	runes := []rune(ogTransformText(text))
	maxChars := (maxWidth + scale) / (6 * scale)
	if maxChars <= 0 {
		return ""
	}
	if len(runes) <= maxChars {
		return string(runes)
	}
	if maxChars <= 3 {
		return string(runes[:maxChars])
	}
	return string(runes[:maxChars-3]) + "..."
}

func ogWrapText(text string, maxWidth, scale, maxLines int) []string {
	text = ogTransformText(text)
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil
	}
	maxChars := (maxWidth + scale) / (6 * scale)
	if maxChars < 1 {
		maxChars = 1
	}
	var lines []string
	var cur []rune
	flushCur := func() {
		if len(cur) > 0 {
			lines = append(lines, string(cur))
			cur = cur[:0]
		}
	}
	for _, word := range fields {
		if maxLines > 0 && len(lines) > maxLines {
			break
		}
		runes := []rune(word)
		for len(runes) > maxChars {
			flushCur()
			if maxLines > 0 && len(lines) > maxLines {
				break
			}
			lines = append(lines, string(runes[:maxChars]))
			runes = runes[maxChars:]
		}
		if maxLines > 0 && len(lines) > maxLines {
			break
		}
		if len(cur) > 0 && len(cur)+1+len(runes) > maxChars {
			flushCur()
			if maxLines > 0 && len(lines) > maxLines {
				break
			}
		}
		if len(cur) > 0 {
			cur = append(cur, ' ')
		}
		cur = append(cur, runes...)
	}
	if maxLines <= 0 || len(lines) <= maxLines {
		flushCur()
	}
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[:maxLines]
		last := lines[len(lines)-1]
		if maxChars > 3 {
			lr := []rune(last)
			if len(lr) > maxChars-3 {
				lr = lr[:maxChars-3]
			}
			lines[len(lines)-1] = string(lr) + "..."
		} else {
			lines[len(lines)-1] = ogTruncateText(last, maxWidth, scale)
		}
	}
	return lines
}

// ogTransformText folds common Unicode punctuation to ASCII and uppercases.
func ogTransformText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\u2192', '\u21d2': // arrows
			b.WriteString("->")
			continue
		case '\u2014', '\u2013', '\u2212':
			b.WriteByte('-')
			continue
		case '\u00d7':
			b.WriteByte('X')
			continue
		case '\u2026':
			b.WriteString("...")
			continue
		case '\u2605', '\u2022':
			b.WriteByte('*')
			continue
		case '\u2018', '\u2019', '\u201c', '\u201d':
			b.WriteByte('\'')
			continue
		}
		if r > 126 || r < 32 {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(unicode.ToUpper(r))
	}
	return b.String()
}

var ogFont = map[rune][7]string{
	' ':  {"     ", "     ", "     ", "     ", "     ", "     ", "     "},
	'A':  {".###.", "#...#", "#...#", "#####", "#...#", "#...#", "#...#"},
	'B':  {"####.", "#...#", "#...#", "####.", "#...#", "#...#", "####."},
	'C':  {".####", "#....", "#....", "#....", "#....", "#....", ".####"},
	'D':  {"####.", "#...#", "#...#", "#...#", "#...#", "#...#", "####."},
	'E':  {"#####", "#....", "#....", "####.", "#....", "#....", "#####"},
	'F':  {"#####", "#....", "#....", "####.", "#....", "#....", "#...."},
	'G':  {".####", "#....", "#....", "#..##", "#...#", "#...#", ".####"},
	'H':  {"#...#", "#...#", "#...#", "#####", "#...#", "#...#", "#...#"},
	'I':  {"#####", "..#..", "..#..", "..#..", "..#..", "..#..", "#####"},
	'J':  {"..###", "...#.", "...#.", "...#.", "...#.", "#..#.", ".##.."},
	'K':  {"#...#", "#..#.", "#.#..", "##...", "#.#..", "#..#.", "#...#"},
	'L':  {"#....", "#....", "#....", "#....", "#....", "#....", "#####"},
	'M':  {"#...#", "##.##", "#.#.#", "#...#", "#...#", "#...#", "#...#"},
	'N':  {"#...#", "##..#", "#.#.#", "#..##", "#...#", "#...#", "#...#"},
	'O':  {".###.", "#...#", "#...#", "#...#", "#...#", "#...#", ".###."},
	'P':  {"####.", "#...#", "#...#", "####.", "#....", "#....", "#...."},
	'Q':  {".###.", "#...#", "#...#", "#...#", "#.#.#", "#..#.", ".##.#"},
	'R':  {"####.", "#...#", "#...#", "####.", "#.#..", "#..#.", "#...#"},
	'S':  {".####", "#....", "#....", ".###.", "....#", "....#", "####."},
	'T':  {"#####", "..#..", "..#..", "..#..", "..#..", "..#..", "..#.."},
	'U':  {"#...#", "#...#", "#...#", "#...#", "#...#", "#...#", ".###."},
	'V':  {"#...#", "#...#", "#...#", "#...#", "#...#", ".#.#.", "..#.."},
	'W':  {"#...#", "#...#", "#...#", "#...#", "#.#.#", "##.##", "#...#"},
	'X':  {"#...#", "#...#", ".#.#.", "..#..", ".#.#.", "#...#", "#...#"},
	'Y':  {"#...#", "#...#", ".#.#.", "..#..", "..#..", "..#..", "..#.."},
	'Z':  {"#####", "....#", "...#.", "..#..", ".#...", "#....", "#####"},
	'0':  {".###.", "#...#", "#..##", "#.#.#", "##..#", "#...#", ".###."},
	'1':  {"..#..", ".##..", "..#..", "..#..", "..#..", "..#..", ".###."},
	'2':  {".###.", "#...#", "....#", "...#.", "..#..", ".#...", "#####"},
	'3':  {"####.", "....#", "....#", ".###.", "....#", "....#", "####."},
	'4':  {"...#.", "..##.", ".#.#.", "#..#.", "#####", "...#.", "...#."},
	'5':  {"#####", "#....", "####.", "....#", "....#", "#...#", ".###."},
	'6':  {".###.", "#....", "#....", "####.", "#...#", "#...#", ".###."},
	'7':  {"#####", "....#", "...#.", "..#..", ".#...", ".#...", ".#..."},
	'8':  {".###.", "#...#", "#...#", ".###.", "#...#", "#...#", ".###."},
	'9':  {".###.", "#...#", "#...#", ".####", "....#", "....#", ".###."},
	'.':  {".....", ".....", ".....", ".....", ".....", "..#..", "..#.."},
	',':  {".....", ".....", ".....", ".....", "..#..", "..#..", ".#..."},
	':':  {".....", "..#..", "..#..", ".....", "..#..", "..#..", "....."},
	';':  {".....", "..#..", "..#..", ".....", "..#..", "..#..", ".#..."},
	'!':  {"..#..", "..#..", "..#..", "..#..", "..#..", ".....", "..#.."},
	'?':  {".###.", "#...#", "....#", "...#.", "..#..", ".....", "..#.."},
	'-':  {".....", ".....", ".....", ".###.", ".....", ".....", "....."},
	'_':  {".....", ".....", ".....", ".....", ".....", ".....", "#####"},
	'/':  {"....#", "....#", "...#.", "..#..", ".#...", "#....", "#...."},
	'\\': {"#....", "#....", ".#...", "..#..", "...#.", "....#", "....#"},
	'+':  {".....", "..#..", "..#..", "#####", "..#..", "..#..", "....."},
	'=':  {".....", ".....", "#####", ".....", "#####", ".....", "....."},
	'(':  {"...#.", "..#..", ".#...", ".#...", ".#...", "..#..", "...#."},
	')':  {".#...", "..#..", "...#.", "...#.", "...#.", "..#..", ".#..."},
	'[':  {".###.", ".#...", ".#...", ".#...", ".#...", ".#...", ".###."},
	']':  {".###.", "...#.", "...#.", "...#.", "...#.", "...#.", ".###."},
	'%':  {"##..#", "##.#.", "...#.", "..#..", ".#...", ".#.##", "#..##"},
	'#':  {".#.#.", ".#.#.", "#####", ".#.#.", "#####", ".#.#.", ".#.#."},
	'@':  {".###.", "#...#", "#.###", "#.#.#", "#.###", "#....", ".###."},
	'*':  {".....", "#.#.#", ".###.", "#####", ".###.", "#.#.#", "....."},
	'\'': {"..#..", "..#..", ".....", ".....", ".....", ".....", "....."},
	'"':  {".#.#.", ".#.#.", ".....", ".....", ".....", ".....", "....."},
	'<':  {"...#.", "..#..", ".#...", "#....", ".#...", "..#..", "...#."},
	'>':  {".#...", "..#..", "...#.", "....#", "...#.", "..#..", ".#..."},
	'|':  {"..#..", "..#..", "..#..", "..#..", "..#..", "..#..", "..#.."},
	'~':  {".....", ".....", ".#...", "#.#.#", "...#.", ".....", "....."},
	'$':  {"..#..", ".####", "#.#..", ".###.", "..#.#", "####.", "..#.."},
	'&':  {".##..", "#..#.", "#.#..", ".#...", "#.#.#", "#..#.", ".##.#"},
	'^':  {"..#..", ".#.#.", "#...#", ".....", ".....", ".....", "....."},
}

func ogGlyph(r rune) [7]string {
	if g, ok := ogFont[r]; ok {
		return g
	}
	return ogFont['?']
}
