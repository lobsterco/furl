package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
)

type fixtureInfo struct {
	tags             int
	directBlobRel    string
	views            []viewMeta
	historyCommits   int
	encrypt          bool
	encryptRecipient string
	skipGit          bool
}

type viewMeta struct {
	name        string
	dirs        []string
	furlVariant bool
	gitSparse   bool
}

func buildFixture(cfg config, scenario, srcDir string) (fixtureInfo, error) {
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return fixtureInfo{}, err
	}
	var info fixtureInfo
	var err error
	switch scenario {
	case "small-files":
		_, _, err = writeSmallTree(srcDir, "src", cfg.SmallFiles, cfg.Seed, 50)
	case "big-single":
		info.directBlobRel = filepath.Join("weights", "model.bin")
		err = writeNoiseFile(filepath.Join(srcDir, info.directBlobRel), int64(cfg.BigSingleMB)<<20, cfg.Seed+11)
	case "big-multi":
		for i := 0; i < cfg.BigMultiN; i++ {
			rel := filepath.Join("weights", fmt.Sprintf("shard-%02d.bin", i))
			if err = writeNoiseFile(filepath.Join(srcDir, rel), int64(cfg.BigMultiMB)<<20, cfg.Seed+100+int64(i)); err != nil {
				break
			}
		}
	case "mixed":
		if _, _, err = writeSmallTree(srcDir, "src", cfg.MixedSmall, cfg.Seed+1, 20); err == nil {
			if err = writeMediumFiles(filepath.Join(srcDir, "data"), cfg.MixedMedN, int64(cfg.MixedMedMB)<<20, cfg.Seed+2); err == nil {
				err = writeNoiseFile(filepath.Join(srcDir, "weights", "model.bin"), int64(cfg.MixedLargeMB)<<20, cfg.Seed+3)
			}
		}
		if err == nil {
			err = writeTextFile(filepath.Join(srcDir, "data", "eval.csv"), []byte("id,score\n1,0.8\n2,0.9\n"))
		}
	case "tags":
		info.tags = cfg.TagCount
		if _, _, err = writeSmallTree(srcDir, "src", cfg.TagBaseFiles, cfg.Seed+4, 20); err == nil {
			if cfg.TagBaseMB > 0 {
				err = writeNoiseFile(filepath.Join(srcDir, "weights", "model.bin"), int64(cfg.TagBaseMB)<<20, cfg.Seed+5)
			}
		}
	case "fragmented":
		info.historyCommits = cfg.FragCommits
		if _, _, err = writeSmallTree(srcDir, "src", cfg.FragFiles, cfg.Seed+30, 20); err != nil {
			break
		}
	case "duplicates":
		for g := 0; g < cfg.DupGroups; g++ {
			for c := 0; c < cfg.DupCopies; c++ {
				rel := filepath.Join("data", fmt.Sprintf("group%02d", g), fmt.Sprintf("copy%02d.bin", c))
				if err = writeNoiseFile(filepath.Join(srcDir, rel), int64(cfg.DupMB)<<20, cfg.Seed+40+int64(g)); err != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
	case "large-fetch":
		info.directBlobRel = filepath.Join("weights", "model.bin")
		if _, _, err = writeSmallTree(srcDir, "src", cfg.FetchSmallFiles, cfg.Seed+50, 20); err == nil {
			if err = writeNoiseFile(filepath.Join(srcDir, info.directBlobRel), int64(cfg.FetchBigMB)<<20, cfg.Seed+51); err == nil {
				err = writeTextFile(filepath.Join(srcDir, ".furl", "views", "default.view"), []byte("src/**\n.furl/views/**\n"))
			}
		}
	case "million-files":
		_, _, err = writeSmallTree(srcDir, "src", cfg.MillionFiles, cfg.Seed+60, 100)
	case "many-tags":
		info.tags = cfg.ManyTags
		if _, _, err = writeSmallTree(srcDir, "src", cfg.ManyTagsBaseFiles, cfg.Seed+70, 20); err == nil {
			if cfg.ManyTagsBaseMB > 0 {
				err = writeNoiseFile(filepath.Join(srcDir, "weights", "model.bin"), int64(cfg.ManyTagsBaseMB)<<20, cfg.Seed+71)
			}
		}
	case "view-huge":
		info.views = []viewMeta{
			{name: "default", dirs: []string{"src"}, furlVariant: true, gitSparse: true},
			{name: "weights", dirs: []string{"weights"}, furlVariant: true, gitSparse: true},
		}
		if _, _, err = writeSmallTree(srcDir, "src", cfg.ViewHugeFiles, cfg.Seed+80, 20); err == nil {
			if err = writeNoiseFile(filepath.Join(srcDir, "weights", "model.bin"), int64(cfg.ViewHugeBigMB)<<20, cfg.Seed+81); err == nil {
				err = writeViewsMinimal(srcDir, []string{"src", "weights"})
			}
		}
	case "encrypted":
		info.encrypt = true
		info.skipGit = true
		if _, _, err = writeSmallTree(srcDir, "src", cfg.EncryptSmallFiles, cfg.Seed+90, 20); err == nil {
			if cfg.EncryptBigMB > 0 {
				err = writeNoiseFile(filepath.Join(srcDir, "weights", "model.bin"), int64(cfg.EncryptBigMB)<<20, cfg.Seed+91)
			}
		}
	case "duplicate-overflow":
		for g := 0; g < cfg.OverflowGroups; g++ {
			for c := 0; c < cfg.OverflowCopies; c++ {
				rel := filepath.Join("data", fmt.Sprintf("group%02d", g), fmt.Sprintf("copy%02d.bin", c))
				if err = writeNoiseFile(filepath.Join(srcDir, rel), int64(cfg.OverflowMB)<<20, cfg.Seed+100+int64(g)); err != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
	case "views":
		info.views = []viewMeta{
			{name: "default", dirs: []string{"src", "data"}, furlVariant: true, gitSparse: true},
			{name: "src", dirs: []string{"src"}, furlVariant: true, gitSparse: true},
			{name: "data", dirs: []string{"data"}, furlVariant: true, gitSparse: true},
			{name: "weights", dirs: []string{"weights"}, furlVariant: true, gitSparse: true},
		}
		if _, _, err = writeSmallTree(srcDir, "src", cfg.ViewSmall, cfg.Seed+6, 20); err == nil {
			if err = writeMediumFiles(filepath.Join(srcDir, "data"), cfg.ViewMedN, int64(cfg.ViewMedMB)<<20, cfg.Seed+7); err == nil {
				for i := 0; i < cfg.ViewBigN; i++ {
					rel := filepath.Join("weights", fmt.Sprintf("model-%02d.bin", i))
					if err = writeNoiseFile(filepath.Join(srcDir, rel), int64(cfg.ViewBigMB)<<20, cfg.Seed+20+int64(i)); err != nil {
						break
					}
				}
			}
		}
		if err == nil {
			err = writeViews(srcDir, cfg)
		}
	case "wide-files":
		err = writeWideTree(srcDir, "data", cfg.WideFiles, cfg.Seed+110)
	case "deep-files":
		err = writeDeepTree(srcDir, "data", cfg.DeepFiles, cfg.Seed+120)
	case "skewed-files":
		err = writeSkewedTree(srcDir, "data", cfg.SkewedFiles, cfg.Seed+130)
	case "unicode-files":
		err = writeUnicodeTree(srcDir, "data", cfg.UnicodeFiles, cfg.Seed+140)
	case "ignored-heavy":
		if _, _, err = writeSmallTree(srcDir, "src", cfg.IgnoredTracked, cfg.Seed+150, 50); err == nil {
			err = writeTextFile(filepath.Join(srcDir, ".gitignore"), []byte("ignored/**\n*.tmp\n"))
		}
		for i := 0; err == nil && i < cfg.IgnoredFiles; i++ {
			rel := filepath.Join("ignored", fmt.Sprintf("mod%02d", i%50), fmt.Sprintf("f%05d.tmp", i))
			err = writeTextFile(filepath.Join(srcDir, rel), benchFileBytes(i, cfg.Seed+151))
		}
	case "chunk-heavy":
		if _, _, err = writeSmallTree(srcDir, "src", cfg.ChunkHeavyFiles, cfg.Seed+160, 20); err == nil {
			err = writeNoiseFile(filepath.Join(srcDir, "weights", "model.bin"), int64(cfg.ChunkHeavyMB)<<20, cfg.Seed+161)
		}
	default:
		return fixtureInfo{}, fmt.Errorf("unknown scenario %q", scenario)
	}
	return info, err
}

func applyHistoryEdit(srcDir, label string, iter, files int) error {
	if files < 1 {
		files = 1
	}
	idx := iter % files
	rel := filepath.Join("src", fmt.Sprintf("mod%02d", idx%20), fmt.Sprintf("f%05d.txt", idx))
	data := []byte(fmt.Sprintf("%s fragment revision %d for file %d\n", label, iter, idx))
	return writeTextFile(filepath.Join(srcDir, rel), data)
}

func writeMediumFiles(dir string, count int, size int64, seed int64) error {
	for i := 0; i < count; i++ {
		if err := writeNoiseFile(filepath.Join(dir, fmt.Sprintf("part-%02d.bin", i)), size, seed+int64(i)); err != nil {
			return err
		}
	}
	return nil
}

func benchFileBytes(i int, seed int64) []byte {
	size := 160 + int((int64(i)*131+seed*17)%1700)
	b := make([]byte, 0, size)
	line := fmt.Sprintf("bench file %d seed %d\n", i, seed)
	for len(b) < size {
		b = append(b, line...)
	}
	return b[:size]
}

func writeWideTree(root, top string, count int, seed int64) error {
	dir := filepath.Join(root, top, "flat")
	for i := 0; i < count; i++ {
		if err := writeTextFile(filepath.Join(dir, fmt.Sprintf("f%06d.txt", i)), benchFileBytes(i, seed)); err != nil {
			return err
		}
	}
	return nil
}

func writeDeepTree(root, top string, count int, seed int64) error {
	for i := 0; i < count; i++ {
		parts := []string{root, top}
		v := i % 1024
		for level := 0; level < 10; level++ {
			parts = append(parts, fmt.Sprintf("l%02d", v&1))
			v >>= 1
		}
		for level := 0; level < 6; level++ {
			parts = append(parts, fmt.Sprintf("deep%d", level))
		}
		parts = append(parts, fmt.Sprintf("f%05d.txt", i))
		if err := writeTextFile(filepath.Join(parts...), benchFileBytes(i, seed)); err != nil {
			return err
		}
	}
	return nil
}

func writeSkewedTree(root, top string, count int, seed int64) error {
	giant := count * 4 / 5
	for i := 0; i < count; i++ {
		var p string
		if i < giant {
			p = filepath.Join(root, top, "giant", fmt.Sprintf("f%05d.txt", i))
		} else {
			p = filepath.Join(root, top, fmt.Sprintf("mod%04d", i-giant), "one.txt")
		}
		if err := writeTextFile(p, benchFileBytes(i, seed)); err != nil {
			return err
		}
	}
	return nil
}

func writeUnicodeTree(root, top string, count int, seed int64) error {
	for i := 0; i < count; i++ {
		rel := filepath.Join(top,
			fmt.Sprintf("日本語モジュール%02d", i%25),
			fmt.Sprintf("café-naïve-résumé-%06d-αβγδεζηθικλμνξοπρστυφχψω-long-τμήμα-파일-%05d.txt", i, i))
		if err := writeTextFile(filepath.Join(root, rel), benchFileBytes(i, seed)); err != nil {
			return err
		}
	}
	return nil
}

func writeSmallTree(root, top string, count int, seed int64, dirs int) (int64, int64, error) {
	if count < 0 {
		count = 0
	}
	if dirs < 1 {
		dirs = 1
	}
	var files, bytes int64
	for i := 0; i < count; i++ {
		sub := filepath.Join(top, fmt.Sprintf("mod%02d", i%dirs))
		rel := filepath.Join(sub, fmt.Sprintf("f%05d.txt", i))
		// Deterministic, vaguely source-like, compressible content.
		b := benchFileBytes(i, seed)
		if err := writeTextFile(filepath.Join(root, rel), b); err != nil {
			return 0, 0, err
		}
		files++
		bytes += int64(len(b))
	}
	return files, bytes, nil
}

func writeTextFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// writeNoiseFile writes deterministic incompressible bytes using a splitmix64
// stream. This is the worst case for compression and exercises chunk packing.
func writeNoiseFile(path string, size int64, seed int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	const bufSize = 1 << 20
	buf := make([]byte, bufSize)
	state := uint64(seed)*0x9E3779B97F4A7C15 + 0x123456789ABCDEF
	var remaining = size
	for remaining > 0 {
		n := int64(bufSize)
		if remaining < n {
			n = remaining
		}
		fillNoise(buf[:n], &state)
		if _, err := f.Write(buf[:n]); err != nil {
			return err
		}
		remaining -= n
	}
	return nil
}

func fillNoise(buf []byte, state *uint64) {
	// Fill 8 bytes at a time; splitmix64 is fast and produces incompressible
	// deterministic output.
	s := *state
	for i := 0; i+8 <= len(buf); i += 8 {
		s += 0x9E3779B97F4A7C15
		z := s
		z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
		z = (z ^ (z >> 27)) * 0x94D049BB133111EB
		z ^= z >> 31
		binary.LittleEndian.PutUint64(buf[i:], z)
	}
	for i := len(buf) &^ 7; i < len(buf); i++ {
		s += 0x9E3779B97F4A7C15
		z := s
		z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
		z = (z ^ (z >> 27)) * 0x94D049BB133111EB
		z ^= z >> 31
		buf[i] = byte(z)
	}
	*state = s
}

func writeViewsMinimal(root string, dirs []string) error {
	viewsDir := filepath.Join(root, ".furl", "views")
	if err := os.MkdirAll(viewsDir, 0o755); err != nil {
		return err
	}
	for _, d := range dirs {
		name := d
		content := fmt.Sprintf("%s/**\n.furl/views/**\n", d)
		if err := writeTextFile(filepath.Join(viewsDir, name+".view"), []byte(content)); err != nil {
			return err
		}
	}
	// default excludes everything except the first selected directory (unless
	// the caller already wrote it).
	return writeTextFile(filepath.Join(viewsDir, "default.view"), []byte("src/**\n.furl/views/**\n"))
}

func writeViews(root string, cfg config) error {
	viewsDir := filepath.Join(root, ".furl", "views")
	if err := os.MkdirAll(viewsDir, 0o755); err != nil {
		return err
	}
	write := func(name, globs string) error {
		return writeTextFile(filepath.Join(viewsDir, name+".view"), []byte(globs))
	}
	if err := write("default", "src/**\ndata/**\n.furl/views/**\n"); err != nil {
		return err
	}
	if err := write("src", "src/**\n.furl/views/**\n"); err != nil {
		return err
	}
	if err := write("data", "data/**\n.furl/views/**\n"); err != nil {
		return err
	}
	if err := write("weights", "weights/**\n.furl/views/**\n"); err != nil {
		return err
	}
	for i := 0; i < cfg.ExtraViews; i++ {
		// Extra valid views stress view metadata/selection without adding
		// duplicate clone variants for each one.
		mod := i % 20
		content := fmt.Sprintf("src/mod%02d/**\ndata/**\n.furl/views/**\n", mod)
		if err := write(fmt.Sprintf("extra%02d", i), content); err != nil {
			return err
		}
	}
	return nil
}
