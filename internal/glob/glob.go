// Package glob compiles the gitignore-style path patterns used by views and
// ignore files into anchored regular expressions.
package glob

import (
	"fmt"
	"regexp"
	"strings"
)

// Compile turns a path pattern into an anchored matcher.
//
// Supported syntax: '*' (any run of non-separator characters), '?' (one
// non-separator character), '**' (any run including separators), and a
// trailing '/' meaning "everything under this directory".
func Compile(pattern string) (*regexp.Regexp, error) {
	p := strings.Trim(pattern, " \t\r\n\v\f")
	if p == "" {
		return nil, fmt.Errorf("glob: empty pattern")
	}
	if strings.HasSuffix(p, "/") {
		p += "**"
	}

	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i += 2
				if i < len(p) && p[i] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
				continue
			}
			b.WriteString("[^/]*")
			i++
		case '?':
			b.WriteString("[^/]")
			i++
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
			i++
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// Match reports whether path satisfies pattern.
func Match(pattern, path string) bool {
	re, err := Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(path)
}
