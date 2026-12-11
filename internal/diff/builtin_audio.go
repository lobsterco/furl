package diff

import (
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxWAVChunks          = 4096
	maxWAVChannelsForWave = 64
	maxWAVReadBufBytes    = 256 << 10 // 256 KiB per-bucket read buffer cap
)

type audioMeta struct {
	format     string
	sampleRate int
	channels   int
	bitDepth   int
	durationS  float64
	bytes      int64
	samples    []float64 // mono normalized [-1, 1] envelope for WAV waveform rendering
}

func inspectAudio(diskPath, hintPath string) audioMeta {
	var m audioMeta
	if diskPath == "" {
		return m
	}
	fi, err := os.Stat(diskPath)
	if err != nil {
		return m
	}
	m.bytes = fi.Size()
	ext := strings.ToLower(filepath.Ext(hintPath))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(diskPath))
	}
	m.format = strings.TrimPrefix(ext, ".")

	switch ext {
	case ".wav":
		parseWAV(diskPath, &m)
	case ".flac":
		parseFLAC(diskPath, &m)
	}
	return m
}

func parseWAV(path string, m *audioMeta) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	var riff [12]byte
	if _, err := io.ReadFull(f, riff[:]); err != nil {
		return
	}
	if string(riff[0:4]) != "RIFF" || string(riff[8:12]) != "WAVE" {
		return
	}
	var dataOffset, dataSize int64
	var audioFmt uint16
	for chunks := 0; chunks < maxWAVChunks; chunks++ {
		var hdr [8]byte
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			break
		}
		chunkID := string(hdr[0:4])
		sz := int64(binary.LittleEndian.Uint32(hdr[4:8]))
		pos, _ := f.Seek(0, io.SeekCurrent)
		if pos > m.bytes {
			break
		}
		switch chunkID {
		case "fmt ":
			if sz >= 16 {
				var fmtBuf [16]byte
				if _, err := io.ReadFull(f, fmtBuf[:]); err == nil {
					audioFmt = binary.LittleEndian.Uint16(fmtBuf[0:2])
					m.channels = int(binary.LittleEndian.Uint16(fmtBuf[2:4]))
					m.sampleRate = int(binary.LittleEndian.Uint32(fmtBuf[4:8]))
					m.bitDepth = int(binary.LittleEndian.Uint16(fmtBuf[14:16]))
				}
			}
		case "data":
			dataOffset = pos
			dataSize = sz
			if avail := m.bytes - dataOffset; dataSize > avail {
				dataSize = avail
			}
		}
		next := pos + sz
		if sz%2 == 1 {
			next++
		}
		if next <= pos || next > m.bytes {
			break
		}
		if _, err := f.Seek(next, io.SeekStart); err != nil {
			break
		}
	}
	if m.sampleRate > 0 && m.channels > 0 && m.bitDepth > 0 && dataSize > 0 {
		bytesPerFrame := int64(m.channels) * int64(m.bitDepth/8)
		if bytesPerFrame > 0 {
			frames := dataSize / bytesPerFrame
			m.durationS = float64(frames) / float64(m.sampleRate)
			if audioFmt == 1 && m.channels <= maxWAVChannelsForWave && (m.bitDepth == 16 || m.bitDepth == 8) && dataSize <= 64<<20 {
				m.samples = extractWAVEnvelope(f, dataOffset, frames, m.channels, m.bitDepth, 400)
			}
		}
	}
}

