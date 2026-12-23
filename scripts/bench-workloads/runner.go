package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/repo"
)

type variantSpec struct {
	name          string
	tool          string // "furl", "git", "blob", "furl-fetch"
	furlArgs      []string
	furlFetchPath string
	gitKind       string // "depth1", "full", "sparse"
	gitDirs       []string
	optional      bool
}

func findRepoRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := wd
	for i := 0; i < 12; i++ {
		gomod := filepath.Join(dir, "go.mod")
		if b, err := os.ReadFile(gomod); err == nil && strings.Contains(string(b), "module github.com/lobsterco/furl") {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("could not find furl module root above %s", wd)
}

func buildFurl(ctx context.Context, repoRoot, out string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "./cmd/furl")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go build ./cmd/furl: %w\n%s", err, buf.String())
	}
	return nil
}

func runScenario(ctx context.Context, cfg config, repoRoot, furlBin, name string) (scenarioResult, error) {
	scDir := filepath.Join(cfg.WorkDir, name)
	if err := os.RemoveAll(scDir); err != nil {
		return scenarioResult{}, err
	}
	if err := os.MkdirAll(scDir, 0o755); err != nil {
		return scenarioResult{}, err
	}
	srcDir := filepath.Join(scDir, "src")
	if cfg.MaxTotalMB > 0 {
		if est := estimateFixtureBytes(cfg, name); est > int64(cfg.MaxTotalMB)<<20 {
			return scenarioResult{}, fmt.Errorf("fixture estimate %d MiB exceeds -max-total-mb %d (pass -max-total-mb 0 to override)", est>>20, cfg.MaxTotalMB)
		}
	}
	info, err := buildFixture(cfg, name, srcDir)
	if err != nil {
		return scenarioResult{}, fmt.Errorf("build fixture: %w", err)
	}
	if info.encrypt {
		keyPath := filepath.Join(scDir, "bench.age.txt")
		pub, kerr := furlcrypto.GenerateAgeKeyFile(keyPath)
		if kerr != nil {
			return scenarioResult{}, fmt.Errorf("encrypted fixture key: %w", kerr)
		}
		info.encryptRecipient = pub
		oldKey, hadKey := os.LookupEnv("FURL_KEY_FILE")
		if err := os.Setenv("FURL_KEY_FILE", keyPath); err != nil {
			return scenarioResult{}, err
		}
		defer func() {
			if hadKey {
				_ = os.Setenv("FURL_KEY_FILE", oldKey)
			} else {
				_ = os.Unsetenv("FURL_KEY_FILE")
			}
		}()
	}
	fixtureFiles, fixtureBytes := statsDir(srcDir, true)
	res := scenarioResult{
		Name:         name,
		FixtureMiB:   bytesToMiB(fixtureBytes),
		FixtureFiles: fixtureFiles,
		Tags:         info.tags,
	}
	remoteURI := cfg.Remote
	if remoteURI != "" {
		remoteURI = strings.ReplaceAll(remoteURI, "{scenario}", name)
	} else {
		remoteURI = "file://" + filepath.ToSlash(filepath.Join(scDir, "furl-remote"))
	}
	res.Remote = remoteURI
	if strings.HasPrefix(remoteURI, "file://") {
		if err := os.MkdirAll(strings.TrimPrefix(remoteURI, "file://"), 0o755); err != nil {
			return scenarioResult{}, err
		}
	}

	bareGit := filepath.Join(scDir, "git-remote.git")
	if !cfg.SkipGit && !info.skipGit {
		dur, err := setupGit(ctx, cfg, srcDir, bareGit, info)
		if err != nil {
			return scenarioResult{}, fmt.Errorf("setup git: %w", err)
		}
		res.SetupGit = fmt.Sprintf("%.2fs", dur.Seconds())
	}
	if !cfg.SkipFurl {
		commitDur, pushDur, err := setupFurl(ctx, cfg, srcDir, remoteURI, info)
		if err != nil {
			return scenarioResult{}, fmt.Errorf("setup furl: %w", err)
		}
		res.SetupFurl = fmt.Sprintf("commit=%.2fs push=%.2fs", commitDur.Seconds(), pushDur.Seconds())
	}

	variants := variantsFor(cfg, name, info)
	for _, v := range variants {
		fmt.Printf("  %s ...\n", v.name)
		dest := filepath.Join(scDir, "out", v.name)
		_ = os.RemoveAll(dest)
		r := runVariant(ctx, cfg, furlBin, srcDir, remoteURI, bareGit, info, dest, name, v)
		res.Rows = append(res.Rows, r)
		fmt.Printf("    %s: %s %.3fs (%.2f MiB/s, %.1f MiB, %d files)\n",
			v.name, r.Status, r.Seconds, r.MiBPerSec, r.OutMiB, r.OutFiles)
	}
	if cfg.Ops {
		if opsRows := runOpsSuite(ctx, cfg, furlBin, scDir, remoteURI, name, res.Rows); len(opsRows) > 0 {
			res.Rows = append(res.Rows, opsRows...)
		}
	}
	if cfg.CleanupRemote && cfg.Remote != "" {
		n, err := cleanupRemote(ctx, srcDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  cleanup %s: %v\n", remoteURI, err)
		} else {
			fmt.Printf("  cleaned remote: %d objects\n", n)
		}
	}
	return res, nil
}

