package manifest

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lobsterco/furl/internal/glob"
)

// alwaysIgnored reports paths that are never tracked regardless of view or
// ignore file content. Tracked repository configuration is the exception.
func alwaysIgnored(p string) bool {
	if p == ".git" || strings.HasPrefix(p, ".git/") {
		return true
	}
	if p == ".furl" || strings.HasPrefix(p, ".furl/") {
		rel := strings.TrimPrefix(p, ".furl/")
		if rel == "diff.toml" || rel == "allowed_signers" || rel == "views" || strings.HasPrefix(rel, "views/") {
			return false
		}
		return true
	}
	return false
}

type fastMatchKind uint8

const (
	fastNone fastMatchKind = iota
	fastUnanchoredExact
	fastUnanchoredSuffix
	fastUnanchoredPrefix
	fastAnchoredLiteral
)

type ignoreRule struct {
	baseDir      string // checkout-relative directory where rule lives ("" for root/global)
	parentPrefix string // non-empty for rules loaded from enclosing parent git dirs above checkout
	negate       bool
	dirOnly      bool
	anchored     bool
	pattern      string
	fastKind     fastMatchKind
	fastLit      string
	matchExact   *regexp.Regexp // fallback matcher for complex globs
	matchSubtree *regexp.Regexp // matches descendants under a matched directory
	dirAncestors []*regexp.Regexp
}

// IgnoreScope is an immutable, concurrency-safe snapshot of active ignore
// rules for one directory during a parallel working-tree walk.
type IgnoreScope struct {
	respectGitignore bool
	treeRules        []ignoreRule
	localRules       []ignoreRule
}

// RootScope returns the immutable root scope for lock-free parallel walks.
func (ig *Ignore) RootScope() *IgnoreScope {
	tree := make([]ignoreRule, 0, len(ig.globalRules)+len(ig.dirRules[""]))
	tree = append(tree, ig.globalRules...)
	tree = append(tree, ig.dirRules[""]...)
	return &IgnoreScope{
		respectGitignore: ig.respectGitignore,
		treeRules:        tree,
		localRules:       ig.localRules,
	}
}

// Descend returns a child IgnoreScope for relDir, only reading .gitignore or
// .furlignore when the caller's ReadDir listing confirmed they exist. When
// neither file is present, it returns s unchanged with zero allocations.
func (s *IgnoreScope) Descend(relDir, absDir string, hasGitignore, hasFurlignore bool) (*IgnoreScope, error) {
	if (!s.respectGitignore || !hasGitignore) && !hasFurlignore {
		return s, nil
	}
	var added []ignoreRule
	if s.respectGitignore && hasGitignore {
		rules, err := readIgnoreFile(filepath.Join(absDir, ".gitignore"), relDir, "")
		if err != nil {
			return nil, err
		}
		added = append(added, rules...)
	}
	if hasFurlignore {
		rules, err := readIgnoreFile(filepath.Join(absDir, ".furlignore"), relDir, "")
		if err != nil {
			return nil, err
		}
		added = append(added, rules...)
	}
	if len(added) == 0 {
		return s, nil
	}
	next := make([]ignoreRule, len(s.treeRules)+len(added))
	copy(next, s.treeRules)
	copy(next[len(s.treeRules):], added)
	return &IgnoreScope{
		respectGitignore: s.respectGitignore,
		treeRules:        next,
		localRules:       s.localRules,
	}, nil
}

// MatchFile reports whether a file at relPath is ignored in this scope.
func (s *IgnoreScope) MatchFile(relPath string) bool {
	if alwaysIgnored(relPath) {
		return true
	}
	ignored, _ := evalRulePair(s.treeRules, s.localRules, relPath, false)
	return ignored
}

// MayPrune reports whether directory dirPath can be skipped without walking.
func (s *IgnoreScope) MayPrune(dirPath string) bool {
	if dirPath == ".furl" {
		return false
	}
	if alwaysIgnored(dirPath) {
		return true
	}
	ignored, lastIdx := evalRulePair(s.treeRules, s.localRules, dirPath, true)
	if !ignored {
		return false
	}
	nTree := len(s.treeRules)
	total := nTree + len(s.localRules)
	for i := lastIdx + 1; i < total; i++ {
		var r ignoreRule
		if i < nTree {
			r = s.treeRules[i]
		} else {
			r = s.localRules[i-nTree]
		}
		if r.negate && r.couldNegateInsideDir(dirPath) {
			return false
		}
	}
	return true
}

