package lint

import (
	"fmt"
	"regexp"
	"strings"
)

type pattern struct {
	re      *regexp.Regexp
	include bool
}

// pathSpec matches paths with gitignore semantics, like Python's pathspec "gitwildmatch".
type pathSpec []pattern

func compilePathSpec(lines []string) (pathSpec, error) {
	var ps pathSpec
	for _, l := range lines {
		p, ok, err := compilePattern(l)
		if err != nil {
			return nil, err
		}
		if ok {
			ps = append(ps, p)
		}
	}
	return ps, nil
}

func (ps pathSpec) match(path string) bool {
	path = strings.ReplaceAll(path, "\\", "/")
	if strings.HasPrefix(path, "/") {
		path = path[1:]
	} else {
		path = strings.TrimPrefix(path, "./")
	}
	matched := false
	for _, p := range ps {
		if p.re.MatchString(path) {
			matched = p.include
		}
	}
	return matched
}

func compilePattern(raw string) (pattern, bool, error) {
	p := strings.TrimSpace(raw)
	if strings.HasSuffix(raw, "\\ ") {
		p = strings.TrimLeft(raw, " \t\r\n")
	}
	if p == "" || p == "/" || strings.HasPrefix(p, "#") {
		return pattern{}, false, nil
	}
	include := true
	if strings.HasPrefix(p, "!") {
		include = false
		p = p[1:]
	}
	p = strings.TrimPrefix(p, "\\")
	segs := strings.Split(p, "/")
	for i := len(segs) - 1; i > 0; i-- {
		if segs[i-1] == "**" && segs[i] == "**" {
			segs = append(segs[:i], segs[i+1:]...)
		}
	}
	var expr string
	if len(segs) == 2 && segs[0] == "**" && segs[1] == "" {
		expr = "^.+/.*$"
	} else {
		switch {
		case segs[0] == "":
			segs = segs[1:]
		case len(segs) == 1 || len(segs) == 2 && segs[1] == "":
			if segs[0] != "**" {
				segs = append([]string{"**"}, segs...)
			}
		}
		if len(segs) == 0 {
			return pattern{}, false, fmt.Errorf("invalid git pattern: %q", raw)
		}
		if len(segs) > 1 && segs[len(segs)-1] == "" {
			segs[len(segs)-1] = "**"
		}
		var b strings.Builder
		b.WriteString("^")
		needSlash := false
		end := len(segs) - 1
		for i, seg := range segs {
			switch {
			case seg == "**" && i == 0 && i == end:
				b.WriteString("[^/]+(?:/.*)?")
			case seg == "**" && i == 0:
				b.WriteString("(?:.+/)?")
				needSlash = false
			case seg == "**" && i == end:
				b.WriteString("/.*")
			case seg == "**":
				b.WriteString("(?:/.+)?")
				needSlash = true
			default:
				if needSlash {
					b.WriteString("/")
				}
				if seg == "*" {
					b.WriteString("[^/]+")
				} else {
					g, err := globSegment(seg)
					if err != nil {
						return pattern{}, false, fmt.Errorf("invalid git pattern: %q", raw)
					}
					b.WriteString(g)
				}
				if i == end {
					b.WriteString("(?:/.*)?")
				}
				needSlash = true
			}
		}
		b.WriteString("$")
		expr = b.String()
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return pattern{}, false, fmt.Errorf("invalid git pattern: %q", raw)
	}
	return pattern{re: re, include: include}, true, nil
}

func globSegment(p string) (string, error) {
	r := []rune(p)
	var b strings.Builder
	escape := false
	for i := 0; i < len(r); {
		c := r[i]
		i++
		switch {
		case escape:
			escape = false
			b.WriteString(regexp.QuoteMeta(string(c)))
		case c == '\\':
			escape = true
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			j := i
			if j < len(r) && (r[j] == '!' || r[j] == '^') {
				j++
			}
			if j < len(r) && r[j] == ']' {
				j++
			}
			for j < len(r) && r[j] != ']' {
				j++
			}
			if j >= len(r) {
				b.WriteString(`\[`)
				continue
			}
			j++
			b.WriteString("[")
			if r[i] == '!' || r[i] == '^' {
				b.WriteString("^")
				i++
			}
			b.WriteString(strings.ReplaceAll(string(r[i:j]), `\`, `\\`))
			i = j
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if escape {
		return "", fmt.Errorf("dangling escape in %q", p)
	}
	return b.String(), nil
}
