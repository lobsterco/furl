// Command bench-workloads generates realistic repository workloads and
// benchmarks furl clone/checkout against Git and direct object downloads.
//
// Workloads cover pathological shapes:
//   - small-files: tens of thousands of tiny source files
//   - big-single: one huge binary file (default 256 MiB; scale to 10 GiB with -big-single-mb 10240)
//   - big-multi: several large binary files
//   - mixed: small source + medium data + one large model file
//   - tags: mixed tree plus hundreds of tag refs
//   - views: mixed tree with several sparse views, cloned full/default/named
//
// By default the remote is a local file:// object store under the workdir, and
// measured clones use the built ./cmd/furl binary and real `git` subprocesses.
// Pass -remote 's3://bucket/prefix/{scenario}' (or gs://, r2://, file://) to
// push/measure against a real object store; use {scenario} to keep each
// workload isolated. Use -git-full to also measure full (non-shallow) git
// clones, and -direct-blob=false to skip the raw blob comparison.
//
// Examples:
//
//	mise exec -- go run ./scripts/bench-workloads -quick
//	mise exec -- go run ./scripts/bench-workloads -scenarios big-single -big-single-mb 1024
//	mise exec -- go run ./scripts/bench-workloads -scenarios all -json results.json
//	mise exec -- go run ./scripts/bench-workloads -remote 's3://my-bucket/furl-bench/{scenario}' -scenarios mixed,views
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type config struct {
	WorkDir           string
	Keep              bool
	JSONOut           string
	FurlBin           string
	GitBin            string
	Remote            string
	Endpoint          string
	PathStyle         bool
	Scenarios         []string
	Quick             bool
	SkipGit           bool
	SkipFurl          bool
	GitFull           bool
	GitSparse         bool
	DirectBlob        bool
	Ops               bool
	OpsCold           bool
	CleanupRemote     bool
	MaxTotalMB        int
	Timeout           time.Duration
	Seed              int64
	SmallFiles        int
	BigSingleMB       int
	BigMultiN         int
	BigMultiMB        int
	MixedSmall        int
	MixedMedN         int
	MixedMedMB        int
	MixedLargeMB      int
	TagCount          int
	TagBaseFiles      int
	TagBaseMB         int
	ViewSmall         int
	ViewMedN          int
	ViewMedMB         int
	ViewBigN          int
	ViewBigMB         int
	ExtraViews        int
	FragFiles         int
	FragCommits       int
	DupGroups         int
	DupCopies         int
	DupMB             int
	MillionFiles      int
	FetchSmallFiles   int
	FetchBigMB        int
	ManyTags          int
	ManyTagsBaseFiles int
	ManyTagsBaseMB    int
	ViewHugeFiles     int
	ViewHugeBigMB     int
	OverflowGroups    int
	OverflowCopies    int
	OverflowMB        int
	EncryptSmallFiles int
	EncryptBigMB      int
	WideFiles         int
	DeepFiles         int
	SkewedFiles       int
	UnicodeFiles      int
	IgnoredTracked    int
	IgnoredFiles      int
	ChunkHeavyFiles   int
	ChunkHeavyMB      int
	OpsDirtyFiles     int
	OpsDeleteFiles    int
}

const allScenarios = "small-files,big-single,big-multi,mixed,tags,views,fragmented,duplicates,large-fetch,million-files,many-tags,view-huge,encrypted,duplicate-overflow,wide-files,deep-files,skewed-files,unicode-files,ignored-heavy,chunk-heavy"