func extractWAVEnvelope(f *os.File, offset, frames int64, channels, bitDepth, buckets int) []float64 {
	if frames <= 0 || buckets <= 0 || channels <= 0 || channels > maxWAVChannelsForWave {
		return nil
	}
	bytesPerSample := bitDepth / 8
	frameBytes := channels * bytesPerSample
	if frameBytes <= 0 || frameBytes > maxWAVReadBufBytes {
		return nil
	}
	framesPerBucket := frames / int64(buckets)
	if framesPerBucket < 1 {
		framesPerBucket = 1
		if frames < int64(buckets) {
			buckets = int(frames)
		}
	}
	maxFramesByMem := int64(maxWAVReadBufBytes / frameBytes)
	toReadCap := framesPerBucket
	if toReadCap > 2048 {
		toReadCap = 2048
	}
	if toReadCap > maxFramesByMem {
		toReadCap = maxFramesByMem
	}
	if toReadCap < 1 {
		toReadCap = 1
	}

	env := make([]float64, buckets)
	buf := make([]byte, int(toReadCap)*frameBytes)
	for b := 0; b < buckets; b++ {
		startPos := offset + int64(b)*framesPerBucket*int64(frameBytes)
		n, err := f.ReadAt(buf, startPos)
		if err != nil && n < frameBytes {
			break
		}
		var peak float64
		for off := 0; off+frameBytes <= n; off += frameBytes {
			var v float64
			if bitDepth == 16 {
				s := int16(binary.LittleEndian.Uint16(buf[off : off+2]))
				v = math.Abs(float64(s)) / 32768.0
			} else {
				v = math.Abs(float64(int(buf[off])-128)) / 128.0
			}
			if v > peak {
				peak = v
			}
		}
		env[b] = peak
	}
	return env
}

func parseFLAC(path string, m *audioMeta) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var hdr [42]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return
	}
	if string(hdr[0:4]) != "fLaC" {
		return
	}
	si := hdr[8:42]
	sr := (int(si[10]) << 12) | (int(si[11]) << 4) | (int(si[12]) >> 4)
	ch := ((int(si[12]) >> 1) & 0x7) + 1
	bps := (((int(si[12]) & 0x1) << 4) | (int(si[13]) >> 4)) + 1
	totalSamples := (int64(si[13]&0x0f) << 32) | (int64(si[14]) << 24) | (int64(si[15]) << 16) | (int64(si[16]) << 8) | int64(si[17])
	m.sampleRate = sr
	m.channels = ch
	m.bitDepth = bps
	if sr > 0 && totalSamples > 0 {
		m.durationS = float64(totalSamples) / float64(sr)
	}
}

func renderWaveformPNG(oldEnv, newEnv []float64, scratch, relPath string) string {
	if scratch == "" || (len(oldEnv) == 0 && len(newEnv) == 0) {
		return ""
	}
	const w, h = 800, 200
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{R: 20, G: 33, B: 61, A: 255}
	midLine := color.RGBA{R: 255, G: 255, B: 255, A: 40}
	oldCol := color.RGBA{R: 255, G: 107, B: 74, A: 170}
	newCol := color.RGBA{R: 46, G: 196, B: 182, A: 210}
	bothCol := color.RGBA{R: 255, G: 209, B: 102, A: 220}

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, bg)
		}
	}
	midY := h / 2
	for x := 0; x < w; x++ {
		img.SetRGBA(x, midY, midLine)
	}

	sampleAt := func(env []float64, x int) int {
		if len(env) == 0 {
			return 0
		}
		idx := x * len(env) / w
		if idx >= len(env) {
			idx = len(env) - 1
		}
		amp := int(env[idx] * float64(midY-12))
		if amp < 1 && env[idx] > 0.002 {
			amp = 1
		}
		return amp
	}

	for x := 0; x < w; x++ {
		ao := sampleAt(oldEnv, x)
		an := sampleAt(newEnv, x)
		maxA := ao
		if an > maxA {
			maxA = an
		}
		for dy := 0; dy <= maxA; dy++ {
			inO := dy <= ao && len(oldEnv) > 0
			inN := dy <= an && len(newEnv) > 0
			var c color.RGBA
			switch {
			case inO && inN:
				c = bothCol
			case inO:
				c = oldCol
			default:
				c = newCol
			}
			if midY-dy >= 0 {
				img.SetRGBA(x, midY-dy, c)
			}
			if midY+dy < h {
				img.SetRGBA(x, midY+dy, c)
			}
		}
	}

	outPath := filepath.Join(scratch, "wave-"+sanitizeAssetName(relPath)+".png")
	f, err := os.Create(outPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		return ""
	}
	return outPath
}

