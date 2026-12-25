// Package view parses versioned sparse-checkout include files and decides
// which paths a checkout materializes.
package view

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/glob"
)

// Sentinel errors.
var (
	ErrViewNotFound    = errors.New("view: not found")
	ErrViewCycle       = errors.New("view: include cycle")
	ErrInvalidViewName = errors.New("view: invalid name")
)

// ViewSpec is a checkout's materialized scope, persisted in checkout.json.
type ViewSpec struct {
	Full    bool     `json:"full"`
	Views   []string `json:"views,omitempty"`
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
	// Rules holds ordered include ("pattern") and exclude ("!pattern") overrides
	// recorded by progressive `unfurl` and `shed` calls so last-action-wins.
	Rules []string `json:"rules,omitempty"`
}

// DefaultViewName is the conventional view file (.furl/views/default.view).
// When present, clone, fork, and cd use it automatically unless overridden.
const DefaultViewName = "default"

// FullSpec is the default: the entire repository is materialized.
func FullSpec() ViewSpec { return ViewSpec{Full: true} }

// IsUnspecified reports whether no view flags were provided (so callers may
// apply .furl/views/default.view when present).
func (s ViewSpec) IsUnspecified() bool {
	return !s.Full && len(s.Views) == 0 && len(s.Include) == 0 && len(s.Exclude) == 0 && len(s.Rules) == 0
}

// Describe formats the scope as a short human-readable label for status output.
func (s ViewSpec) Describe() string {
	if s.Full && len(s.Exclude) == 0 && len(s.Rules) == 0 {
		return "full"
	}
	var parts []string
	if s.Full {
		parts = append(parts, "full")
	}
	parts = append(parts, s.Views...)
	if len(s.Include) > 0 {
		parts = append(parts, fmt.Sprintf("+%d include", len(s.Include)))
	}
	if len(s.Exclude) > 0 {
		parts = append(parts, fmt.Sprintf("-%d exclude", len(s.Exclude)))
	}
	if len(s.Rules) > 0 {
		parts = append(parts, fmt.Sprintf("%d rule(s)", len(s.Rules)))
	}
	if len(parts) == 0 {
		return "empty"
	}
	return strings.Join(parts, ", ")
}

// HasDefaultView reports whether .furl/views/default.view exists under root.
func HasDefaultView(root string) bool {
	_, err := os.Stat(ViewPath(root, DefaultViewName))
	return err == nil
}

type rule struct {
	re            *regexp.Regexp
	include       bool
	literalPrefix string
}

func compileRule(pattern string, include bool) (rule, error) {
	re, err := glob.Compile(pattern)
	if err != nil {
		return rule{}, err
	}
	return rule{re: re, include: include, literalPrefix: glob.LiteralPrefix(pattern)}, nil
}

// Matcher evaluates a ViewSpec against repo-relative paths.
type Matcher struct {
	full  bool
	rules []rule
}

// ViewsDir is the tracked view directory inside a repository.
func ViewsDir(root string) string { return filepath.Join(root, ".furl", "views") }