func parseFlags() (config, error) {
	var cfg config
	var scenarios string
	fs := flag.NewFlagSet("bench-workloads", flag.ContinueOnError)
	fs.StringVar(&cfg.WorkDir, "workdir", "", "directory for fixtures/results (default: fresh temp dir)")
	fs.BoolVar(&cfg.Keep, "keep", false, "keep the workdir fixtures after the run")
	fs.StringVar(&cfg.JSONOut, "json", "", "optional path to write JSON results")
	fs.StringVar(&cfg.FurlBin, "furl-bin", "", "furl binary to benchmark (default: build ./cmd/furl)")
	fs.StringVar(&cfg.GitBin, "git-bin", "git", "git binary")
	fs.StringVar(&cfg.Remote, "remote", "", "optional furl remote URI template; use {scenario} for per-workload repos (default: local file:// remote per workload)")
	fs.StringVar(&cfg.Endpoint, "endpoint", "", "optional S3/GCS endpoint override for furl remote")
	fs.BoolVar(&cfg.PathStyle, "path-style", false, "use path-style addressing for furl remote")
	fs.StringVar(&scenarios, "scenarios", "all", "comma-separated workloads: "+allScenarios+", or all")
	fs.BoolVar(&cfg.Quick, "quick", false, "quick smoke sizes (roughly 1/50th of default data)")
	fs.BoolVar(&cfg.SkipGit, "skip-git", false, "skip git comparison variants")
	fs.BoolVar(&cfg.SkipFurl, "skip-furl", false, "skip furl variants")
	fs.BoolVar(&cfg.GitFull, "git-full", false, "also measure full (non-shallow) git clone")
	fs.BoolVar(&cfg.GitSparse, "git-sparse", true, "for views, also measure git partial + sparse checkout")
	fs.BoolVar(&cfg.DirectBlob, "direct-blob", true, "for big-single, measure raw blob download via the same remote store")
	fs.BoolVar(&cfg.Ops, "ops", false, "also benchmark warm status, one-file commit, and incremental push after clone")
	fs.BoolVar(&cfg.OpsCold, "ops-cold", false, "with -ops, also measure a cold furl status after clearing the local stat cache")
	fs.BoolVar(&cfg.CleanupRemote, "cleanup-remote", false, "delete all remote objects under each scenario prefix after measuring (use with -remote)")
	fs.IntVar(&cfg.MaxTotalMB, "max-total-mb", 2048, "refuse to generate a workload whose fixture exceeds this many MiB (0 disables guard)")
	fs.DurationVar(&cfg.Timeout, "timeout", 30*time.Minute, "per-command timeout")
	fs.Int64Var(&cfg.Seed, "seed", 1, "deterministic fixture seed")
	fs.IntVar(&cfg.SmallFiles, "small-files", 5000, "small-files scenario file count")
	fs.IntVar(&cfg.BigSingleMB, "big-single-mb", 256, "big-single scenario file size in MiB")
	fs.IntVar(&cfg.BigMultiN, "big-multi-files", 4, "big-multi scenario file count")
	fs.IntVar(&cfg.BigMultiMB, "big-multi-mb", 64, "big-multi scenario per-file MiB")
	fs.IntVar(&cfg.MixedSmall, "mixed-small-files", 1000, "mixed scenario small file count")
	fs.IntVar(&cfg.MixedMedN, "mixed-medium-files", 8, "mixed scenario medium file count")
	fs.IntVar(&cfg.MixedMedMB, "mixed-medium-mb", 4, "mixed scenario per-medium-file MiB")
	fs.IntVar(&cfg.MixedLargeMB, "mixed-large-mb", 64, "mixed scenario large file MiB")
	fs.IntVar(&cfg.TagCount, "tags", 250, "tags scenario tag count")
	fs.IntVar(&cfg.TagBaseFiles, "tags-base-files", 500, "tags scenario base small file count")
	fs.IntVar(&cfg.TagBaseMB, "tags-base-mb", 16, "tags scenario base large file MiB")
	fs.IntVar(&cfg.ViewSmall, "view-small-files", 1000, "views scenario src small file count")
	fs.IntVar(&cfg.ViewMedN, "view-medium-files", 8, "views scenario data file count")
	fs.IntVar(&cfg.ViewMedMB, "view-medium-mb", 4, "views scenario per-data-file MiB")
	fs.IntVar(&cfg.ViewBigN, "view-big-files", 2, "views scenario weights file count")
	fs.IntVar(&cfg.ViewBigMB, "view-big-mb", 64, "views scenario per-weights-file MiB")
	fs.IntVar(&cfg.ExtraViews, "extra-views", 4, "views scenario extra generated view definitions")
	fs.IntVar(&cfg.FragFiles, "frag-files", 1000, "fragmented scenario base small file count")
	fs.IntVar(&cfg.FragCommits, "frag-commits", 200, "fragmented scenario history commits (one file edited per commit)")
	fs.IntVar(&cfg.DupGroups, "dup-groups", 2, "duplicates scenario distinct content groups")
	fs.IntVar(&cfg.DupCopies, "dup-copies", 2, "duplicates scenario copies per group")
	fs.IntVar(&cfg.DupMB, "dup-mb", 32, "duplicates scenario per-file MiB")
	fs.IntVar(&cfg.MillionFiles, "million-files", 200000, "million-files scenario small file count (set 1000000 for true 1M)")
	fs.IntVar(&cfg.FetchSmallFiles, "fetch-small-files", 1000, "large-fetch scenario small source file count")
	fs.IntVar(&cfg.FetchBigMB, "fetch-big-mb", 256, "large-fetch scenario excluded big file MiB")
	fs.IntVar(&cfg.ManyTags, "many-tags", 2000, "many-tags scenario tag count")
	fs.IntVar(&cfg.ManyTagsBaseFiles, "many-tags-base-files", 200, "many-tags scenario base small file count")
	fs.IntVar(&cfg.ManyTagsBaseMB, "many-tags-base-mb", 8, "many-tags scenario base binary file MiB")
	fs.IntVar(&cfg.ViewHugeFiles, "view-huge-files", 50000, "view-huge scenario small source file count")
	fs.IntVar(&cfg.ViewHugeBigMB, "view-huge-big-mb", 128, "view-huge scenario excluded weights file MiB")
	fs.IntVar(&cfg.OverflowGroups, "overflow-groups", 2, "duplicate-overflow scenario distinct content groups")
	fs.IntVar(&cfg.OverflowCopies, "overflow-copies", 2, "duplicate-overflow scenario copies per group")
	fs.IntVar(&cfg.OverflowMB, "overflow-mb", 80, "duplicate-overflow scenario per-file MiB (unique bytes exceed 128 MiB carry cap at defaults)")
	fs.IntVar(&cfg.EncryptSmallFiles, "encrypt-small-files", 500, "encrypted scenario small file count")
	fs.IntVar(&cfg.EncryptBigMB, "encrypt-big-mb", 128, "encrypted scenario large file MiB")
	fs.IntVar(&cfg.WideFiles, "wide-files", 5000, "wide-files scenario file count (single flat directory)")
	fs.IntVar(&cfg.DeepFiles, "deep-files", 5000, "deep-files scenario file count (16-level directories)")
	fs.IntVar(&cfg.SkewedFiles, "skewed-files", 5000, "skewed-files scenario file count (giant dir + one-file modules)")
	fs.IntVar(&cfg.UnicodeFiles, "unicode-files", 2000, "unicode-files scenario file count (long unicode paths)")
	fs.IntVar(&cfg.IgnoredTracked, "ignored-tracked", 2000, "ignored-heavy scenario tracked file count")
	fs.IntVar(&cfg.IgnoredFiles, "ignored-files", 5000, "ignored-heavy scenario ignored file count")
	fs.IntVar(&cfg.ChunkHeavyFiles, "chunk-heavy-files", 500, "chunk-heavy scenario small file count")
	fs.IntVar(&cfg.ChunkHeavyMB, "chunk-heavy-mb", 64, "chunk-heavy scenario large file MiB")
	fs.IntVar(&cfg.OpsDirtyFiles, "ops-dirty-files", 100, "with -ops, number of files modified for dirty status/commit")
	fs.IntVar(&cfg.OpsDeleteFiles, "ops-delete-files", 100, "with -ops, number of files deleted for delete-heavy commit")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return cfg, err
	}
	if cfg.WorkDir == "" {
		dir, err := os.MkdirTemp("", "furl-bench-workloads-*")
		if err != nil {
			return cfg, err
		}
		cfg.WorkDir = dir
	}
	abs, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return cfg, err
	}
	cfg.WorkDir = abs
	if cfg.Endpoint == "" {
		cfg.Endpoint = os.Getenv("FURL_TEST_STORE_ENDPOINT")
		if cfg.Endpoint == "" {
			cfg.Endpoint = os.Getenv("FURL_TEST_S3_ENDPOINT")
		}
	}
	if !cfg.PathStyle && os.Getenv("FURL_TEST_S3_PATH_STYLE") == "1" {
		cfg.PathStyle = true
	}
	if cfg.Quick {
		cfg.SmallFiles = 100
		cfg.BigSingleMB = 16
		cfg.BigMultiN, cfg.BigMultiMB = 2, 4
		cfg.MixedSmall, cfg.MixedMedN, cfg.MixedMedMB, cfg.MixedLargeMB = 100, 2, 1, 4
		cfg.TagCount, cfg.TagBaseFiles, cfg.TagBaseMB = 10, 50, 2
		cfg.ViewSmall, cfg.ViewMedN, cfg.ViewMedMB = 50, 2, 1
		cfg.ViewBigN, cfg.ViewBigMB, cfg.ExtraViews = 1, 8, 1
		cfg.FragFiles, cfg.FragCommits = 100, 10
		cfg.DupGroups, cfg.DupCopies, cfg.DupMB = 1, 2, 1
		cfg.MillionFiles = 1000
		cfg.FetchSmallFiles, cfg.FetchBigMB = 100, 16
		cfg.ManyTags, cfg.ManyTagsBaseFiles, cfg.ManyTagsBaseMB = 50, 50, 2
		cfg.ViewHugeFiles, cfg.ViewHugeBigMB = 1000, 16
		cfg.OverflowGroups, cfg.OverflowCopies, cfg.OverflowMB = 1, 2, 4
		cfg.EncryptSmallFiles, cfg.EncryptBigMB = 100, 16
		cfg.WideFiles, cfg.DeepFiles, cfg.SkewedFiles = 200, 200, 200
		cfg.UnicodeFiles = 100
		cfg.IgnoredTracked, cfg.IgnoredFiles = 100, 200
		cfg.ChunkHeavyFiles, cfg.ChunkHeavyMB = 50, 8
		cfg.OpsDirtyFiles, cfg.OpsDeleteFiles = 20, 20
	}
	if cfg.Seed == 0 {
		cfg.Seed = 1
	}
	cfg.Scenarios, err = parseScenarios(scenarios)
	return cfg, err
}