func variantsFor(cfg config, scenario string, info fixtureInfo) []variantSpec {
	var out []variantSpec
	if !cfg.SkipFurl {
		switch {
		case len(info.views) > 0:
			out = append(out, variantSpec{name: "furl-default", tool: "furl"})
			out = append(out, variantSpec{name: "furl-full", tool: "furl", furlArgs: []string{"--all-paths"}})
			for _, vm := range info.views {
				if vm.furlVariant && vm.name != "default" {
					out = append(out, variantSpec{name: "furl-view-" + vm.name, tool: "furl", furlArgs: []string{"--view", vm.name}})
				}
			}
		case scenario == "large-fetch":
			out = append(out, variantSpec{name: "furl-default", tool: "furl"})
			out = append(out, variantSpec{name: "furl-fetch", tool: "furl-fetch", furlFetchPath: "weights/model.bin"})
		default:
			out = append(out, variantSpec{name: "furl", tool: "furl"})
		}
	}
	if !cfg.SkipGit && !info.skipGit {
		out = append(out, variantSpec{name: "git-depth1", tool: "git", gitKind: "depth1"})
		if cfg.GitFull {
			out = append(out, variantSpec{name: "git-full", tool: "git", gitKind: "full"})
		}
		if len(info.views) > 0 && cfg.GitSparse {
			for _, vm := range info.views {
				if vm.gitSparse {
					out = append(out, variantSpec{
						name: "git-sparse-" + vm.name, tool: "git", gitKind: "sparse", gitDirs: vm.dirs, optional: true,
					})
				}
			}
		}
	}
	if info.directBlobRel != "" && cfg.DirectBlob && !cfg.SkipFurl {
		out = append(out, variantSpec{name: "direct-blob", tool: "blob"})
	}
	return out
}

