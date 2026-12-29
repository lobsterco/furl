// Command perf-audit runs a systematic CLI performance matrix for every core
// furl scenario: status, commit variants, clone variants, pull/push/fetch,
// old-commit metadata reads (cat/log/tree/ls/diff), merge, maintenance
// (check/clean/backfill/compact), encrypted variants, and scaling knobs.
//
// Every row runs the built furl binary as a subprocess and records wall time
// and peak RSS. Request counts and transferred bytes come from the in-process
// audit test (pkg/repo TestPerfAuditCoreMatrix, FURL_PERF=1) which wraps the
// remote store with a counting wrapper; see docs/13-perf-audit.md for the
// combined matrix and measured numbers.
//
// Examples:
//
//	mise exec -- go run ./scripts/perf-audit -quick
//	mise exec -- go run ./scripts/perf-audit -files 5000 -large-mb 64 \
//	  -json /tmp/perf-audit.json
//	mise exec -- go run ./scripts/perf-audit -baseline /tmp/base.json -json /tmp/new.json
//	mise exec -- go run ./scripts/perf-audit -only cat,log,tree -keep
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
)

type config struct {
	WorkDir        string
	Keep           bool
	JSONOut        string
	Baseline       string
	FurlBin        string
	Only           []string
	Files          int
	LargeMB        int
	HistoryCommits int
	Timeout        time.Duration
	Quick          bool
}

type row struct {
	Scenario     string  `json:"scenario"`
	Op           string  `json:"op"`
	WallMS       float64 `json:"wall_ms"`
	PeakRSSMiB   float64 `json:"peak_rss_mib"`
	Status       string  `json:"status"`
	HistoryIndex int64   `json:"history_index_bytes,omitempty"`
}