// ValidateViewName rejects view names that are empty, contain path
// separators, or could escape the .furl/views directory.
func ValidateViewName(name string) error {
	if name == "" || name == "." || name == ".." ||
		strings.Contains(name, "..") ||
		strings.ContainsAny(name, `/\`) ||
		strings.ContainsRune(name, 0) {
		return fmt.Errorf("%w: %q", ErrInvalidViewName, name)
	}
	return nil
}

// ViewPath resolves a named view file, returning "" for invalid names.
func ViewPath(root, name string) string {
	if err := ValidateViewName(name); err != nil {
		return ""
	}
	base := ViewsDir(root)
	p := filepath.Join(base, name+".view")
	rel, err := filepath.Rel(base, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return ""
	}
	return p
}

func compileRules(root, name string, seen map[string]bool) ([]rule, error) {
	if err := ValidateViewName(name); err != nil {
		return nil, err
	}
	if seen[name] {
		return nil, fmt.Errorf("%w: %s", ErrViewCycle, name)
	}
	seen[name] = true
	defer delete(seen, name)

	path := ViewPath(root, name)
	if path == "" {
		return nil, fmt.Errorf("%w: %q", ErrInvalidViewName, name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrViewNotFound, name)
		}
		return nil, err
	}

	var out []rule
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.Trim(strings.TrimSuffix(raw, "\r"), " \t\r\n\v\f")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "@include") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				return nil, fmt.Errorf("view: %s: malformed @include %q", name, line)
			}
			sub, err := compileRules(root, fields[1], seen)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
			continue
		}
		include := true
		if strings.HasPrefix(line, "!") {
			include = false
			line = strings.TrimPrefix(line, "!")
		}
		r, err := compileRule(line, include)
		if err != nil {
			return nil, fmt.Errorf("view: %s: %w", name, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// NewMatcher compiles the spec, expanding named views in order.
func NewMatcher(root string, spec ViewSpec) (*Matcher, error) {
	m := &Matcher{full: spec.Full}
	for _, name := range spec.Views {
		rules, err := compileRules(root, name, map[string]bool{})
		if err != nil {
			return nil, err
		}
		m.rules = append(m.rules, rules...)
	}
	for _, p := range spec.Include {
		r, err := compileRule(p, true)
		if err != nil {
			return nil, err
		}
		m.rules = append(m.rules, r)
	}
	for _, p := range spec.Exclude {
		r, err := compileRule(p, false)
		if err != nil {
			return nil, err
		}
		m.rules = append(m.rules, r)
	}
	for _, raw := range spec.Rules {
		include := true
		pat := raw
		if strings.HasPrefix(pat, "!") {
			include = false
			pat = strings.TrimPrefix(pat, "!")
		}
		r, err := compileRule(pat, include)
		if err != nil {
			return nil, err
		}
		m.rules = append(m.rules, r)
	}
	return m, nil
}

// IsViewDefinitionPath reports whether p is one of the tracked view definition
// files under .furl/views/. View definitions are always materialized so they
// can be evaluated at any snapshot.
func IsViewDefinitionPath(p string) bool {
	return p == ".furl/views" || strings.HasPrefix(p, ".furl/views/")
}

// Match reports whether path is materialized. The last matching rule wins.
// Tracked .furl/views/** definitions are always matched regardless of rules,
// so views never need to self-reference .furl/views/**.
func (m *Matcher) Match(path string) bool {
	if m == nil {
		return true
	}
	if IsViewDefinitionPath(path) {
		return true
	}
	if m.full && len(m.rules) == 0 {
		return true
	}
	included := m.full
	for _, r := range m.rules {
		if r.re.MatchString(path) {
			included = r.include
		}
	}
	return included
}

// IsFull reports whether the scope covers the whole repository.
func (m *Matcher) IsFull() bool { return m == nil || (m.full && len(m.rules) == 0) }

// MayMatchRange reports whether any path in the inclusive byte-wise range
// [first,last] could be materialized by this matcher. It is conservative: it
// may return true for a range that contains no matching path, but never false
// when a matching path exists. Callers use it to skip manifest leaf pages that
// cannot affect a sparse checkout, so false negatives are correctness bugs.
func (m *Matcher) MayMatchRange(first, last string) bool {
	if m == nil || first > last {
		return true
	}
	// A full baseline materializes unmatched paths too, so only an exact proof
	// that every path in the range is excluded could skip a leaf. Stay
	// conservative rather than analyzing ordered exclude-only rules.
	if m.full {
		return true
	}
	// Tracked view definitions are always materialized regardless of rules.
	if first <= ".furl/views" && ".furl/views" <= last {
		return true
	}
	if glob.RangeIntersectsPrefix(first, last, ".furl/views/") {
		return true
	}
	for _, r := range m.rules {
		if !r.include {
			continue
		}
		if glob.RangeIntersectsPrefix(first, last, r.literalPrefix) {
			return true
		}
	}
	return false
}

// ListViews returns the named views defined in the repository.
func ListViews(root string) ([]string, error) {
	entries, err := os.ReadDir(ViewsDir(root))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".view") {
			continue
		}
		names = append(names, strings.TrimSuffix(e.Name(), ".view"))
	}
	sort.Strings(names)
	return names, nil
}

// ExpandInclude adds path to the spec's ordered rules and drops any exact
// exclusion that would otherwise suppress it.
func (s *ViewSpec) ExpandInclude(path string) {
	for i, e := range s.Exclude {
		if e == path {
			s.Exclude = append(s.Exclude[:i], s.Exclude[i+1:]...)
			break
		}
	}
	if s.Full && len(s.Exclude) == 0 && len(s.Rules) == 0 {
		return
	}
	s.Rules = append(s.Rules, path)
}

// Shrink adds an exclusion rule for path while preserving the rest of the
// checkout's baseline (including Full=true, so `shed data/**` on a full
// checkout excludes only `data/**` instead of unmaterializing the whole repo).
func (s *ViewSpec) Shrink(path string) {
	for i, e := range s.Include {
		if e == path {
			s.Include = append(s.Include[:i], s.Include[i+1:]...)
			break
		}
	}
	s.Rules = append(s.Rules, "!"+path)
}
