package lint

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"msw/internal/lint/scan"
)

// Problem is one lint finding. Line and Col are one-based.
type Problem struct {
	Line, Col int
	Rule      string
	Level     string
	Msg       string
}

func (p Problem) String() string {
	return fmt.Sprintf("%d:%d: [%s] %s (%s)", p.Line, p.Col, p.Level, p.Msg, p.Rule)
}

var (
	disableFileRe = regexp.MustCompile(`^#\s*yamllint disable-file\s*$`)
	disableRe     = regexp.MustCompile(`^# yamllint disable( rule:\S+)*\s*$`)
	enableRe      = regexp.MustCompile(`^# yamllint enable( rule:\S+)*\s*$`)
	disableLineRe = regexp.MustCompile(`^# yamllint disable-line( rule:\S+)*\s*$`)
)

type line struct{ no, start, end int }

type comment struct {
	line, col, ptr int
	before, after  *scan.Token
}

type element struct {
	line              int
	tok               *scan.Token
	prev, next, next2 *scan.Token
	com               *comment
}

type linter struct {
	src []rune
	buf []rune
}

func (l *linter) at(i int) rune {
	if i < 0 {
		i += len(l.buf)
	}
	if i < 0 || i >= len(l.buf) {
		return 0
	}
	return l.buf[i]
}

func (l *linter) inline(c *comment) bool {
	b := c.before
	return b.Kind != scan.StreamStart && c.line == b.End.Line+1 && l.at(b.End.Offset-1) != '\n'
}

func (l *linter) text(c *comment) string {
	end := c.ptr
	for end < len(l.buf) && l.buf[end] != '\n' && l.buf[end] != 0 {
		end++
	}
	return string(l.buf[c.ptr:end])
}

// Check lints data with the built-in engine. Rules the engine does not
// implement are skipped; see Config.Unsupported.
func Check(c *Config, file string, data []byte) []Problem {
	if c == nil {
		c, _ = parseConfig([]byte(defaultConf), "")
	}
	if file != "" && c.Ignored(file) {
		return nil
	}
	src := []rune(string(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	l := &linter{src: src, buf: append(slices.Clone(src), 0)}
	lines := l.lines()
	if disableFileRe.MatchString(string(src[lines[0].start:lines[0].end])) {
		return nil
	}
	rules := c.enabledRules(file)
	type active struct {
		conf *ruleConf
		impl any
	}
	var tokRules, comRules, lineRules []active
	all := map[string]bool{}
	for _, r := range rules {
		all[r.id] = true
		switch impl := newRule(r, l).(type) {
		case tokenRule:
			tokRules = append(tokRules, active{r, impl})
		case commentRule:
			comRules = append(comRules, active{r, impl})
		case lineRule:
			lineRules = append(lineRules, active{r, impl})
		}
	}
	var out, cache []Problem
	add := func(a active, ps []Problem) {
		for _, p := range ps {
			p.Rule, p.Level = a.conf.id, a.conf.level
			cache = append(cache, p)
		}
	}
	disabled := newDirective(all)
	lineOff, nextLineOff := newDirective(all), newDirective(all)
	els := l.elements()
	for ti, li := 0, 0; ti < len(els) || li < len(lines); {
		if ti >= len(els) || li < len(lines) && els[ti].line > lines[li].no {
			for _, a := range lineRules {
				add(a, a.impl.(lineRule).line(lines[li]))
			}
			for _, p := range cache {
				if !lineOff.rules[p.Rule] && !disabled.rules[p.Rule] {
					out = append(out, p)
				}
			}
			lineOff, nextLineOff, cache = nextLineOff, newDirective(all), nil
			li++
			continue
		}
		e := els[ti]
		ti++
		if e.tok != nil {
			for _, a := range tokRules {
				add(a, a.impl.(tokenRule).token(e.tok, e.prev, e.next, e.next2))
			}
			continue
		}
		for _, a := range comRules {
			add(a, a.impl.(commentRule).comment(e.com))
		}
		txt := l.text(e.com)
		disabled.process(txt)
		if l.inline(e.com) {
			lineOff.processLine(txt)
		} else {
			nextLineOff.processLine(txt)
		}
	}
	var syntax *Problem
	if err := scan.Parse(src); err != nil {
		var se *scan.Error
		if errors.As(err, &se) {
			syntax = &Problem{Line: se.Mark.Line + 1, Col: se.Mark.Col + 1, Rule: "syntax", Level: "error", Msg: "syntax error: " + se.Problem}
		}
	}
	final := make([]Problem, 0, len(out)+1)
	for _, p := range out {
		if syntax != nil && syntax.Line <= p.Line && syntax.Col <= p.Col {
			final = append(final, *syntax)
			syntax = nil
			continue
		}
		final = append(final, p)
	}
	if syntax != nil {
		final = append(final, *syntax)
	}
	slices.SortStableFunc(final, func(a, b Problem) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Col, b.Col))
	})
	return final
}