type report struct {
	Config struct {
		Files          int `json:"files"`
		LargeMB        int `json:"large_mb"`
		HistoryCommits int `json:"history_commits"`
	} `json:"config"`
	Rows []row `json:"rows"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "perf-audit:", err)
		os.Exit(1)
	}
}

func parseFlags() (config, error) {
	var cfg config
	var only string
	fs := flag.NewFlagSet("perf-audit", flag.ContinueOnError)
	fs.StringVar(&cfg.WorkDir, "workdir", "", "directory for fixtures/results (default: fresh temp dir)")
	fs.BoolVar(&cfg.Keep, "keep", false, "keep the workdir fixtures after the run")
	fs.StringVar(&cfg.JSONOut, "json", "", "optional path to write JSON results")
	fs.StringVar(&cfg.Baseline, "baseline", "", "optional previous JSON report to diff against")
	fs.StringVar(&cfg.FurlBin, "furl-bin", "", "furl binary to benchmark (default: build ./cmd/furl)")
	fs.StringVar(&only, "only", "", "comma-separated scenario prefixes to run")
	fs.IntVar(&cfg.Files, "files", 1000, "small files in the fixture")
	fs.IntVar(&cfg.LargeMB, "large-mb", 8, "large binary fixture size in MiB")
	fs.IntVar(&cfg.HistoryCommits, "history-commits", 20, "extra commits in the fixture history (index/heap scaling)")
	fs.DurationVar(&cfg.Timeout, "timeout", 5*time.Minute, "per-command timeout")
	fs.BoolVar(&cfg.Quick, "quick", false, "small fixture (200 files, 4 MiB, 8 history commits)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return cfg, err
	}
	if cfg.Quick {
		cfg.Files, cfg.LargeMB, cfg.HistoryCommits = 200, 4, 8
	}
	if cfg.Files < 20 {
		cfg.Files = 20
	}
	if cfg.LargeMB < 1 {
		cfg.LargeMB = 1
	}
	if cfg.HistoryCommits < 0 {
		cfg.HistoryCommits = 0
	}
	for _, part := range strings.Split(only, ",") {
		if p := strings.TrimSpace(part); p != "" {
			cfg.Only = append(cfg.Only, p)
		}
	}
	return cfg, nil
}

type runner struct {
	cfg  config
	bin  string
	rows []row
	work string
}

func (r *runner) rowName(scenario, op string) bool {
	if len(r.cfg.Only) == 0 {
		return true
	}
	name := scenario
	for _, p := range r.cfg.Only {
		if strings.HasPrefix(name, p) || strings.HasPrefix(name+"/", p) || strings.HasPrefix(name+"/"+op, p) {
			return true
		}
	}
	return false
}

func (r *runner) run(dir string, extraEnv []string, args ...string) (time.Duration, float64, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin, args...)
	cmd.Dir = dir
	env := append(append([]string{}, os.Environ()...), "FURL_NO_PROGRESS=1")
	env = append(env, extraEnv...)
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	start := time.Now()
	err := cmd.Run()
	dur := time.Since(start)
	rss := 0.0
	if cmd.ProcessState != nil {
		if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && ru != nil {
			v := float64(ru.Maxrss)
			if runtime.GOOS == "darwin" {
				rss = v / (1 << 20)
			} else {
				rss = v / (1 << 10)
			}
		}
	}
	return dur, rss, buf.String(), err
}

func shortOut(out string) string {
	out = strings.TrimSpace(out)
	out = strings.ReplaceAll(out, "\n", " | ")
	if len(out) > 200 {
		out = out[:200] + "..."
	}
	return out
}

func (r *runner) measureRaw(scenario, op, dir string, env []string, expectErr bool, args ...string) error {
	if !r.rowName(scenario, op) {
		return nil
	}
	dur, rss, out, err := r.run(dir, env, args...)
	status := "ok"
	if err != nil {
		if expectErr {
			status = "expected-error"
		} else {
			return fmt.Errorf("%s/%s: %v (output: %s)", scenario, op, err, shortOut(out))
		}
	} else if expectErr {
		return fmt.Errorf("%s/%s: expected error, got success (output: %s)", scenario, op, shortOut(out))
	}
	rw := row{
		Scenario:   scenario,
		Op:         op,
		WallMS:     float64(dur.Microseconds()) / 1000.0,
		PeakRSSMiB: rss,
		Status:     status,
	}
	r.rows = append(r.rows, rw)
	fmt.Printf("PERF_CLI|%s|%s|wall_ms=%.1f|peak_rss_mib=%.1f|status=%s\n",
		scenario, op, rw.WallMS, rw.PeakRSSMiB, rw.Status)
	return nil
}

func (r *runner) measure(scenario, op, dir string, env []string, args ...string) error {
	return r.measureRaw(scenario, op, dir, env, false, args...)
}

func (r *runner) measureErr(scenario, op, dir string, env []string, args ...string) error {
	return r.measureRaw(scenario, op, dir, env, true, args...)
}

func (r *runner) runOK(dir string, env []string, args ...string) (string, error) {
	_, _, out, err := r.run(dir, env, args...)
	if err != nil {
		return out, fmt.Errorf("%s: %v (output: %s)", strings.Join(args, " "), err, shortOut(out))
	}
	return out, nil
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func deterministicBytes(n int) []byte {
	b := make([]byte, n)
	var x uint64 = 0x9e3779b97f4a7c15
	for i := range b {
		x ^= x << 7
		x ^= x >> 9
		x ^= x << 8
		b[i] = byte(x)
	}
	return b
}

func parseOldHash(out string) (string, error) {
	var entries []struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &entries); err != nil {
		return "", err
	}
	if len(entries) == 0 || entries[0].Hash == "" {
		return "", errors.New("no snapshot hash in log output")
	}
	return entries[0].Hash, nil
}

func run() error {
	cfg, err := parseFlags()
	if err != nil {
		return err
	}
	ctx := context.Background()
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	work := cfg.WorkDir
	if work == "" {
		dir, err := os.MkdirTemp("", "furl-perf-audit-")
		if err != nil {
			return err
		}
		work = dir
	}
	if abs, err := filepath.Abs(work); err == nil {
		work = abs
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	defer func() {
		if !cfg.Keep {
			_ = os.RemoveAll(work)
		}
	}()

	bin := cfg.FurlBin
	if bin == "" {
		bin = filepath.Join(work, "furl")
		if err := buildFurl(ctx, repoRoot, bin); err != nil {
			return err
		}
	} else if abs, err := filepath.Abs(bin); err == nil {
		bin = abs
	}

	r := &runner{cfg: cfg, bin: bin, work: work}
	remoteDir := filepath.Join(work, "remote")
	remoteURI := "file://" + remoteDir
	repoDir := filepath.Join(work, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		return err
	}
	if _, err := r.runOK(work, nil, "init", remoteURI, repoDir); err != nil {
		return err
	}

	// Fixture files: half under src/, half under data/, one deep path, one
	// large binary, and a named view.
	largeBytes := deterministicBytes(cfg.LargeMB << 20)
	dataRel := ""
	for i := 0; i < cfg.Files; i++ {
		var rel string
		switch i % 3 {
		case 0, 1:
			rel = fmt.Sprintf("src/m%02d/f%04d.py", i%12, i)
		default:
			rel = fmt.Sprintf("data/d%02d/f%04d.txt", i%8, i)
			if dataRel == "" {
				dataRel = rel
			}
		}
		if err := writeFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(fmt.Sprintf("audit file %d\n", i))); err != nil {
			return err
		}
	}
	if err := writeFile(filepath.Join(repoDir, "weights", "model.bin"), largeBytes); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "deep", "a", "b", "c", "d", "e", "f.txt"), []byte("deep file\n")); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, ".furl", "views", "src.view"), []byte("src/**\n")); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "commit", "base"); err != nil {
		return err
	}
	baseOut, err := r.runOK(repoDir, nil, "log", "main", "-n", "1", "--json")
	if err != nil {
		return err
	}
	oldHash, err := parseOldHash(baseOut)
	if err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "tag", "create", "old"); err != nil {
		return err
	}

	// Additional history commits (cheap, grows snapshot history and index).
	for i := 0; i < cfg.HistoryCommits; i++ {
		rel := fmt.Sprintf("src/m%02d/f%04d.py", i%12, i)
		if err := writeFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(fmt.Sprintf("history commit %d\n", i))); err != nil {
			return err
		}
		if _, err := r.runOK(repoDir, nil, "commit", fmt.Sprintf("history %d", i)); err != nil {
			return err
		}
	}
	if err := r.measure("setup", "push-base", repoDir, nil, "push"); err != nil {
		return err
	}

	// ---- status -----------------------------------------------------------
	if err := r.measure("status", "warm", repoDir, nil, "status"); err != nil {
		return err
	}
	if err := r.measure("status", "path-filter", repoDir, nil, "status", "src/m00"); err != nil {
		return err
	}
	if db, derr := workspace.OpenState(repoDir); derr == nil {
		_ = db.ClearAllStats()
		_ = db.Close()
	}
	if err := r.measure("status", "cold", repoDir, nil, "status"); err != nil {
		return err
	}
	if err := r.measure("status", "json", repoDir, nil, "status", "--json"); err != nil {
		return err
	}

	// ---- commit variants --------------------------------------------------
	small := "src/m00/f0000.py"
	if err := writeFile(filepath.Join(repoDir, small), []byte("audit modify\n")); err != nil {
		return err
	}
	if err := r.measure("commit", "modify", repoDir, nil, "commit", "modify"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "src/m00/added.txt"), []byte("audit add\n")); err != nil {
		return err
	}
	if err := r.measure("commit", "add", repoDir, nil, "commit", "add"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "src/m00/delete_me.txt"), []byte("audit delete\n")); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "commit", "seed delete"); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(repoDir, "src/m00/delete_me.txt")); err != nil {
		return err
	}
	if err := r.measure("commit", "delete", repoDir, nil, "commit", "delete"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "src/m00/rename_me.txt"), []byte("audit rename\n")); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "commit", "seed rename"); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(repoDir, "src/m00/rename_me.txt"), filepath.Join(repoDir, "src/m00/renamed.txt")); err != nil {
		return err
	}
	if err := r.measure("commit", "rename", repoDir, nil, "commit", "rename"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "src/m02/expand.txt"), []byte("file to dir\n")); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "commit", "seed filetodir"); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(repoDir, "src/m02/expand.txt")); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "src/m02/expand", "child.txt"), []byte("child\n")); err != nil {
		return err
	}
	if err := r.measure("commit", "file-to-dir", repoDir, nil, "commit", "file to dir"); err != nil {
		return err
	}
	if err := r.measure("push", "incremental", repoDir, nil, "push"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "weights", "model.bin"), append(append([]byte(nil), largeBytes...), []byte("audit append")...)); err != nil {
		return err
	}
	if err := r.measure("commit", "large-modify", repoDir, nil, "commit", "large modify"); err != nil {
		return err
	}
	if err := r.measure("push", "large", repoDir, nil, "push"); err != nil {
		return err
	}

	// ---- old-commit metadata reads (fresh cold repo) ----------------------
	coldDir := filepath.Join(work, "cold-repo")
	if _, err := r.runOK(work, nil, "init", remoteURI, coldDir); err != nil {
		return err
	}
	if err := r.measure("cat", "old-cold", coldDir, nil, "cat", small, "--ref", oldHash); err != nil {
		return err
	}
	if err := r.measureErr("cat", "absent", coldDir, nil, "cat", "does/not/exist.txt", "--ref", oldHash); err != nil {
		return err
	}
	coldLogDir := filepath.Join(work, "cold-log-repo")
	if _, err := r.runOK(work, nil, "init", remoteURI, coldLogDir); err != nil {
		return err
	}
	if err := r.measure("log", "old-cold", coldLogDir, nil, "log", "-n", "5", oldHash); err != nil {
		return err
	}
	coldTreeDir := filepath.Join(work, "cold-tree-repo")
	if _, err := r.runOK(work, nil, "init", remoteURI, coldTreeDir); err != nil {
		return err
	}
	if err := r.measure("tree", "old-cold", coldTreeDir, nil, "tree", "--ref", oldHash, "--depth", "1"); err != nil {
		return err
	}
	coldLsDir := filepath.Join(work, "cold-ls-repo")
	if _, err := r.runOK(work, nil, "init", remoteURI, coldLsDir); err != nil {
		return err
	}
	if err := r.measure("ls", "old-cold", coldLsDir, nil, "ls", "-R", "--ref", oldHash); err != nil {
		return err
	}

	// ---- log / tree / ls / diff on the source repo ------------------------
	if err := r.measure("log", "recent", repoDir, nil, "log", "-n", "1"); err != nil {
		return err
	}
	if err := r.measure("log", "full", repoDir, nil, "log", "-n", "10000"); err != nil {
		return err
	}
	if err := r.measure("log", "path", repoDir, nil, "log", "--path", small, "-n", "100"); err != nil {
		return err
	}
	if err := r.measure("tree", "recent", repoDir, nil, "tree", "--depth", "2"); err != nil {
		return err
	}
	if err := r.measure("tree", "old", repoDir, nil, "tree", "--ref", oldHash, "--depth", "1"); err != nil {
		return err
	}
	if err := r.measure("tree", "deep", repoDir, nil, "tree", "deep/a/b/c/d/e"); err != nil {
		return err
	}
	if err := r.measure("ls", "recent", repoDir, nil, "ls"); err != nil {
		return err
	}
	if err := r.measure("ls", "recursive-old", repoDir, nil, "ls", "-R", "--ref", oldHash); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, small), []byte("audit diff\n")); err != nil {
		return err
	}
	if err := r.measure("diff", "worktree", repoDir, nil, "diff"); err != nil {
		return err
	}
	if err := r.measure("diff", "stat", repoDir, nil, "diff", "--stat"); err != nil {
		return err
	}
	if err := r.measure("diff", "commits", repoDir, nil, "diff", oldHash, "main", "--stat"); err != nil {
		return err
	}
	if err := r.measure("diff", "commits-full", repoDir, nil, "diff", oldHash, "main"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, small), []byte("audit file 0\n")); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "commit", "restore small"); err != nil {
		return err
	}

	// ---- merge ------------------------------------------------------------
	if _, err := r.runOK(repoDir, nil, "branch", "new", "feature"); err != nil {
		return err
	}
	featureDir := filepath.Join(repoDir, ".furl", "work", "feature")
	if err := writeFile(filepath.Join(featureDir, "src/m04/feature.txt"), []byte("feature\n")); err != nil {
		return err
	}
	if _, err := r.runOK(featureDir, nil, "commit", "feature work"); err != nil {
		return err
	}
	if err := r.measure("merge", "auto-commit", repoDir, nil, "merge", "feature", "-m", "land feature"); err != nil {
		return err
	}
	if err := r.measure("push", "after-merge", repoDir, nil, "push"); err != nil {
		return err
	}

	// ---- clones ------------------------------------------------------------
	cloneFullDir := filepath.Join(work, "clone-full")
	if err := r.measure("clone", "full", work, nil, "clone", remoteURI, cloneFullDir); err != nil {
		return err
	}
	cloneSparseDir := filepath.Join(work, "clone-sparse")
	if err := r.measure("clone", "sparse", work, nil, "clone", remoteURI, cloneSparseDir, "--only", "src/**"); err != nil {
		return err
	}
	cloneMetaDir := filepath.Join(work, "clone-meta")
	if err := r.measure("clone", "metadata-only", work, nil, "clone", remoteURI, cloneMetaDir, "--only", "src/**", "--depth", "0", "--metadata-only"); err != nil {
		return err
	}

	// Clone-side reads.
	if err := r.measure("cat", "head", cloneSparseDir, nil, "cat", small); err != nil {
		return err
	}
	if err := r.measure("cat", "head-unmaterialized", cloneSparseDir, nil, "cat", dataRel); err != nil {
		return err
	}
	if err := r.measure("tree", "clone-recent", cloneSparseDir, nil, "tree", "--depth", "2"); err != nil {
		return err
	}
	if err := r.measure("fetch", "content", cloneSparseDir, nil, "fetch", "weights/model.bin"); err != nil {
		return err
	}
	if err := r.measure("fetch", "history", cloneSparseDir, nil, "fetch", "--ref", "main", "--depth", "5"); err != nil {
		return err
	}
	if err := r.measure("fetch", "history-metadata-only", cloneSparseDir, nil, "fetch", "--ref", "main", "--depth", "0", "--metadata-only"); err != nil {
		return err
	}
	if err := r.measure("log", "clone-old", cloneSparseDir, nil, "log", "-n", "5", oldHash); err != nil {
		return err
	}

	// Incremental pull: source pushes one file change, sparse clone pulls.
	if err := writeFile(filepath.Join(repoDir, small), []byte("pull update\n")); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "commit", "pull update"); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, nil, "push"); err != nil {
		return err
	}
	if err := r.measure("pull", "incremental", cloneSparseDir, nil, "pull"); err != nil {
		return err
	}
	if err := r.measure("diff", "clone-worktree", cloneSparseDir, nil, "diff", "--stat"); err != nil {
		return err
	}
	// Working tree differs from remote/main after the pull? remote/main == HEAD
	// here; diff against the older tag exercises remote-left manifest loads.
	if err := r.measure("diff", "remote", cloneSparseDir, nil, "diff", "remote/main"); err != nil {
		return err
	}

	// ---- maintenance -------------------------------------------------------
	if err := r.measure("backfill", "local", repoDir, nil, "backfill"); err != nil {
		return err
	}
	if err := r.measure("check", "local", repoDir, nil, "check"); err != nil {
		return err
	}
	if err := r.measure("compact", "remote", repoDir, nil, "compact", "--remote", "--all", "--json"); err != nil {
		return err
	}
	if err := r.measure("check", "remote", repoDir, nil, "check", "--remote"); err != nil {
		return err
	}
	if err := r.measure("clean", "remote-dry-run", repoDir, nil, "clean", "--remote", "--dry-run"); err != nil {
		return err
	}

	// ---- encrypted variants ------------------------------------------------
	if err := runEncrypted(r, work); err != nil {
		return err
	}

	// ---- report ------------------------------------------------------------
	rep := report{Rows: r.rows}
	rep.Config.Files = cfg.Files
	rep.Config.LargeMB = cfg.LargeMB
	rep.Config.HistoryCommits = cfg.HistoryCommits
	fmt.Printf("PERF_CLI_SUMMARY|rows=%d|files=%d|large_mb=%d|history_commits=%d\n",
		len(r.rows), cfg.Files, cfg.LargeMB, cfg.HistoryCommits)
	if cfg.JSONOut != "" {
		payload, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(cfg.JSONOut, payload, 0o644); err != nil {
			return err
		}
	}
	if cfg.Baseline != "" {
		if err := compareBaseline(cfg.Baseline, r.rows); err != nil {
			return err
		}
	}
	return nil
}

func runEncrypted(r *runner, work string) error {
	keyFile := filepath.Join(work, "age-key.txt")
	pub, err := furlcrypto.GenerateAgeKeyFile(keyFile)
	if err != nil {
		return err
	}
	env := []string{"FURL_KEY_FILE=" + keyFile, "SOPS_AGE_KEY_FILE="}
	remoteDir := filepath.Join(work, "enc-remote")
	remoteURI := "file://" + remoteDir
	repoDir := filepath.Join(work, "enc-repo")
	if _, err := r.runOK(work, env, "init", remoteURI, repoDir, "--encrypt", "--recipient", pub); err != nil {
		return err
	}
	files := r.cfg.Files / 4
	if files < 10 {
		files = 10
	}
	for i := 0; i < files; i++ {
		rel := fmt.Sprintf("src/e%02d/f%04d.txt", i%5, i)
		if err := writeFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(fmt.Sprintf("encrypted file %d\n", i))); err != nil {
			return err
		}
	}
	if err := writeFile(filepath.Join(repoDir, "weights", "model.bin"), deterministicBytes(r.cfg.LargeMB<<20)); err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, env, "commit", "enc base"); err != nil {
		return err
	}
	baseOut, err := r.runOK(repoDir, env, "log", "main", "-n", "1", "--json")
	if err != nil {
		return err
	}
	oldHash, err := parseOldHash(baseOut)
	if err != nil {
		return err
	}
	if _, err := r.runOK(repoDir, env, "tag", "create", "old"); err != nil {
		return err
	}
	if err := r.measure("encrypted", "push-base", repoDir, env, "push"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(repoDir, "src/e00/f0000.txt"), []byte("encrypted modify\n")); err != nil {
		return err
	}
	if err := r.measure("encrypted", "commit-modify", repoDir, env, "commit", "enc modify"); err != nil {
		return err
	}
	if err := r.measure("encrypted", "push-incremental", repoDir, env, "push"); err != nil {
		return err
	}
	if err := r.measure("encrypted", "status-warm", repoDir, env, "status"); err != nil {
		return err
	}
	cloneDir := filepath.Join(work, "enc-clone")
	if err := r.measure("encrypted", "clone-sparse", work, env, "clone", remoteURI, cloneDir, "--only", "src/**"); err != nil {
		return err
	}
	if err := r.measure("encrypted", "cat-head", cloneDir, env, "cat", "src/e00/f0000.txt"); err != nil {
		return err
	}
	if err := r.measure("encrypted", "log-old", cloneDir, env, "log", "-n", "5", oldHash); err != nil {
		return err
	}
	return nil
}

func compareBaseline(path string, rows []row) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var base report
	if err := json.Unmarshal(data, &base); err != nil {
		return err
	}
	byKey := map[string]row{}
	for _, r := range base.Rows {
		byKey[r.Scenario+"|"+r.Op] = r
	}
	for _, r := range rows {
		b, ok := byKey[r.Scenario+"|"+r.Op]
		if !ok {
			continue
		}
		pct := 0.0
		if b.WallMS > 0.05 {
			pct = (r.WallMS - b.WallMS) / b.WallMS * 100
		}
		fmt.Printf("PERF_CLI_DELTA|%s|%s|base_ms=%.1f|new_ms=%.1f|delta_pct=%+.1f|base_rss=%.1f|new_rss=%.1f\n",
			r.Scenario, r.Op, b.WallMS, r.WallMS, pct, b.PeakRSSMiB, r.PeakRSSMiB)
	}
	return nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "cmd", "furl")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not locate furl repository root")
		}
		dir = parent
	}
}

func buildFurl(ctx context.Context, repoRoot, out string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "./cmd/furl")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build ./cmd/furl: %v: %s", err, strings.TrimSpace(string(outBytes)))
	}
	return nil
}