func sanitizeAssetName(p string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", " ", "_", "..", "_", "#", "_")
	return r.Replace(p)
}

// AudioAdapter inspects WAV/FLAC/MP3/OGG/M4A metadata, emits playable Before &
// After audio sections for `furl diff --web`, and generates a pure-Go PNG
// dual-waveform overlay for PCM WAV files.
func AudioAdapter(_ context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	status := fileStatus(oldPath, newPath)
	oldM := inspectAudio(oldPath, path)
	newM := inspectAudio(newPath, path)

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

	fmtRate := func(sr int) string {
		if sr <= 0 {
			return ""
		}
		return fmt.Sprintf("%d Hz", sr)
	}
	fmtCh := func(ch int) string {
		switch ch {
		case 0:
			return ""
		case 1:
			return "1 (mono)"
		case 2:
			return "2 (stereo)"
		default:
			return fmt.Sprintf("%d ch", ch)
		}
	}
	fmtDur := func(d float64) string {
		if d <= 0 {
			return ""
		}
		return fmt.Sprintf("%.2fs", d)
	}
	fmtBits := func(b int) string {
		if b <= 0 {
			return ""
		}
		return fmt.Sprintf("%d-bit", b)
	}
	fmtOptSize := func(present bool, n int64) string {
		if !present {
			return ""
		}
		return fmtBytesZero(n)
	}

	addKV("sample_rate", fmtRate(oldM.sampleRate), fmtRate(newM.sampleRate))
	addKV("channels", fmtCh(oldM.channels), fmtCh(newM.channels))
	addKV("bit_depth", fmtBits(oldM.bitDepth), fmtBits(newM.bitDepth))
	addKV("duration", fmtDur(oldM.durationS), fmtDur(newM.durationS))
	addKV("size", fmtOptSize(oldPath != "", oldM.bytes), fmtOptSize(newPath != "", newM.bytes))

	fmtTag := strings.ToUpper(newM.format)
	if fmtTag == "" {
		fmtTag = strings.ToUpper(oldM.format)
	}
	if fmtTag == "" {
		fmtTag = "AUDIO"
	}

	var summary string
	switch {
	case oldPath == "":
		if newM.durationS > 0 {
			summary = fmt.Sprintf("%s %dHz %s added (%.2fs)", fmtTag, newM.sampleRate, fmtCh(newM.channels), newM.durationS)
		} else {
			summary = fmt.Sprintf("%s audio added (%s)", fmtTag, fmtBytesZero(newM.bytes))
		}
	case newPath == "":
		if oldM.durationS > 0 {
			summary = fmt.Sprintf("%s audio removed (%.2fs)", fmtTag, oldM.durationS)
		} else {
			summary = fmt.Sprintf("%s audio removed (%s)", fmtTag, fmtBytesZero(oldM.bytes))
		}
	case oldM.durationS > 0 && newM.durationS > 0:
		summary = fmt.Sprintf("%s %dHz, %.2fs → %.2fs", fmtTag, newM.sampleRate, oldM.durationS, newM.durationS)
	default:
		summary = fmt.Sprintf("%s audio (%s → %s)", fmtTag, fmtBytesZero(oldM.bytes), fmtBytesZero(newM.bytes))
	}

	fd := NewFileDiff("audio", path, status, summary)
	if len(items) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Audio Properties", Items: items})
	}
	wavePath := renderWaveformPNG(oldM.samples, newM.samples, scratch, path)
	fd.AddSection(Section{
		Kind:     KindAudio,
		Title:    "Playback & Waveform (coral = before, mint = after, yellow = overlap)",
		OldFile:  oldPath,
		NewFile:  newPath,
		DiffFile: wavePath,
	})
	return fd, nil
}

func fmtBytesInt(n int64) string {
	if n <= 0 {
		return ""
	}
	return fmtBytesZero(n)
}

func fmtBytesZero(n int64) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