func evalRulePair(treeRules, localRules []ignoreRule, p string, isDir bool) (bool, int) {
	ignored := false
	lastIdx := -1
	for i := range treeRules {
		if treeRules[i].matches(p, isDir) {
			ignored = !treeRules[i].negate
			lastIdx = i
		}
	}
	off := len(treeRules)
	for i := range localRules {
		if localRules[i].matches(p, isDir) {
			ignored = !localRules[i].negate
			lastIdx = off + i
		}
	}
	return ignored, lastIdx
}

// IgnoreOptions configures hierarchical ignore loading for a checkout.
type IgnoreOptions struct {
	CheckoutDir      string
	RepoRoot         string
	RespectGitignore bool
	GlobalIgnoreFile string // ~/.config/furl/ignore
	GitExcludesFile  string // core.excludesFile / ~/.config/git/ignore
	GitRoot          string // enclosing .git repo root (if any)
	GitCommonDir     string // enclosing .git common dir (for info/exclude)
}

// Ignore is a compiled, hierarchy-aware ignore rule engine.
//
// Evaluation order:
//  1. Global ignores (~/.config/furl/ignore, Git core.excludesFile)
//  2. Enclosing parent .gitignore files (from Git root down to checkout parent)
//  3. Per-directory .gitignore then .furlignore (root -> leaf; .furlignore
//     can negate .gitignore entries in the same or ancestor directories)
//  4. Local untracked overrides (.git/info/exclude, <repoRoot>/.furl/ignore)
type Ignore struct {
	respectGitignore bool
	checkoutDir      string
	globalRules      []ignoreRule
	dirRules         map[string][]ignoreRule // relDir -> rules from .gitignore + .furlignore
	loadedDirs       map[string]bool
	localRules       []ignoreRule
}

// ParseIgnore compiles root-level ignore-file text.
func ParseIgnore(text string) (*Ignore, error) {
	rules, err := parseIgnoreRules(text, "", "")
	if err != nil {
		return nil, err
	}
	return &Ignore{
		dirRules:   map[string][]ignoreRule{"": rules},
		loadedDirs: map[string]bool{"": true},
	}, nil
}

// LoadIgnore reads <root>/.furlignore when present.
func LoadIgnore(root string) (*Ignore, error) {
	return LoadIgnoreWithLocal(root, root)
}

// LoadIgnoreWithLocal reads tracked <checkoutDir>/.furlignore and appends
// untracked personal rules from <repoRoot>/.furl/ignore when present.
func LoadIgnoreWithLocal(checkoutDir, repoRoot string) (*Ignore, error) {
	return LoadIgnoreTree(IgnoreOptions{
		CheckoutDir:      checkoutDir,
		RepoRoot:         repoRoot,
		RespectGitignore: false,
	})
}