func setupGit(ctx context.Context, cfg config, srcDir, barePath string, info fixtureInfo) (time.Duration, error) {
	start := time.Now()
	step := func(args ...string) error {
		if _, err := runCombined(ctx, srcDir, gitEnv(), cfg.GitBin, args...); err != nil {
			return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return nil
	}
	if err := step("init", "-q", "-b", "main", srcDir); err != nil {
		return 0, err
	}
	for _, kv := range [][2]string{{"user.name", "Furl Bench"}, {"user.email", "bench@furl.invalid"}, {"core.autocrlf", "false"}, {"core.fsmonitor", "false"}} {
		if err := step("-C", srcDir, "config", kv[0], kv[1]); err != nil {
			return 0, err
		}
	}
	if err := step("-C", srcDir, "add", "-A"); err != nil {
		return 0, err
	}
	if err := step("-C", srcDir, "commit", "-q", "-m", "bench fixture"); err != nil {
		return 0, err
	}
	for i := 0; i < info.historyCommits; i++ {
		if err := applyHistoryEdit(srcDir, "git", i, cfg.FragFiles); err != nil {
			return 0, err
		}
		if err := step("-C", srcDir, "commit", "-q", "-am", fmt.Sprintf("fragment %d", i)); err != nil {
			return 0, err
		}
	}
	for i := 1; i <= info.tags; i++ {
		if err := step("-C", srcDir, "tag", fmt.Sprintf("v%04d", i)); err != nil {
			return 0, err
		}
	}
	if err := os.RemoveAll(barePath); err != nil {
		return 0, err
	}
	// Push into a fresh bare repo instead of `git clone --bare`: this forces a
	// packed upload (closer to a real Git remote) and avoids local hardlink
	// copy quirks on large loose-object sets.
	if err := step("init", "-q", "--bare", "-b", "main", barePath); err != nil {
		return 0, err
	}
	for _, args := range [][]string{
		{"-C", srcDir, "push", "-q", barePath, "--all"},
		{"-C", srcDir, "push", "-q", barePath, "--tags"},
		{"-C", barePath, "symbolic-ref", "HEAD", "refs/heads/main"},
		{"-C", barePath, "config", "uploadpack.allowFilter", "true"},
		{"-C", barePath, "pack-refs", "--all"},
	} {
		if err := step(args...); err != nil {
			return 0, err
		}
	}
	// Move the Git metadata out of the source tree rather than recursively
	// deleting it; Git may still have background maintenance touching it.
	metaDir := filepath.Join(filepath.Dir(srcDir), "git-src-metadata")
	_ = os.RemoveAll(metaDir)
	if err := os.Rename(filepath.Join(srcDir, ".git"), metaDir); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func setupFurl(ctx context.Context, cfg config, srcDir, remoteURI string, info fixtureInfo) (time.Duration, time.Duration, error) {
	var (
		r   *repo.Repo
		err error
	)
	if info.encrypt {
		r, err = repo.InitWithOptions(srcDir, repo.InitOptions{
			RemoteURI:  remoteURI,
			Endpoint:   cfg.Endpoint,
			PathStyle:  cfg.PathStyle,
			Encrypt:    true,
			Recipients: []string{info.encryptRecipient},
		})
	} else {
		r, err = repo.Init(srcDir, remoteURI, cfg.Endpoint, cfg.PathStyle)
	}
	if err != nil {
		return 0, 0, err
	}
	defer r.Close()
	start := time.Now()
	if _, err := r.Commit(ctx, "bench fixture", nil, false); err != nil {
		return 0, 0, err
	}
	for i := 0; i < info.historyCommits; i++ {
		if err := applyHistoryEdit(srcDir, "furl", i, cfg.FragFiles); err != nil {
			return 0, 0, err
		}
		if _, err := r.Commit(ctx, fmt.Sprintf("fragment %d", i), nil, false); err != nil {
			return 0, 0, err
		}
	}
	commitDur := time.Since(start)
	for i := 1; i <= info.tags; i++ {
		if _, err := r.CreateTag(ctx, fmt.Sprintf("v%04d", i), "HEAD", false); err != nil {
			return 0, 0, err
		}
	}
	start = time.Now()
	if err := r.Push(ctx); err != nil {
		return 0, 0, err
	}
	pushDur := time.Since(start)
	return commitDur, pushDur, nil
}

func runVariant(ctx context.Context, cfg config, furlBin, srcDir, remoteURI, bareGit string, info fixtureInfo, dest string, scenario string, v variantSpec) row {
	r := row{Scenario: scenario, Variant: v.name, Tool: v.tool}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		r.Status = "error: " + err.Error()
		return r
	}
	switch v.tool {
	case "furl":
		args := []string{"clone"}
		if cfg.Endpoint != "" {
			args = append(args, "--endpoint", cfg.Endpoint)
		}
		if cfg.PathStyle {
			args = append(args, "--path-style")
		}
		args = append(args, v.furlArgs...)
		args = append(args, remoteURI, dest)
		dur, out, rss, err := runSingle(ctx, cfg.Timeout, "", furlEnv(), furlBin, args...)
		r.Seconds = dur.Seconds()
		r.MaxRSSMiB = rss
		if err != nil {
			r.Status = errStatus(err, out)
			return r
		}
		r.Status = "ok"
		if info.tags > 0 {
			r.Tags = countLocalTags(dest)
			if int(r.Tags) != info.tags {
				r.Note = fmt.Sprintf("tag count %d != expected %d", r.Tags, info.tags)
			}
		}
		fillDestStats(&r, dest)
		return r
	case "git":
		cmds := gitCommands(cfg, v, bareGit, dest)
		dur, out, rss, err := runCommands(ctx, cfg.Timeout, "", gitEnv(), cfg.GitBin, cmds...)
		r.Seconds = dur.Seconds()
		r.MaxRSSMiB = rss
		if err != nil {
			if v.optional {
				r.Status = "skipped: " + shortOutput(out, err)
			} else {
				r.Status = errStatus(err, out)
			}
			return r
		}
		r.Status = "ok"
		if info.tags > 0 {
			r.Tags = countGitTags(ctx, cfg.GitBin, dest)
			if int(r.Tags) != info.tags {
				r.Note = fmt.Sprintf("tag count %d != expected %d", r.Tags, info.tags)
			}
		}
		fillDestStats(&r, dest)
		return r
	case "furl-fetch":
		args := []string{"clone"}
		if cfg.Endpoint != "" {
			args = append(args, "--endpoint", cfg.Endpoint)
		}
		if cfg.PathStyle {
			args = append(args, "--path-style")
		}
		args = append(args, remoteURI, dest)
		if _, out, _, err := runSingle(ctx, cfg.Timeout, "", furlEnv(), furlBin, args...); err != nil {
			r.Status = "error: clone setup failed: " + shortOutput(out, err)
			return r
		}
		fetchArgs := []string{"fetch", v.furlFetchPath}
		dur, out, rss, err := runSingle(ctx, cfg.Timeout, dest, furlEnv(), furlBin, fetchArgs...)
		r.Seconds = dur.Seconds()
		r.MaxRSSMiB = rss
		if err != nil {
			r.Status = errStatus(err, out)
			return r
		}
		r.Status = "ok"
		r.Note = "timed fetch only; clone excluded"
		fillDestStats(&r, dest)
		return r
	case "blob":
		return runDirectBlob(ctx, cfg, srcDir, info, dest, r)
	default:
		r.Status = "error: unknown tool " + v.tool
		return r
	}
}

func gitCommands(cfg config, v variantSpec, bareGit, dest string) [][]string {
	uri := "file://" + filepath.ToSlash(bareGit)
	switch v.gitKind {
	case "depth1":
		return [][]string{{"clone", "--depth=1", "--single-branch", "--tags", uri, dest}}
	case "full":
		return [][]string{{"clone", uri, dest}}
	case "sparse":
		clone := []string{"clone", "--depth=1", "--single-branch", "--filter=blob:none", "--sparse", uri, dest}
		set := append([]string{"-C", dest, "sparse-checkout", "set"}, v.gitDirs...)
		return [][]string{clone, set}
	}
	return nil
}

func runDirectBlob(ctx context.Context, cfg config, srcDir string, info fixtureInfo, dest string, r row) row {
	r.Tool = "blob"
	if err := os.MkdirAll(dest, 0o755); err != nil {
		r.Status = "error: " + err.Error()
		return r
	}
	rd, err := repo.Open(srcDir)
	if err != nil {
		r.Status = "error: " + err.Error()
		return r
	}
	defer rd.Close()
	srcPath := filepath.Join(srcDir, info.directBlobRel)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", r.Scenario, cfg.Seed, time.Now().UnixNano())))
	key := fmt.Sprintf("packs/%064x.pack", sum)
	in, err := os.Open(srcPath)
	if err != nil {
		r.Status = "error: " + err.Error()
		return r
	}
	if _, err := rd.Remote.PutIfAbsent(ctx, key, in); err != nil {
		_ = in.Close()
		r.Status = "error: put direct blob: " + err.Error()
		return r
	}
	_ = in.Close()
	defer func() { _ = rd.Remote.Delete(ctx, key) }()

	outPath := filepath.Join(dest, filepath.Base(srcPath))
	out, err := os.Create(outPath)
	if err != nil {
		r.Status = "error: " + err.Error()
		return r
	}
	start := time.Now()
	rc, _, err := rd.Remote.Get(ctx, key)
	if err != nil {
		_ = out.Close()
		r.Status = "error: " + err.Error()
		return r
	}
	_, copyErr := io.CopyBuffer(out, rc, make([]byte, 1<<20))
	_ = rc.Close()
	closeErr := out.Close()
	dur := time.Since(start)
	if copyErr != nil {
		r.Status = "error: " + copyErr.Error()
		return r
	}
	if closeErr != nil {
		r.Status = "error: " + closeErr.Error()
		return r
	}
	r.Seconds = dur.Seconds()
	r.Status = "ok"
	fillDestStats(&r, dest)
	return r
}

func fillDestStats(r *row, dest string) {
	files, bytes := statsDir(dest, true)
	r.OutFiles = files
	r.OutMiB = bytesToMiB(bytes)
	if r.Seconds > 0 {
		r.MiBPerSec = r.OutMiB / r.Seconds
	}
}

func countLocalTags(dest string) int64 {
	root := filepath.Join(dest, ".furl", "local-store", "refs", "tags")
	var n int64
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d != nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func countGitTags(ctx context.Context, gitBin, dest string) int64 {
	out, err := runCombined(ctx, "", gitEnv(), gitBin, "-C", dest, "tag")
	if err != nil {
		return 0
	}
	var n int64
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// statsDir counts regular files and bytes under root. With skipMetadata true it
// ignores .git directories and top-level .furl runtime state.
func statsDir(root string, skipMetadata bool) (int64, int64) {
	var files, bytes int64
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if d.IsDir() {
			if skipMetadata && d.Name() == ".git" {
				return fs.SkipDir
			}
			if skipMetadata && d.Name() == ".furl" && filepath.Dir(path) == root {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if fi, ierr := d.Info(); ierr == nil {
				files++
				bytes += fi.Size()
			}
		}
		return nil
	})
	return files, bytes
}

func bytesToMiB(n int64) float64 { return float64(n) / (1 << 20) }

func runSingle(ctx context.Context, timeout time.Duration, dir string, env []string, bin string, args ...string) (time.Duration, string, float64, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	start := time.Now()
	err := cmd.Run()
	dur := time.Since(start)
	rss := 0.0
	if cmd.ProcessState != nil {
		rss = maxRSSMiB(cmd.ProcessState)
	}
	return dur, buf.String(), rss, err
}

func runCommands(ctx context.Context, timeout time.Duration, dir string, env []string, bin string, cmds ...[]string) (time.Duration, string, float64, error) {
	total := time.Duration(0)
	maxRSS := 0.0
	var lastOut string
	for _, args := range cmds {
		dur, out, rss, err := runSingle(ctx, timeout, dir, env, bin, args...)
		total += dur
		if rss > maxRSS {
			maxRSS = rss
		}
		lastOut = out
		if err != nil {
			return total, out, maxRSS, err
		}
	}
	return total, lastOut, maxRSS, nil
}

func runCombined(ctx context.Context, dir string, env []string, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return buf.String(), fmt.Errorf("%w (output: %s)", err, shortOutput(buf.String(), nil))
	}
	return buf.String(), nil
}

func furlEnv() []string { return []string{"FURL_NO_PROGRESS=1"} }
func gitEnv() []string {
	return []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
}

func errStatus(err error, out string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "error: command timed out"
	}
	return "error: " + shortOutput(out, err)
}

