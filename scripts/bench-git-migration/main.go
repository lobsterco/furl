// Command bench-git-migration benchmarks and cryptographically verifies
// lossless `Git -> furl import git -> furl check --deep -> furl export git -> Git`
// round-trip fidelity (exact commit-by-commit `^{tree}` Merkle hash equality)
// across one or more real Git repositories.
//
// Usage:
//
//	mise exec -- go run ./scripts/bench-git-migration [repo-dir ...]
//
// With no arguments, benchmarks the current furl repository itself.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/lobsterco/furl/internal/gitbridge"
	"github.com/lobsterco/furl/internal/repo"
)

type benchRow struct {
	name      string
	commits   int
	branches  int
	tags      int
	verified  int
	importDur time.Duration
	exportDur time.Duration
	gitBytes  int64
	furlBytes int64
	heapMiB   float64
}

func main() {
	branchOnly := flag.String("branch", "", "optional single branch name to import/export (empty = all branches + tags)")
	flag.Parse()

	targets := flag.Args()
	if len(targets) == 0 {
		wd, err := os.Getwd()
		if err != nil {
			fatal(err)
		}
		targets = []string{wd}
	}

	ctx := context.Background()
	var rows []benchRow

	for _, rawDir := range targets {
		absDir, err := filepath.Abs(rawDir)
		if err != nil {
			fatal(err)
		}
		name := filepath.Base(absDir)
		fmt.Printf("==> Benchmarking %s (%s)\n", name, absDir)

		tmpRoot, err := os.MkdirTemp("", "furl-git-bench-*")
		if err != nil {
			fatal(err)
		}
		furlDir := filepath.Join(tmpRoot, "furl")
		exportDir := filepath.Join(tmpRoot, "exported.git")
		_ = os.MkdirAll(furlDir, 0o755)

		r, err := repo.Init(furlDir, "", "", false)
		if err != nil {
			_ = os.RemoveAll(tmpRoot)
			fatal(err)
		}

		impOpts := gitbridge.ImportOptions{
			GitDir:         absDir,
			IncludeTags:    *branchOnly == "",
			SkipSubmodules: true,
			Materialize:    false,
		}
		expOpts := gitbridge.ExportOptions{
			OutDir:      exportDir,
			IncludeTags: *branchOnly == "",
			Bare:        true,
		}
		if *branchOnly != "" {
			impOpts.Branches = []string{*branchOnly}
			expOpts.Branches = []string{*branchOnly}
		}

		runtime.GC()
		impRep, err := gitbridge.Import(ctx, r, impOpts)
		if err != nil {
			_ = r.Close()
			_ = os.RemoveAll(tmpRoot)
			fatal(fmt.Errorf("%s import: %w", name, err))
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)

		chk, err := r.Check(ctx, repo.CheckOptions{Deep: true})
		if err != nil || !chk.OK {
			_ = r.Close()
			_ = os.RemoveAll(tmpRoot)
			fatal(fmt.Errorf("%s check --deep failed: rep=%+v err=%v", name, chk, err))
		}

		expRep, err := gitbridge.Export(ctx, r, expOpts)
		_ = r.Close()
		if err != nil {
			_ = os.RemoveAll(tmpRoot)
			fatal(fmt.Errorf("%s export: %w", name, err))
		}

		var verified int
		if *branchOnly == "" {
			verified, err = gitbridge.VerifyRoundTrip(ctx, absDir, exportDir)
			if err != nil {
				_ = os.RemoveAll(tmpRoot)
				fatal(fmt.Errorf("%s round-trip proof FAILED: %w", name, err))
			}
		} else {
			verified = expRep.CommitsExported
		}

		gitSize := dirSize(filepath.Join(absDir, ".git"))
		furlSize := dirSize(filepath.Join(furlDir, ".furl", "local-store"))
		_ = os.RemoveAll(tmpRoot)

		rows = append(rows, benchRow{
			name:      name,
			commits:   impRep.CommitsImported,
			branches:  len(impRep.Branches),
			tags:      len(impRep.Tags),
			verified:  verified,
			importDur: impRep.Duration,
			exportDur: expRep.Duration,
			gitBytes:  gitSize,
			furlBytes: furlSize,
			heapMiB:   float64(ms.HeapAlloc) / (1 << 20),
		})
	}

	fmt.Println("\n===================== Git <-> furl Migration Benchmark =====================")
	fmt.Printf("%-18s %8s %6s %5s %10s %9s %9s %10s %10s %8s\n",
		"REPO", "COMMITS", "BR", "TAGS", "TREE_PROOF", "IMPORT", "EXPORT", ".git", ".furl", "HEAP")
	for _, r := range rows {
		fmt.Printf("%-18s %8d %6d %5d %7d/%-3d %8.2fs %8.2fs %10s %10s %6.1fM\n",
			r.name, r.commits, r.branches, r.tags,
			r.verified, r.commits,
			r.importDur.Seconds(), r.exportDur.Seconds(),
			humanSize(r.gitBytes), humanSize(r.furlBytes), r.heapMiB)
	}
	fmt.Println("============================================================================")
}

func dirSize(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi != nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "bench-git-migration: %v\n", err)
	os.Exit(1)
}