// LoadIgnoreTree builds a hierarchical ignore matcher for a checkout.
func LoadIgnoreTree(opts IgnoreOptions) (*Ignore, error) {
	ig := &Ignore{
		respectGitignore: opts.RespectGitignore,
		checkoutDir:      opts.CheckoutDir,
		dirRules:         map[string][]ignoreRule{},
		loadedDirs:       map[string]bool{},
	}

	// 1. Global ignores (Git excludes first, furl global ignore second so furl wins).
	if opts.RespectGitignore && opts.GitExcludesFile != "" {
		if err := ig.appendGlobalFile(opts.GitExcludesFile, "", ""); err != nil {
			return nil, err
		}
	}
	if opts.GlobalIgnoreFile != "" {
		if err := ig.appendGlobalFile(opts.GlobalIgnoreFile, "", ""); err != nil {
			return nil, err
		}
	}

	// 2. Enclosing parent .gitignore files when the repository lives inside a
	// subdir of a Git repo. Measure relative to RepoRoot (not CheckoutDir) so
	// forked checkouts under <repoRoot>/.furl/work/<branch> are never treated
	// as subdirectories inside `.furl/` and wiped out by `.furl/` in gitignore
	// or .git/info/exclude!
	repoBase := opts.RepoRoot
	if repoBase == "" {
		repoBase = opts.CheckoutDir
	}
	if opts.RespectGitignore && opts.GitRoot != "" && repoBase != "" {
		absBase, err1 := filepath.Abs(repoBase)
		absGitRoot, err2 := filepath.Abs(opts.GitRoot)
		if err1 == nil && err2 == nil {
			if relToGit, err := filepath.Rel(absGitRoot, absBase); err == nil && relToGit != "." && !strings.HasPrefix(relToGit, "..") {
				parts := strings.Split(filepath.ToSlash(relToGit), "/")
				curAbs := absGitRoot
				// Walk from git root down to the parent of repoBase (checkoutDir itself
				// is loaded via EnterDir("") so .furlignore can override it cleanly).
				for i := 0; i < len(parts); i++ {
					prefix := strings.Join(parts[i:], "/")
					if err := ig.appendGlobalFile(filepath.Join(curAbs, ".gitignore"), "", prefix); err != nil {
						return nil, err
					}
					curAbs = filepath.Join(curAbs, parts[i])
				}
			}
		}
	}

	// 3. Checkout root .gitignore and .furlignore.
	if opts.CheckoutDir != "" {
		if err := ig.EnterDir("", opts.CheckoutDir); err != nil {
			return nil, err
		}
	}

	// 4. Local untracked overrides (.git/info/exclude, then <repoRoot>/.furl/ignore).
	if opts.RespectGitignore && opts.GitCommonDir != "" {
		prefix := ""
		if opts.GitRoot != "" && repoBase != "" {
			if absBase, e1 := filepath.Abs(repoBase); e1 == nil {
				if absG, e2 := filepath.Abs(opts.GitRoot); e2 == nil {
					if rel, err := filepath.Rel(absG, absBase); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
						prefix = filepath.ToSlash(rel)
					}
				}
			}
		}
		if err := ig.appendLocalFile(filepath.Join(opts.GitCommonDir, "info", "exclude"), "", prefix); err != nil {
			return nil, err
		}
	}
	if opts.RepoRoot != "" {
		if err := ig.appendLocalFile(filepath.Join(opts.RepoRoot, ".furl", "ignore"), "", ""); err != nil {
			return nil, err
		}
	}

	return ig, nil
}

// EnterDir loads nested .gitignore (when enabled) and .furlignore for relDir.
// Safe to call repeatedly; each directory is loaded at most once.
func (ig *Ignore) EnterDir(relDir, absDir string) error {
	relDir = strings.Trim(filepath.ToSlash(relDir), "/")
	if relDir == "." {
		relDir = ""
	}
	if ig.loadedDirs == nil {
		ig.loadedDirs = map[string]bool{}
		ig.dirRules = map[string][]ignoreRule{}
	}
	if ig.loadedDirs[relDir] {
		return nil
	}
	ig.loadedDirs[relDir] = true

	var combined []ignoreRule
	if ig.respectGitignore {
		rules, err := readIgnoreFile(filepath.Join(absDir, ".gitignore"), relDir, "")
		if err != nil {
			return err
		}
		combined = append(combined, rules...)
	}
	rules, err := readIgnoreFile(filepath.Join(absDir, ".furlignore"), relDir, "")
	if err != nil {
		return err
	}
	combined = append(combined, rules...)
	if len(combined) > 0 {
		ig.dirRules[relDir] = combined
	}
	return nil
}

func (ig *Ignore) appendGlobalFile(p, baseDir, parentPrefix string) error {
	rules, err := readIgnoreFile(p, baseDir, parentPrefix)
	if err != nil {
		return err
	}
	ig.globalRules = append(ig.globalRules, rules...)
	return nil
}

func (ig *Ignore) appendLocalFile(p, baseDir, parentPrefix string) error {
	rules, err := readIgnoreFile(p, baseDir, parentPrefix)
	if err != nil {
		return err
	}
	ig.localRules = append(ig.localRules, rules...)
	return nil
}

func readIgnoreFile(p, baseDir, parentPrefix string) ([]ignoreRule, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return parseIgnoreRules(string(b), baseDir, parentPrefix)
}