func shortOutput(out string, err error) string {
	msg := strings.TrimSpace(out)
	if msg == "" && err != nil {
		msg = err.Error()
	}
	if err != nil && !strings.Contains(msg, err.Error()) {
		msg = err.Error() + ": " + msg
	}
	msg = strings.ReplaceAll(msg, "\n", " | ")
	if len(msg) > 220 {
		msg = msg[:220] + "..."
	}
	return msg
}

func maxRSSMiB(ps *os.ProcessState) float64 {
	if ps == nil {
		return 0
	}
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0
	}
	v := float64(ru.Maxrss)
	if runtime.GOOS == "darwin" {
		return v / (1 << 20)
	}
	return v / (1 << 10)
}

func estimateFixtureBytes(cfg config, scenario string) int64 {
	mb := int64(1) << 20
	switch scenario {
	case "small-files":
		return int64(cfg.SmallFiles) * 1000
	case "big-single":
		return int64(cfg.BigSingleMB) * mb
	case "big-multi":
		return int64(cfg.BigMultiN) * int64(cfg.BigMultiMB) * mb
	case "mixed":
		return int64(cfg.MixedSmall)*1000 + int64(cfg.MixedMedN)*int64(cfg.MixedMedMB)*mb + int64(cfg.MixedLargeMB)*mb
	case "tags":
		return int64(cfg.TagBaseFiles)*1000 + int64(cfg.TagBaseMB)*mb
	case "views":
		return int64(cfg.ViewSmall)*1000 + int64(cfg.ViewMedN)*int64(cfg.ViewMedMB)*mb + int64(cfg.ViewBigN)*int64(cfg.ViewBigMB)*mb
	case "fragmented":
		return int64(cfg.FragFiles) * 1000
	case "duplicates":
		return int64(cfg.DupGroups) * int64(cfg.DupCopies) * int64(cfg.DupMB) * mb
	case "large-fetch":
		return int64(cfg.FetchSmallFiles)*1000 + int64(cfg.FetchBigMB)*mb
	case "million-files":
		return int64(cfg.MillionFiles) * 1000
	case "many-tags":
		return int64(cfg.ManyTagsBaseFiles)*1000 + int64(cfg.ManyTagsBaseMB)*mb
	case "view-huge":
		return int64(cfg.ViewHugeFiles)*1000 + int64(cfg.ViewHugeBigMB)*mb
	case "encrypted":
		return int64(cfg.EncryptSmallFiles)*1000 + int64(cfg.EncryptBigMB)*mb
	case "duplicate-overflow":
		return int64(cfg.OverflowGroups) * int64(cfg.OverflowCopies) * int64(cfg.OverflowMB) * mb
	}
	return 0
}

