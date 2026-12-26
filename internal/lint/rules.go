package lint

import (
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"msw/internal/lint/scan"
)

var implemented = map[string]bool{
	"document-start": true, "quoted-strings": true, "brackets": true, "braces": true, "truthy": true,
	"octal-values": true, "indentation": true, "line-length": true, "trailing-spaces": true,
	"new-line-at-end-of-file": true, "new-lines": true, "empty-lines": true, "key-duplicates": true,
	"comments": true, "colons": true, "hyphens": true,
}

type tokenRule interface {
	token(t, prev, next, next2 *scan.Token) []Problem
}

type commentRule interface {
	comment(c *comment) []Problem
}

type lineRule interface {
	line(l line) []Problem
}

func newRule(r *ruleConf, l *linter) any {
	o := r.opts
	num := func(k string) int { return o[k].(int) }
	flag := func(k string) bool { return o[k].(bool) }
	switch r.id {
	case "document-start":
		return &documentStart{present: flag("present")}
	case "quoted-strings":
		return &quotedStrings{
			l: l, quoteType: o["quote-type"].(string), required: o["required"],
			extraRequired: regexps(o["extra-required"].([]string)), extraAllowed: regexps(o["extra-allowed"].([]string)),
			allowQuotedQuotes: flag("allow-quoted-quotes"), checkKeys: flag("check-keys"),
		}
	case "brackets", "braces":
		f := &flowRule{l: l, forbid: o["forbid"], min: num("min-spaces-inside"), max: num("max-spaces-inside"),
			minEmpty: num("min-spaces-inside-empty"), maxEmpty: num("max-spaces-inside-empty"),
			start: scan.FlowSequenceStart, end: scan.FlowSequenceEnd, noun: "brackets", what: "flow sequence"}
		if r.id == "braces" {
			f.start, f.end, f.noun, f.what = scan.FlowMappingStart, scan.FlowMappingEnd, "braces", "flow mapping"
		}
		return f
	case "truthy":
		return &truthy{allowed: o["allowed-values"].([]string), checkKeys: flag("check-keys")}
	case "octal-values":
		return &octalValues{implicit: flag("forbid-implicit-octal"), explicit: flag("forbid-explicit-octal")}
	case "indentation":
		in := &indentation{l: l, seqs: fmt.Sprint(o["indent-sequences"]), multi: flag("check-multi-line-strings")}
		in.spaces, in.spacesKnown = o["spaces"].(int)
		return in
	case "line-length":
		return &lineLength{l: l, max: num("max"), words: flag("allow-non-breakable-words"), inline: flag("allow-non-breakable-inline-mappings")}
	case "trailing-spaces":
		return trailingSpaces{l}
	case "new-line-at-end-of-file":
		return newLineAtEOF{l}
	case "new-lines":
		return &newLines{l: l, typ: o["type"].(string)}
	case "empty-lines":
		return &emptyLines{l: l, max: num("max"), maxStart: num("max-start"), maxEnd: num("max-end")}
	case "key-duplicates":
		return &keyDuplicates{forbidMerge: flag("forbid-duplicated-merge-keys")}
	case "comments":
		return &comments{l: l, requireSpace: flag("require-starting-space"), ignoreShebangs: flag("ignore-shebangs"), minSpaces: num("min-spaces-from-content")}
	case "colons":
		return &colons{l: l, maxBefore: num("max-spaces-before"), maxAfter: num("max-spaces-after")}
	case "hyphens":
		return &hyphens{maxAfter: num("max-spaces-after")}
	}
	return nil
}

func regexps(list []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, s := range list {
		if re, err := regexp.Compile(s); err == nil {
			out = append(out, re)
		}
	}
	return out
}

func is(t *scan.Token, kinds ...scan.Kind) bool {
	return t != nil && slices.Contains(kinds, t.Kind)
}

func one(line, col int, msg string) []Problem {
	return []Problem{{Line: line, Col: col, Msg: msg}}
}

func opt(p *Problem) []Problem {
	if p == nil {
		return nil
	}
	return []Problem{*p}
}

func spacesAfter(t, next *scan.Token, min, max int, minDesc, maxDesc string) *Problem {
	if next == nil || t.End.Line != next.Start.Line {
		return nil
	}
	spaces := next.Start.Offset - t.End.Offset
	if max != -1 && spaces > max {
		return &Problem{Line: t.Start.Line + 1, Col: next.Start.Col, Msg: maxDesc}
	}
	if min != -1 && spaces < min {
		return &Problem{Line: t.Start.Line + 1, Col: next.Start.Col + 1, Msg: minDesc}
	}
	return nil
}