func parseIgnoreRules(text, baseDir, parentPrefix string) ([]ignoreRule, error) {
	var rules []ignoreRule
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Trim(line, " \t\r\n\v\f") == "" {
			continue
		}
		// Trim unescaped trailing whitespace (standard gitignore rule).
		line = strings.TrimRight(line, " \t")

		rule := ignoreRule{
			baseDir:      baseDir,
			parentPrefix: parentPrefix,
		}
		if strings.HasPrefix(line, "!") {
			rule.negate = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		}
		if strings.HasPrefix(line, "/") {
			rule.anchored = true
			line = strings.TrimPrefix(line, "/")
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if line == "" {
			continue
		}
		if strings.Contains(line, "/") {
			rule.anchored = true
		}
		rule.pattern = line
		classifyFastRule(&rule)

		if rule.fastKind == fastNone {
			exactPat := line
			subtreePat := line + "/**"
			if !rule.anchored {
				exactPat = "**/" + line
				subtreePat = "**/" + line + "/**"
			}
			reExact, err := glob.Compile(exactPat)
			if err != nil {
				return nil, err
			}
			reSub, err := glob.Compile(subtreePat)
			if err != nil {
				return nil, err
			}
			rule.matchExact = reExact
			rule.matchSubtree = reSub
		}

		// For anchored negation rules (e.g. `!weights/keep.bin`), precompile
		// ancestor directory matchers so MayPrune knows not to skip `weights`.
		if rule.negate && rule.anchored {
			segs := strings.Split(line, "/")
			for i := 1; i < len(segs); i++ {
				ancPat := strings.Join(segs[:i], "/")
				if reAnc, err := glob.Compile(ancPat); err == nil {
					rule.dirAncestors = append(rule.dirAncestors, reAnc)
				}
			}
		}

		rules = append(rules, rule)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return rules, nil
}

// Match reports whether a file path should be ignored. Later rules win, so a
// negation can re-include a path.
func (ig *Ignore) Match(p string) bool {
	if alwaysIgnored(p) {
		return true
	}
	ig.ensureAncestorsLoaded(p)
	ignored, _ := ig.eval(p, false)
	return ignored
}

// MatchDir reports whether a directory path should be ignored.
func (ig *Ignore) MatchDir(dirPath string) bool {
	if dirPath == ".furl" {
		return false
	}
	if alwaysIgnored(dirPath) {
		return true
	}
	ig.ensureAncestorsLoaded(dirPath)
	ignored, _ := ig.eval(dirPath, true)
	return ignored
}

// MayPrune reports whether a directory can be skipped without walking it.
//
// Unlike a naive "any negation disables pruning" rule, MayPrune still prunes
// ignored directories (like node_modules/, target/, .claude/worktrees/) even
// when unrelated file negations (like !.env.example) exist — only keeping a
// directory open when a later negation explicitly targets that directory or a
// descendant inside it (e.g., !weights/keep.pt overriding weights/).
func (ig *Ignore) MayPrune(dirPath string) bool {
	if dirPath == ".furl" {
		return false
	}
	if alwaysIgnored(dirPath) {
		return true
	}
	ig.ensureAncestorsLoaded(dirPath)
	ignored, lastMatchIdx := ig.eval(dirPath, true)
	if !ignored {
		return false
	}
	// Check whether any rule after lastMatchIdx is a negation that could match
	// a descendant beneath dirPath.
	all := ig.applicableRules(dirPath)
	for i := lastMatchIdx + 1; i < len(all); i++ {
		r := all[i]
		if !r.negate {
			continue
		}
		if r.couldNegateInsideDir(dirPath) {
			return false
		}
	}
	return true
}

func (ig *Ignore) ensureAncestorsLoaded(rel string) {
	if ig.checkoutDir == "" {
		return
	}
	dir := path.Dir(rel)
	if dir == "." || dir == "" {
		_ = ig.EnterDir("", ig.checkoutDir)
		return
	}
	parts := strings.Split(dir, "/")
	cur := ""
	for _, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if !ig.loadedDirs[cur] {
			_ = ig.EnterDir(cur, filepath.Join(ig.checkoutDir, filepath.FromSlash(cur)))
		}
	}
}