func cleanupRemote(ctx context.Context, srcDir string) (int, error) {
	r, err := repo.Open(srcDir)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	if r.Remote == nil {
		return 0, nil
	}
	infos, err := r.Remote.List(ctx, "")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, info := range infos {
		if err := r.Remote.Delete(ctx, info.Key); err != nil {
			return n, fmt.Errorf("delete %s: %w", info.Key, err)
		}
		n++
	}
	return n, nil
}

func opsAllowed(scenario string) bool {
	switch scenario {
	case "views", "view-huge", "large-fetch", "encrypted":
		return false
	}
	return true
}

func findFirstEditableFile(root string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == ".furl" {
				return fs.SkipDir
			}
			return nil
		}
		if found != "" || !d.Type().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr == nil {
			found = rel
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("no editable file under %s", root)
	}
	return found, nil
}

func appendToFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString("\nbench edit\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func runOpsSuite(ctx context.Context, cfg config, furlBin, scDir, remoteURI, scenario string, existingRows []row) []row {
	if !opsAllowed(scenario) {
		return nil
	}
	bysVariant := map[string]row{}
	for _, r := range existingRows {
		bysVariant[r.Variant] = r
	}
	var out []row
	appendRow := func(r row) { out = append(out, r) }
	runStatus := func(tool, variant, dest string, statusArgs []string, bin string, env []string, setup func()) {
		r := row{Scenario: scenario, Variant: variant, Tool: tool}
		if setup != nil {
			setup()
		}
		dur, msg, rss, err := runSingle(ctx, cfg.Timeout, dest, env, bin, statusArgs...)
		r.Seconds = dur.Seconds()
		r.MaxRSSMiB = rss
		if err != nil {
			r.Status = errStatus(err, msg)
		} else {
			r.Status = "ok"
		}
		fillDestStats(&r, dest)
		appendRow(r)
	}
	runMutate := func(tool, variant, dest string, cmds ...[]string) {
		r := row{Scenario: scenario, Variant: variant, Tool: tool}
		rel, err := findFirstEditableFile(dest)
		if err != nil {
			r.Status = "error: " + err.Error()
			appendRow(r)
			return
		}
		if err := appendToFile(filepath.Join(dest, rel)); err != nil {
			r.Status = "error: " + err.Error()
			appendRow(r)
			return
		}
		var allOut string
		var allErr error
		total := time.Duration(0)
		maxRSS := 0.0
		for _, args := range cmds {
			sub := make([]string, len(args))
			copy(sub, args)
			if tool == "git" {
				// no substitutions needed
			}
			dur, msg, rss, err := runSingle(ctx, cfg.Timeout, dest, cmdsEnv(tool), binFor(tool, furlBin, cfg.GitBin), sub...)
			total += dur
			if rss > maxRSS {
				maxRSS = rss
			}
			allOut = msg
			if err != nil {
				allErr = err
				break
			}
		}
		r.Seconds = total.Seconds()
		r.MaxRSSMiB = maxRSS
		if allErr != nil {
			r.Status = errStatus(allErr, allOut)
		} else {
			r.Status = "ok"
		}
		fillDestStats(&r, dest)
		appendRow(r)
	}
	runPush := func(tool, variant, dest string, args []string, bin string, env []string) {
		r := row{Scenario: scenario, Variant: variant, Tool: tool}
		dur, msg, rss, err := runSingle(ctx, cfg.Timeout, dest, env, bin, args...)
		r.Seconds = dur.Seconds()
		r.MaxRSSMiB = rss
		if err != nil {
			r.Status = errStatus(err, msg)
		} else {
			r.Status = "ok"
		}
		fillDestStats(&r, dest)
		appendRow(r)
	}
	if !cfg.SkipFurl {
		if fr, ok := bysVariant["furl"]; ok && fr.Status == "ok" {
			dest := filepath.Join(scDir, "out", "furl")
			runStatus("furl", "furl-status", dest, []string{"status"}, furlBin, furlEnv(), nil)
			if cfg.OpsCold {
				runStatus("furl", "furl-status-cold", dest, []string{"status"}, furlBin, furlEnv(), func() {
					if db, derr := workspace.OpenState(dest); derr == nil {
						_, _ = db.SQL().Exec(`DELETE FROM stat_cache`)
						_ = db.Close()
					}
				})
			}
			runMutate("furl", "furl-commit", dest, []string{"commit", "bench edit"})
			runPush("furl", "furl-push", dest, []string{"push"}, furlBin, furlEnv())
		}
	}
	if !cfg.SkipGit {
		if gr, ok := bysVariant["git-depth1"]; ok && gr.Status == "ok" {
			dest := filepath.Join(scDir, "out", "git-depth1")
			runStatus("git", "git-status", dest, []string{"status", "--porcelain"}, cfg.GitBin, gitEnv(), nil)
			runMutate("git", "git-commit", dest, []string{"commit", "-aqm", "bench edit"})
			runPush("git", "git-push", dest, []string{"push", "-q"}, cfg.GitBin, gitEnv())
		}
	}
	return out
}

func cmdsEnv(tool string) []string {
	if tool == "git" {
		return gitEnv()
	}
	return furlEnv()
}

func binFor(tool, furlBin, gitBin string) string {
	if tool == "git" {
		return gitBin
	}
	return furlBin
}