func (l *linter) spacesBefore(t, prev *scan.Token, min, max int, minDesc, maxDesc string) *Problem {
	if prev == nil || prev.End.Line != t.Start.Line || prev.End.Offset != 0 && l.buf[prev.End.Offset-1] == '\n' {
		return nil
	}
	spaces := t.Start.Offset - prev.End.Offset
	if max != -1 && spaces > max {
		return &Problem{Line: t.Start.Line + 1, Col: t.Start.Col, Msg: maxDesc}
	}
	if min != -1 && spaces < min {
		return &Problem{Line: t.Start.Line + 1, Col: t.Start.Col + 1, Msg: minDesc}
	}
	return nil
}

func (l *linter) explicitKey(t *scan.Token) bool {
	return t.Start.Offset < t.End.Offset && l.buf[t.Start.Offset] == '?'
}

type documentStart struct{ present bool }

func (r *documentStart) token(t, prev, _, _ *scan.Token) []Problem {
	if r.present {
		if is(prev, scan.StreamStart, scan.DocumentEnd, scan.Directive) && !is(t, scan.DocumentStart, scan.Directive, scan.StreamEnd) {
			return one(t.Start.Line+1, 1, `missing document start "---"`)
		}
	} else if t.Kind == scan.DocumentStart {
		return one(t.Start.Line+1, t.Start.Col+1, `found forbidden document start "---"`)
	}
	return nil
}

type flowRule struct {
	l                            *linter
	forbid                       any
	min, max, minEmpty, maxEmpty int
	start, end                   scan.Kind
	noun, what                   string
}

func (r *flowRule) token(t, prev, next, _ *scan.Token) []Problem {
	switch {
	case r.forbid == true && t.Kind == r.start,
		r.forbid == "non-empty" && t.Kind == r.start && !is(next, r.end):
		return one(t.Start.Line+1, t.End.Col+1, "forbidden "+r.what)
	case t.Kind == r.start && is(next, r.end):
		lo, hi := r.minEmpty, r.maxEmpty
		if lo == -1 {
			lo = r.min
		}
		if hi == -1 {
			hi = r.max
		}
		return opt(spacesAfter(t, next, lo, hi, "too few spaces inside empty "+r.noun, "too many spaces inside empty "+r.noun))
	case t.Kind == r.start:
		return opt(spacesAfter(t, next, r.min, r.max, "too few spaces inside "+r.noun, "too many spaces inside "+r.noun))
	case t.Kind == r.end && !is(prev, r.start):
		return opt(r.l.spacesBefore(t, prev, r.min, r.max, "too few spaces inside "+r.noun, "too many spaces inside "+r.noun))
	}
	return nil
}

type colons struct {
	l                   *linter
	maxBefore, maxAfter int
}

func (r *colons) token(t, prev, next, _ *scan.Token) []Problem {
	var ps []Problem
	if t.Kind == scan.Value && !(is(prev, scan.Alias) && t.Start.Offset-prev.End.Offset == 1) {
		ps = append(ps, opt(r.l.spacesBefore(t, prev, -1, r.maxBefore, "", "too many spaces before colon"))...)
		ps = append(ps, opt(spacesAfter(t, next, -1, r.maxAfter, "", "too many spaces after colon"))...)
	}
	if t.Kind == scan.Key && r.l.explicitKey(t) {
		ps = append(ps, opt(spacesAfter(t, next, -1, r.maxAfter, "", "too many spaces after question mark"))...)
	}
	return ps
}

type hyphens struct{ maxAfter int }

func (r *hyphens) token(t, _, next, _ *scan.Token) []Problem {
	if t.Kind != scan.BlockEntry {
		return nil
	}
	return opt(spacesAfter(t, next, -1, r.maxAfter, "", "too many spaces after hyphen"))
}

var (
	truthy11 = truthyValues
	truthy12 = []string{"TRUE", "True", "true", "FALSE", "False", "false"}
)

type truthy struct {
	allowed   []string
	checkKeys bool
	version   *[2]int
	bad       map[string]bool
}