func parseScenarios(raw string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if name == "all" {
			raw = allScenarios
			return parseScenarios(raw)
		}
		switch name {
		case "small-files", "big-single", "big-multi", "mixed", "tags", "views", "fragmented", "duplicates", "large-fetch", "million-files", "many-tags", "view-huge", "encrypted", "duplicate-overflow",
			"wide-files", "deep-files", "skewed-files", "unicode-files", "ignored-heavy", "chunk-heavy":
		default:
			return nil, fmt.Errorf("unknown scenario %q (choose from %s, all)", name, allScenarios)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no scenarios selected")
	}
	return out, nil
}

type scenarioResult struct {
	Name         string  `json:"name"`
	FixtureMiB   float64 `json:"fixture_mib"`
	FixtureFiles int64   `json:"fixture_files"`
	Tags         int     `json:"tags"`
	SetupGit     string  `json:"setup_git"`
	SetupFurl    string  `json:"setup_furl"`
	Remote       string  `json:"remote"`
	Rows         []row   `json:"rows"`
}

type row struct {
	Scenario  string  `json:"scenario"`
	Variant   string  `json:"variant"`
	Tool      string  `json:"tool"`
	Seconds   float64 `json:"seconds"`
	MiBPerSec float64 `json:"mib_per_sec"`
	OutMiB    float64 `json:"out_mib"`
	OutFiles  int64   `json:"out_files"`
	MaxRSSMiB float64 `json:"max_rss_mib,omitempty"`
	Tags      int64   `json:"tags,omitempty"`
	Status    string  `json:"status"`
	Note      string  `json:"note,omitempty"`
}