func (ig *Ignore) applicableRules(rel string) []ignoreRule {
	var out []ignoreRule
	out = append(out, ig.globalRules...)
	if rules := ig.dirRules[""]; len(rules) > 0 {
		out = append(out, rules...)
	}
	dir := path.Dir(rel)
	if dir != "." && dir != "" {
		parts := strings.Split(dir, "/")
		cur := ""
		for _, seg := range parts {
			if cur == "" {
				cur = seg
			} else {
				cur = cur + "/" + seg
			}
			if rules := ig.dirRules[cur]; len(rules) > 0 {
				out = append(out, rules...)
			}
		}
	}
	out = append(out, ig.localRules...)
	return out
}

func (ig *Ignore) eval(p string, isDir bool) (bool, int) {
	all := ig.applicableRules(p)
	ignored := false
	lastIdx := -1
	for i, r := range all {
		if r.matches(p, isDir) {
			ignored = !r.negate
			lastIdx = i
		}
	}
	return ignored, lastIdx
}

func (r ignoreRule) scopePath(p string) (string, bool) {
	if r.parentPrefix != "" {
		return r.parentPrefix + "/" + p, true
	}
	if r.baseDir == "" {
		return p, true
	}
	prefix := r.baseDir + "/"
	if !strings.HasPrefix(p, prefix) {
		return "", false
	}
	return strings.TrimPrefix(p, prefix), true
}

func classifyFastRule(r *ignoreRule) {
	p := r.pattern
	hasWild := strings.ContainsAny(p, "*?[")
	if !r.anchored {
		switch {
		case !hasWild:
			r.fastKind = fastUnanchoredExact
			r.fastLit = p
		case strings.HasPrefix(p, "*") && !strings.ContainsAny(p[1:], "*?["):
			r.fastKind = fastUnanchoredSuffix
			r.fastLit = p[1:]
		case strings.HasSuffix(p, "*") && !strings.ContainsAny(p[:len(p)-1], "*?["):
			r.fastKind = fastUnanchoredPrefix
			r.fastLit = p[:len(p)-1]
		}
		return
	}
	if !hasWild {
		r.fastKind = fastAnchoredLiteral
		r.fastLit = p
	}
}

func (r ignoreRule) matches(p string, isDir bool) bool {
	sub, ok := r.scopePath(p)
	if !ok {
		return false
	}
	switch r.fastKind {
	case fastUnanchoredExact:
		return matchUnanchoredSegment(sub, r.fastLit, r.dirOnly, isDir, func(seg, lit string) bool { return seg == lit })
	case fastUnanchoredSuffix:
		return matchUnanchoredSegment(sub, r.fastLit, r.dirOnly, isDir, strings.HasSuffix)
	case fastUnanchoredPrefix:
		return matchUnanchoredSegment(sub, r.fastLit, r.dirOnly, isDir, strings.HasPrefix)
	case fastAnchoredLiteral:
		if sub == r.fastLit {
			return !r.dirOnly || isDir
		}
		return strings.HasPrefix(sub, r.fastLit+"/")
	}
	if r.dirOnly {
		if isDir && r.matchExact.MatchString(sub) {
			return true
		}
		return r.matchSubtree.MatchString(sub)
	}
	if r.matchExact.MatchString(sub) {
		return true
	}
	return r.matchSubtree.MatchString(sub)
}

func matchUnanchoredSegment(sub, lit string, dirOnly, isDir bool, pred func(seg, lit string) bool) bool {
	// Walk path segments without allocating a slice.
	start := 0
	for {
		slash := strings.IndexByte(sub[start:], '/')
		if slash < 0 {
			// Final segment.
			if dirOnly && !isDir {
				return false
			}
			return pred(sub[start:], lit)
		}
		seg := sub[start : start+slash]
		if pred(seg, lit) {
			// An ancestor directory segment matched, so all descendants match.
			return true
		}
		start += slash + 1
	}
}

func (r ignoreRule) couldNegateInsideDir(dirPath string) bool {
	sub, ok := r.scopePath(dirPath)
	if !ok {
		return false
	}
	if !r.anchored {
		// Unanchored negations (e.g. !.env.example) do not re-enter ignored
		// directories in gitignore semantics.
		return false
	}
	// If the negation starts with ** (e.g. !**/keep.pt), conservatively descend.
	if strings.HasPrefix(r.pattern, "**") {
		return true
	}
	for _, anc := range r.dirAncestors {
		if anc.MatchString(sub) {
			return true
		}
	}
	return r.matches(dirPath, true)
}