func (r *truthy) token(t, prev, _, _ *scan.Token) []Problem {
	switch t.Kind {
	case scan.Directive:
		if t.Value == "YAML" {
			v := t.Version
			r.version = &v
		}
	case scan.DocumentEnd:
		r.version, r.bad = nil, nil
	}
	if is(prev, scan.Tag) || !r.checkKeys && is(prev, scan.Key) && t.Kind == scan.Scalar {
		return nil
	}
	if t.Kind != scan.Scalar || !t.Plain {
		return nil
	}
	if r.bad == nil {
		base := truthy11
		if r.version != nil && *r.version == [2]int{1, 2} {
			base = truthy12
		}
		r.bad = map[string]bool{}
		for _, v := range base {
			if !slices.Contains(r.allowed, v) {
				r.bad[v] = true
			}
		}
	}
	if !r.bad[t.Value] {
		return nil
	}
	allowed := slices.Sorted(slices.Values(r.allowed))
	return one(t.Start.Line+1, t.Start.Col+1, "truthy value should be one of ["+strings.Join(allowed, ", ")+"]")
}

var octalRe = regexp.MustCompile(`^[0-7]+$`)

type octalValues struct{ implicit, explicit bool }

func pyMatch(re *regexp.Regexp, s string) bool {
	return re.MatchString(s) || strings.HasSuffix(s, "\n") && re.MatchString(s[:len(s)-1])
}

func (r *octalValues) token(t, prev, _, _ *scan.Token) []Problem {
	if is(prev, scan.Tag) || t.Kind != scan.Scalar || !t.Plain {
		return nil
	}
	v := []rune(t.Value)
	var ps []Problem
	if r.implicit && len(v) > 1 && v[0] == '0' && allDigits(v) && pyMatch(octalRe, string(v[1:])) {
		ps = append(ps, one(t.Start.Line+1, t.End.Col+1, fmt.Sprintf("forbidden implicit octal value \"%s\"", t.Value))...)
	}
	if r.explicit && len(v) > 2 && string(v[:2]) == "0o" && pyMatch(octalRe, string(v[2:])) {
		ps = append(ps, one(t.Start.Line+1, t.End.Col+1, fmt.Sprintf("forbidden explicit octal value \"%s\"", t.Value))...)
	}
	return ps
}