type report struct {
	GeneratedAt string           `json:"generated_at"`
	Host        hostInfo         `json:"host"`
	FurlVersion string           `json:"furl_version"`
	GitVersion  string           `json:"git_version"`
	Config      config           `json:"config"`
	Scenarios   []scenarioResult `json:"scenarios"`
}

type hostInfo struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	CPUs    int    `json:"cpus"`
	WorkDir string `json:"workdir"`
}

func main() {
	cfg, err := parseFlags()
	if err != nil {
		fmt.Fprintf(os.Stderr, "bench-workloads: %v\n", err)
		os.Exit(2)
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		fatal(err)
	}
	if cfg.Remote != "" && len(cfg.Scenarios) > 1 && !strings.Contains(cfg.Remote, "{scenario}") {
		fatal(fmt.Errorf("-remote with multiple scenarios must include {scenario} so workloads do not collide"))
	}

	ctx := context.Background()
	repoRoot, err := findRepoRoot()
	if err != nil {
		fatal(err)
	}
	furlBin := cfg.FurlBin
	if furlBin == "" && !cfg.SkipFurl {
		furlBin = filepath.Join(cfg.WorkDir, "furl-bench-bin")
		fmt.Printf("building furl binary -> %s\n", furlBin)
		if err := buildFurl(ctx, repoRoot, furlBin); err != nil {
			fatal(err)
		}
	}
	rep := report{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Host:        hostInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), WorkDir: cfg.WorkDir},
		Config:      cfg,
	}
	if !cfg.SkipFurl {
		rep.FurlVersion = commandVersion(ctx, furlBin, "version")
	}
	if !cfg.SkipGit {
		rep.GitVersion = commandVersion(ctx, cfg.GitBin, "--version")
	}
	fmt.Printf("host=%s/%s cpus=%d workdir=%s\n", rep.Host.OS, rep.Host.Arch, rep.Host.CPUs, cfg.WorkDir)
	if rep.FurlVersion != "" {
		fmt.Printf("furl=%s\n", rep.FurlVersion)
	}
	if rep.GitVersion != "" {
		fmt.Printf("git=%s\n", rep.GitVersion)
	}

	failed := false
	for _, name := range cfg.Scenarios {
		fmt.Printf("\n==> workload: %s\n", name)
		res, err := runScenario(ctx, cfg, repoRoot, furlBin, name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "workload %s failed: %v\n", name, err)
			failed = true
			continue
		}
		rep.Scenarios = append(rep.Scenarios, res)
		printScenario(res)
		if scenarioFailed(res) {
			failed = true
		}
		if !cfg.Keep && !scenarioFailed(res) {
			_ = os.RemoveAll(filepath.Join(cfg.WorkDir, name))
		}
	}

	printSummary(rep)
	if cfg.JSONOut != "" {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			fatal(err)
		}
		if err := os.WriteFile(cfg.JSONOut, append(b, '\n'), 0o644); err != nil {
			fatal(err)
		}
		fmt.Printf("wrote %s\n", cfg.JSONOut)
	}
	if !cfg.Keep && !failed && cfg.Remote == "" {
		// Only remove the workdir if the JSON output does not live inside it.
		if cfg.JSONOut == "" || !strings.HasPrefix(mustAbs(cfg.JSONOut), cfg.WorkDir+string(filepath.Separator)) {
			_ = os.RemoveAll(cfg.WorkDir)
		}
	}
	if failed {
		os.Exit(1)
	}
}