func (l *linter) lines() []line {
	var out []line
	no, cur := 1, 0
	for i, r := range l.src {
		if r != '\n' {
			continue
		}
		end := i
		if i > 0 && l.src[i-1] == '\r' {
			end--
		}
		out = append(out, line{no, cur, end})
		cur = i + 1
		no++
	}
	return append(out, line{no, cur, len(l.src)})
}

func (l *linter) elements() []element {
	s := scan.New(l.src)
	var out []element
	var prev *scan.Token
	curr, err := s.Next()
	for err == nil && curr != nil {
		var next, next2 *scan.Token
		if next, err = s.Next(); err != nil {
			break
		}
		if next2, err = s.Peek(); err != nil {
			break
		}
		out = append(out, element{line: curr.Start.Line + 1, tok: curr, prev: prev, next: next, next2: next2})
		out = append(out, l.commentsBetween(curr, next)...)
		prev, curr = curr, next
	}
	return out
}

func (l *linter) commentsBetween(t1, t2 *scan.Token) []element {
	var seg []rune
	switch {
	case t2 == nil:
		seg = l.buf[t1.End.Offset:]
	case t1.End.Line == t2.Start.Line && t1.Kind != scan.StreamStart && t2.Kind != scan.StreamEnd:
		return nil
	case t2.Start.Offset > t1.End.Offset:
		seg = l.buf[t1.End.Offset:t2.Start.Offset]
	}
	var out []element
	lineNo, col, ptr := t1.End.Line+1, t1.End.Col+1, t1.End.Offset
	for part := range strings.SplitSeq(string(seg), "\n") {
		r := []rune(part)
		if pos := slices.Index(r, '#'); pos >= 0 {
			c := &comment{line: lineNo, col: col + pos, ptr: ptr + pos, before: t1, after: t2}
			out = append(out, element{line: lineNo, com: c})
		}
		ptr += len(r) + 1
		lineNo++
		col = 1
	}
	return out
}

type directive struct {
	all, rules map[string]bool
}

func newDirective(all map[string]bool) *directive {
	return &directive{all: all, rules: map[string]bool{}}
}

func directiveRules(rest string) []string {
	items := strings.Split(strings.TrimRight(rest, " \t\r\n\v\f"), " ")
	var out []string
	for _, it := range items[1:] {
		if len(it) >= 5 {
			out = append(out, it[5:])
		}
	}
	return out
}

func (d *directive) process(c string) {
	switch {
	case disableRe.MatchString(c):
		ids := directiveRules(c[len("# yamllint disable"):])
		if len(ids) == 0 {
			d.rules = maps.Clone(d.all)
		}
		for _, id := range ids {
			if d.all[id] {
				d.rules[id] = true
			}
		}
	case enableRe.MatchString(c):
		ids := directiveRules(c[len("# yamllint enable"):])
		if len(ids) == 0 {
			clear(d.rules)
		}
		for _, id := range ids {
			delete(d.rules, id)
		}
	}
}

func (d *directive) processLine(c string) {
	if !disableLineRe.MatchString(c) {
		return
	}
	ids := directiveRules(c[len("# yamllint disable-line"):])
	if len(ids) == 0 {
		d.rules = maps.Clone(d.all)
	}
	for _, id := range ids {
		if d.all[id] {
			d.rules[id] = true
		}
	}
}