func allDigits(v []rune) bool {
	for _, r := range v {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return len(v) > 0
}

type keyDuplicates struct {
	forbidMerge bool
	stack       []map[string]bool
}

func (r *keyDuplicates) token(t, _, next, _ *scan.Token) []Problem {
	switch t.Kind {
	case scan.BlockMappingStart, scan.FlowMappingStart:
		r.stack = append(r.stack, map[string]bool{})
	case scan.BlockSequenceStart, scan.FlowSequenceStart:
		r.stack = append(r.stack, nil)
	case scan.BlockEnd, scan.FlowMappingEnd, scan.FlowSequenceEnd:
		if len(r.stack) > 0 {
			r.stack = r.stack[:len(r.stack)-1]
		}
	case scan.Key:
		if !is(next, scan.Scalar) || len(r.stack) == 0 || r.stack[len(r.stack)-1] == nil {
			return nil
		}
		keys := r.stack[len(r.stack)-1]
		if keys[next.Value] && (next.Value != "<<" || r.forbidMerge) {
			return one(next.Start.Line+1, next.Start.Col+1, fmt.Sprintf("duplication of key \"%s\" in mapping", next.Value))
		}
		keys[next.Value] = true
	}
	return nil
}

type comments struct {
	l                            *linter
	requireSpace, ignoreShebangs bool
	minSpaces                    int
}

func (r *comments) comment(c *comment) []Problem {
	var ps []Problem
	if r.minSpaces != -1 && r.l.inline(c) && c.ptr-c.before.End.Offset < r.minSpaces {
		ps = append(ps, one(c.line, c.col, fmt.Sprintf("too few spaces before comment: expected %d", r.minSpaces))...)
	}
	if !r.requireSpace {
		return ps
	}
	buf := r.l.buf
	start := c.ptr + 1
	for start < len(buf) && buf[start] == '#' {
		start++
	}
	if start >= len(buf) {
		return ps
	}
	if r.ignoreShebangs && c.line == 1 && c.col == 1 && buf[start] == '!' {
		return ps
	}
	if ch := buf[start]; ch != ' ' && ch != '\n' && ch != '\r' && ch != 0 {
		ps = append(ps, one(c.line, c.col+start-c.ptr, "missing starting space in comment")...)
	}
	return ps
}

type lineLength struct {
	l             *linter
	max           int
	words, inline bool
}

func (r *lineLength) line(ln line) []Problem {
	if ln.end-ln.start <= r.max {
		return nil
	}
	src := r.l.src
	if r.words || r.inline {
		start := ln.start
		for start < ln.end && src[start] == ' ' {
			start++
		}
		if start != ln.end {
			if src[start] == '#' {
				for start < len(src) && src[start] == '#' {
					start++
				}
				start++
			} else if src[start] == '-' {
				start += 2
			}
			if start >= ln.end || !slices.Contains(src[start:ln.end], ' ') {
				return nil
			}
			if r.inline && inlineMapping(src[ln.start:ln.end]) {
				return nil
			}
		}
	}
	return one(ln.no, r.max+1, fmt.Sprintf("line too long (%d > %d characters)", ln.end-ln.start, r.max))
}

func inlineMapping(content []rune) bool {
	s := scan.New(content)
	for {
		if t, err := s.Peek(); err != nil || t == nil {
			return false
		}
		t, err := s.Next()
		if err != nil {
			return false
		}
		if t.Kind != scan.BlockMappingStart {
			continue
		}
		for {
			if t, err := s.Peek(); err != nil || t == nil {
				break
			}
			t, err := s.Next()
			if err != nil {
				return false
			}
			if t.Kind != scan.Value {
				continue
			}
			v, err := s.Next()
			if err != nil {
				return false
			}
			if is(v, scan.Scalar) {
				return !slices.Contains(content[min(v.Start.Col, len(content)):], ' ')
			}
		}
	}
}

func isPySpace(r rune) bool { return strings.ContainsRune(" \t\n\r\v\f", r) }

type trailingSpaces struct{ l *linter }

func (r trailingSpaces) line(ln line) []Problem {
	src := r.l.src
	if ln.end == 0 {
		return nil
	}
	pos := ln.end
	for pos > ln.start && isPySpace(src[pos-1]) {
		pos--
	}
	if pos != ln.end && (src[pos] == ' ' || src[pos] == '\t') {
		return one(ln.no, pos-ln.start+1, "trailing spaces")
	}
	return nil
}

type newLineAtEOF struct{ l *linter }

func (r newLineAtEOF) line(ln line) []Problem {
	if ln.end == len(r.l.src) && ln.end > ln.start {
		return one(ln.no, ln.end-ln.start+1, "no new line character at the end of file")
	}
	return nil
}

type newLines struct {
	l   *linter
	typ string
}

func (r *newLines) line(ln line) []Problem {
	nl, name := "\n", `\n`
	if r.typ == "dos" || r.typ == "platform" && runtime.GOOS == "windows" {
		nl, name = "\r\n", `\r\n`
	}
	src := r.l.src
	if ln.start != 0 || len(src) <= ln.end {
		return nil
	}
	if string(src[ln.end:min(ln.end+len(nl), len(src))]) != nl {
		return one(1, ln.end-ln.start+1, "wrong new line character: expected "+name)
	}
	return nil
}

type emptyLines struct {
	l                     *linter
	max, maxStart, maxEnd int
}

func (r *emptyLines) line(ln line) []Problem {
	src := r.l.src
	n := len(src)
	if ln.start != ln.end || ln.end >= n {
		return nil
	}
	if ln.end+2 <= n && src[ln.end] == '\n' && src[ln.end+1] == '\n' ||
		ln.end+4 <= n && string(src[ln.end:ln.end+4]) == "\r\n\r\n" {
		return nil
	}
	blank, start := 0, ln.start
	for start >= 2 && src[start-2] == '\r' && src[start-1] == '\n' {
		blank++
		start -= 2
	}
	for start >= 1 && src[start-1] == '\n' {
		blank++
		start--
	}
	limit := r.max
	if start == 0 {
		blank++
		limit = r.maxStart
	}
	if ln.end == n-1 && src[ln.end] == '\n' || ln.end == n-2 && src[ln.end] == '\r' && src[ln.end+1] == '\n' {
		if ln.end == 0 {
			return nil
		}
		limit = r.maxEnd
	}
	if blank > limit {
		return one(ln.no, 1, fmt.Sprintf("too many blank lines (%d > %d)", blank, limit))
	}
	return nil
}