func printScenario(res scenarioResult) {
	fmt.Printf("fixture: %.1f MiB, %d files, %d tags; remote=%s\n", res.FixtureMiB, res.FixtureFiles, res.Tags, res.Remote)
	if res.SetupGit != "" {
		fmt.Printf("setup: git=%s", res.SetupGit)
		if res.SetupFurl != "" {
			fmt.Printf(" furl=%s", res.SetupFurl)
		}
		fmt.Println()
	} else if res.SetupFurl != "" {
		fmt.Printf("setup: furl=%s\n", res.SetupFurl)
	}
	fmt.Printf("%-18s %-18s %-8s %10s %10s %9s %10s %8s %8s %s\n",
		"VARIANT", "TOOL", "STATUS", "SECONDS", "MiB/S", "OUT_MiB", "OUT_FILES", "RSS_MiB", "TAGS", "NOTE")
	for _, r := range res.Rows {
		note := r.Note
		if r.Status != "ok" {
			if note != "" {
				note = r.Status + "; " + note
			} else {
				note = r.Status
			}
		}
		fmt.Printf("%-18s %-18s %-8s %10.3f %10.2f %9.1f %10d %8.1f %8d %s\n",
			r.Variant, r.Tool, statusShort(r.Status), r.Seconds, r.MiBPerSec, r.OutMiB, r.OutFiles, r.MaxRSSMiB, r.Tags, note)
	}
}

func statusShort(s string) string {
	if s == "ok" {
		return "ok"
	}
	if strings.HasPrefix(s, "skipped") {
		return "skip"
	}
	return "ERROR"
}

func scenarioFailed(res scenarioResult) bool {
	for _, r := range res.Rows {
		if r.Status != "ok" && !strings.HasPrefix(r.Status, "skipped") {
			return true
		}
	}
	return false
}

func printSummary(rep report) {
	if len(rep.Scenarios) == 0 {
		return
	}
	fmt.Printf("\n===================== Benchmark Summary =====================\n")
	fmt.Printf("%-18s %-22s %10s %-22s %10s\n", "SCENARIO", "FURL", "SECONDS", "GIT", "SECONDS")
	for _, sc := range rep.Scenarios {
		furlName, furlSec := "", 0.0
		gitName, gitSec := "", 0.0
		for _, r := range sc.Rows {
			if r.Status != "ok" {
				continue
			}
			if r.Tool == "furl" && furlName == "" {
				furlName, furlSec = r.Variant, r.Seconds
			}
			if r.Tool == "git" && gitName == "" {
				gitName, gitSec = r.Variant, r.Seconds
			}
		}
		if furlName == "" && gitName == "" {
			continue
		}
		fmt.Printf("%-18s %-22s %10.3f %-22s %10.3f\n", sc.Name, furlName, furlSec, gitName, gitSec)
	}
	fmt.Println("==============================================================")
}

func commandVersion(ctx context.Context, bin string, args ...string) string {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := runCombined(cctx, "", nil, bin, args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(firstLine(out))
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func mustAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "bench-workloads: %v\n", err)
	os.Exit(1)
}
