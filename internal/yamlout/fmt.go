package yamlout

import (
	"bytes"
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml/token"

	"msw/internal/lint/scan"
)

// FmtOptions controls Format.
type FmtOptions struct {
	// Sort orders package lists by item name.
	Sort bool
	// StyleOnly never reorders or changes values, so a SOPS MAC stays valid.
	StyleOnly bool
}

var crlf = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// Format rewrites YAML into the lint-conformant style while keeping comments.
func Format(data []byte, opts FmtOptions) (out []byte, err error) {
	text := crlf.Replace(string(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	// YAML 1.1 (yamllint) reads these as line breaks, YAML 1.2 (the loader) as text.
	if i := strings.IndexAny(text, "\u0085\u2028\u2029"); i >= 0 {
		return nil, fmtError{line: strings.Count(text[:i], "\n") + 1, msg: "raw NEL, LS and PS characters are not supported; write them as \\N, \\L and \\P in a double-quoted string"}
	}
	src := []rune(text)
	if err := scan.Parse(src); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	toks, err := scan.Tokens(src)
	if err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	defer func() {
		if r := recover(); r != nil {
			fe, ok := r.(fmtError)
			if !ok {
				panic(r)
			}
			out, err = nil, fe
		}
	}()
	p := newFparser(src, toks)
	d := p.document()
	p.attach(d)
	if opts.Sort && !opts.StyleOnly && !d.sops() {
		fsortPackages(d.root.val)
	}
	pr := &fprinter{fp: p, src: src, styleOnly: opts.StyleOnly}
	pr.document(d)
	return foldLongLines([]byte(pr.b.String())), nil
}

// NeedsFormat reports whether Format would change data.
func NeedsFormat(data []byte, opts FmtOptions) (bool, error) {
	out, err := Format(data, opts)
	if err != nil {
		return false, err
	}
	return !bytes.Equal(out, data), nil
}

type fmtError struct {
	line int
	msg  string
}

func (e fmtError) Error() string { return fmt.Sprintf("yaml: line %d: %s", e.line, e.msg) }

type fkind int

const (
	fnull fkind = iota
	fscalar
	falias
	fmap
	fseq
)

type fnode struct {
	kind       fkind
	flow       bool
	inline     bool
	indentless bool
	props      []string
	coreTag    bool
	tok        *scan.Token
	entries    []*fentry
	foot       []fline
	start, end int
	col        int
}

type fentry struct {
	key, val *fnode
	head     []fline
	blank    int
	comment  string
	first    int
}

type fline struct {
	blank int
	text  string
}

type fdoc struct {
	pre      []fline
	dirs     []string
	explicit bool
	root     *fentry
	foot     []fline
}

func (d *fdoc) sops() bool {
	v := d.root.val
	if v == nil || v.kind != fmap {
		return false
	}
	return slices.ContainsFunc(v.entries, func(e *fentry) bool { return fkeyName(e) == "sops" })
}

type fparser struct {
	src        []rune
	toks       []*scan.Token
	i          int
	cur        *fentry
	owner      []*fentry
	firsts     map[int]*fentry
	colls      []*fnode
	lineStarts []int
}

func newFparser(src []rune, toks []*scan.Token) *fparser {
	p := &fparser{src: src, toks: toks, owner: make([]*fentry, len(toks)), firsts: map[int]*fentry{}, lineStarts: []int{0}}
	for i, r := range src {
		if r == '\n' {
			p.lineStarts = append(p.lineStarts, i+1)
		}
	}
	return p
}

func (p *fparser) fail(t *scan.Token, msg string) {
	panic(fmtError{line: t.Start.Line + 1, msg: msg})
}

func (p *fparser) peek() *scan.Token { return p.toks[p.i] }

func (p *fparser) at(kinds ...scan.Kind) bool { return slices.Contains(kinds, p.toks[p.i].Kind) }

func (p *fparser) take() *scan.Token {
	t := p.toks[p.i]
	p.owner[p.i] = p.cur
	p.i++
	return t
}

func (p *fparser) raw(t *scan.Token) string { return string(p.src[t.Start.Offset:t.End.Offset]) }

func (p *fparser) document() *fdoc {
	d := &fdoc{root: &fentry{}}
	p.cur = d.root
	p.take()
	for p.at(scan.Directive) {
		t := p.take()
		end := t.End.Offset
		for end < len(p.src) && p.src[end] != '\n' {
			end++
		}
		d.dirs = append(d.dirs, strings.TrimRight(string(p.src[t.Start.Offset:end]), " \t"))
	}
	if p.at(scan.DocumentStart) {
		d.explicit = true
		p.take()
	}
	if p.at(scan.DocumentEnd, scan.StreamEnd, scan.DocumentStart, scan.Directive) {
		d.root.val = &fnode{start: p.i, end: p.i - 1}
	} else {
		d.root.val = p.node(true, false)
	}
	for p.at(scan.DocumentEnd) {
		p.take()
	}
	if !p.at(scan.StreamEnd) {
		p.fail(p.peek(), "multiple documents are not supported")
	}
	return d
}

func (p *fparser) enter(n *fnode) (*fentry, *fentry) {
	e := &fentry{first: -1}
	n.entries = append(n.entries, e)
	prev := p.cur
	p.cur = e
	return e, prev
}

func (p *fparser) markFirst(e *fentry) {
	e.first = p.i
	p.firsts[p.i] = e
}

func (p *fparser) node(block, indentless bool) *fnode {
	n := &fnode{start: p.i}
	for p.at(scan.Anchor, scan.Tag) {
		t := p.take()
		n.props = append(n.props, p.raw(t))
		n.coreTag = n.coreTag || t.Kind == scan.Tag && t.Handle == "!!"
	}
	switch t := p.peek(); {
	case indentless && t.Kind == scan.BlockEntry:
		p.blockSeq(n, true)
	case t.Kind == scan.Alias:
		n.kind, n.tok = falias, p.take()
	case t.Kind == scan.Scalar:
		n.kind, n.tok = fscalar, p.take()
	case t.Kind == scan.FlowSequenceStart:
		p.flowColl(n, fseq, scan.FlowSequenceEnd)
	case t.Kind == scan.FlowMappingStart:
		p.flowColl(n, fmap, scan.FlowMappingEnd)
	case block && t.Kind == scan.BlockSequenceStart:
		p.blockSeq(n, false)
	case block && t.Kind == scan.BlockMappingStart:
		p.blockMap(n)
	}
	n.end = p.i - 1
	return n
}

func (p *fparser) key(e *fentry, ends ...scan.Kind) {
	explicit := !p.peek().ZeroWidth()
	if explicit {
		p.markFirst(e)
	}
	k := p.take()
	if !explicit {
		p.markFirst(e)
	}
	if p.at(ends...) {
		p.fail(k, "empty keys are not supported")
	}
	e.key = p.keyNode(k)
}

func (p *fparser) keyNode(at *scan.Token) *fnode {
	n := p.node(false, false)
	if n.kind != fscalar && n.kind != falias {
		p.fail(at, "complex keys are not supported")
	}
	return n
}

func (p *fparser) blockMap(n *fnode) {
	n.kind = fmap
	p.colls = append(p.colls, n)
	p.take()
	for !p.at(scan.BlockEnd) {
		e, prev := p.enter(n)
		if !p.at(scan.Key) {
			p.fail(p.peek(), "empty keys are not supported")
		}
		p.key(e, scan.Key, scan.Value, scan.BlockEnd)
		if p.at(scan.Value) {
			p.take()
			if !p.at(scan.Key, scan.Value, scan.BlockEnd) {
				e.val = p.node(true, true)
			}
		}
		p.cur = prev
	}
	p.take()
	n.col = p.toks[n.entries[0].first].Start.Col
}

func (p *fparser) blockSeq(n *fnode, indentless bool) {
	n.kind, n.indentless = fseq, indentless
	p.colls = append(p.colls, n)
	if !indentless {
		p.take()
	}
	for p.at(scan.BlockEntry) {
		e, prev := p.enter(n)
		p.markFirst(e)
		p.take()
		if !p.at(scan.BlockEntry, scan.BlockEnd) && !(indentless && p.at(scan.Key, scan.Value)) {
			e.val = p.node(true, false)
		}
		p.cur = prev
	}
	if !indentless {
		p.take()
	}
	n.col = p.toks[n.entries[0].first].Start.Col
}

func (p *fparser) flowColl(n *fnode, kind fkind, end scan.Kind) {
	n.kind, n.flow = kind, true
	p.colls = append(p.colls, n)
	open := p.take()
	n.col = open.Start.Col + 1
	var last *fentry
	for !p.at(end) {
		if p.at(scan.FlowEntry) {
			prev := p.cur
			if last != nil {
				p.cur = last
			}
			p.take()
			p.cur = prev
			continue
		}
		e, prev := p.enter(n)
		switch {
		case kind == fmap && p.at(scan.Key):
			p.key(e, scan.Value, scan.FlowEntry, end)
			if p.at(scan.Value) {
				p.take()
				e.val = p.node(false, false)
			}
		case kind == fmap:
			p.markFirst(e)
			e.key = p.keyNode(p.peek())
		case p.at(scan.Key):
			m := &fnode{kind: fmap, start: p.i}
			pe, _ := p.enter(m)
			p.key(pe, scan.Value, scan.FlowEntry, end)
			p.firsts[pe.first] = e
			e.first = pe.first
			if p.at(scan.Value) {
				p.take()
				pe.val = p.node(false, false)
			}
			m.end, m.col = p.i-1, p.toks[pe.first].Start.Col
			p.colls = append(p.colls, m)
			e.val = m
		default:
			p.markFirst(e)
			e.val = p.node(false, false)
		}
		p.cur = prev
		last = e
	}
	p.take()
	if len(n.entries) > 0 {
		n.col = p.toks[n.entries[0].first].Start.Col
	}
}

func fkeyName(e *fentry) string {
	if e.key == nil || e.key.tok == nil {
		return ""
	}
	return e.key.tok.Value
}

type fcomment struct {
	off, line, col int
	text           string
	inline         bool
	prev, next     int
}

func (p *fparser) lineOf(off int) int {
	return sort.Search(len(p.lineStarts), func(i int) bool { return p.lineStarts[i] > off }) - 1
}

func (p *fparser) lineText(l int) []rune {
	end := len(p.src)
	if l+1 < len(p.lineStarts) {
		end = p.lineStarts[l+1] - 1
	}
	return p.src[p.lineStarts[l]:end]
}

func blankText(r []rune) bool { return strings.TrimSpace(string(r)) == "" }

func (p *fparser) comments() []fcomment {
	var out []fcomment
	scanGap := func(from, to, prev, next int) {
		for off := from; off < to; off++ {
			if p.src[off] != '#' {
				continue
			}
			l := p.lineOf(off)
			end := off
			for end < len(p.src) && p.src[end] != '\n' {
				end++
			}
			out = append(out, fcomment{
				off: off, line: l, col: off - p.lineStarts[l], prev: prev, next: next,
				text:   strings.TrimRight(string(p.src[off:end]), " \t\r"),
				inline: !blankText(p.src[p.lineStarts[l]:off]),
			})
			off = end
		}
	}
	prevEnd, prev := 0, -1
	for i, t := range p.toks {
		if t.ZeroWidth() {
			continue
		}
		scanGap(prevEnd, t.Start.Offset, prev, i)
		prevEnd, prev = t.End.Offset, i
	}
	scanGap(prevEnd, len(p.src), prev, len(p.toks)-1)
	return out
}

func (p *fparser) occupied() []bool {
	occ := make([]bool, len(p.lineStarts))
	for _, t := range p.toks {
		if t.Kind != scan.Scalar || t.Start.Line == t.End.Line {
			continue
		}
		last := t.End.Line
		if t.Style == '|' || t.Style == '>' {
			_, first, lastContent := p.blockLines(t)
			last = lastContent
			if first > lastContent {
				continue
			}
		}
		for l := t.Start.Line + 1; l <= last && l < len(occ); l++ {
			occ[l] = true
		}
	}
	return occ
}

func (p *fparser) blockLines(t *scan.Token) (keep bool, first, last int) {
	first = t.Start.Line + 1
	end := t.End.Line
	if t.End.Col == 0 {
		end--
	}
	hdr := p.blockHeader(t)
	keep = strings.Contains(hdr, "+")
	last = end
	if !keep {
		for last >= first && len(p.lineText(last)) <= t.Indent && blankText(p.lineText(last)) {
			last--
		}
	}
	return keep, first, last
}

func (p *fparser) blockHeader(t *scan.Token) string {
	end := t.Start.Offset + 1
	for end < len(p.src) && strings.ContainsRune("0123456789+-", p.src[end]) {
		end++
	}
	return string(p.src[t.Start.Offset:end])
}

func (p *fparser) blockComment(t *scan.Token) string {
	off := t.Start.Offset + len([]rune(p.blockHeader(t)))
	for off < len(p.src) && p.src[off] == ' ' {
		off++
	}
	if off >= len(p.src) || p.src[off] != '#' {
		return ""
	}
	end := off
	for end < len(p.src) && p.src[end] != '\n' {
		end++
	}
	return strings.TrimRight(string(p.src[off:end]), " \t")
}

func (p *fparser) blanks(occ []bool, line int) int {
	n := 0
	for l := line - 1; l >= 0 && !occ[l] && blankText(p.lineText(l)); l-- {
		n++
	}
	return n
}

func (p *fparser) firstOnLine(off int) bool {
	l := p.lineOf(off)
	return blankText(p.src[p.lineStarts[l]:off])
}

func (p *fparser) attach(d *fdoc) {
	occ := p.occupied()
	for _, n := range p.colls {
		n.inline = n.kind == fmap && n.flow && n != d.root.val && len(n.entries) > 0
	}
	cs := p.comments()
	for _, c := range cs {
		for _, n := range p.colls {
			if n.inline && c.off > p.toks[n.start].Start.Offset && c.off < p.toks[n.end].End.Offset {
				n.inline = false
			}
		}
	}
	for _, n := range p.colls {
		if n.inline && !p.inlineable(n) {
			n.inline = false
		}
	}
	for _, n := range p.colls {
		for _, e := range n.entries {
			if e.first >= 0 && p.firstOnLine(p.toks[e.first].Start.Offset) {
				e.blank = p.blanks(occ, p.toks[e.first].Start.Line)
			}
		}
	}
	docStart := -1
	for i, t := range p.toks {
		if t.Kind == scan.DocumentStart {
			docStart = i
			break
		}
	}
	for _, c := range cs {
		fl := fline{blank: p.blanks(occ, c.line), text: c.text}
		if c.inline {
			if p.toks[c.prev].Kind == scan.Directive {
				continue
			}
			o := p.owner[c.prev]
			if o.comment != "" {
				o.comment += " "
			}
			o.comment += c.text
			continue
		}
		if c.prev < 0 && !d.explicit || docStart >= 0 && c.next <= docStart || p.toks[c.next].Kind == scan.Directive {
			d.pre = append(d.pre, fl)
			continue
		}
		if n := p.footOwner(c); n != nil {
			n.foot = append(n.foot, fl)
			continue
		}
		if e := p.firsts[c.next]; e != nil {
			e.head = append(e.head, fl)
			continue
		}
		if t := p.toks[c.next]; t.Kind == scan.StreamEnd || t.Kind == scan.DocumentEnd {
			d.foot = append(d.foot, fl)
			continue
		}
		o := p.owner[c.next]
		if o == nil || o == d.root {
			d.pre = append(d.pre, fl)
			continue
		}
		o.head = append(o.head, fl)
	}
	if v := d.root.val; v != nil && (v.kind == fmap || v.kind == fseq) && len(v.entries) > 0 {
		if !d.explicit {
			v.entries[0].blank = 0
		}
		v.foot = append(v.foot, d.foot...)
		d.foot = nil
	}
	if len(d.pre) > 0 {
		d.pre[0].blank = 0
	}
}

func (p *fparser) footOwner(c fcomment) *fnode {
	var chain []*fnode
	for _, n := range p.colls {
		if n.inline || len(n.entries) == 0 || c.prev < n.start || c.prev > n.end {
			continue
		}
		if c.next > n.end || n.flow && c.next == n.end {
			chain = append(chain, n)
		}
	}
	slices.SortStableFunc(chain, func(a, b *fnode) int { return cmp.Compare(b.start, a.start) })
	for _, n := range chain {
		switch {
		case n.flow && c.next == n.end:
			return n
		case n.indentless && c.col > n.col, !n.indentless && c.col >= n.col:
			return n
		}
	}
	return nil
}

func (p *fparser) inlineable(n *fnode) bool {
	for _, e := range n.entries {
		v := e.val
		switch {
		case v == nil, v.kind == fnull, v.kind == falias:
		case v.kind == fscalar:
			if v.tok.Style == '|' || v.tok.Style == '>' {
				return false
			}
		case v.kind == fmap && v.flow && len(v.entries) == 0, v.kind == fseq && len(v.entries) == 0:
		case v.kind == fmap && v.flow:
			if !v.inline || !p.inlineable(v) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

var core12 = regexp.MustCompile(`^(?:~|null|Null|NULL|true|True|TRUE|false|False|FALSE|[-+]?[0-9]+|0o[0-7]+|0x[0-9a-fA-F]+|[-+]?(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)(?:[eE][-+]?[0-9]+)?|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$`)

// fplainString reports whether both goccy and yaml.v3 (used by SOPS) read a plain scalar as a string.
func fplainString(v string) bool {
	if v == "" || core12.MatchString(v) {
		return false
	}
	if token.New(v, v, &token.Position{}).Type != token.StringType {
		return false
	}
	if _, err := strconv.ParseInt(v, 0, 64); err == nil {
		return false
	}
	_, err := strconv.ParseUint(v, 0, 64)
	return err != nil
}

func fsortPackages(root *fnode) {
	if root == nil || root.kind != fmap {
		return
	}
	for _, top := range root.entries {
		if fkeyName(top) != "packages" || top.val == nil || top.val.kind != fmap {
			continue
		}
		for _, mgr := range top.val.entries {
			if mgr.val == nil || mgr.val.kind != fmap {
				continue
			}
			for _, list := range mgr.val.entries {
				switch k := fkeyName(list); {
				case k == "install", k == "remove", k == "exclude", k == "taps" && fkeyName(mgr) == "brew":
					if list.val != nil && list.val.kind == fseq {
						fsortItems(list.val)
					}
				}
			}
		}
	}
}

func fitemName(e *fentry) string {
	v := e.val
	switch {
	case v == nil:
		return ""
	case v.kind == fscalar:
		return v.tok.Value
	case v.kind == fmap:
		for _, f := range v.entries {
			if fkeyName(f) == "name" && f.val != nil && f.val.kind == fscalar {
				return f.val.tok.Value
			}
		}
		for _, f := range v.entries {
			if f.val != nil && f.val.kind == fscalar {
				return f.val.tok.Value
			}
		}
	}
	return ""
}

func fsortItems(n *fnode) {
	slices.SortStableFunc(n.entries, func(a, b *fentry) int {
		x, y := fitemName(a), fitemName(b)
		return cmp.Or(cmp.Compare(strings.ToLower(x), strings.ToLower(y)), cmp.Compare(x, y))
	})
	for _, e := range n.entries {
		e.blank = 0
		for i := range e.head {
			e.head[i].blank = 0
		}
	}
}

type fprinter struct {
	b         strings.Builder
	fp        *fparser
	src       []rune
	styleOnly bool
}

func (p *fprinter) w(s string) { p.b.WriteString(s) }

func (p *fprinter) pad(n int) { p.w(strings.Repeat(" ", n)) }

func (p *fprinter) blanks(n int) {
	if p.b.Len() == 0 {
		return
	}
	p.w(strings.Repeat("\n", min(n, 2)))
}

// comment adds the space yamllint requires after the leading #s, except in a
// first-line shebang and in a SOPS-encrypted comment, which sops must still parse.
func (p *fprinter) comment(c string) string {
	rest := strings.TrimLeft(c, "#")
	if rest == "" || rest[0] == ' ' || rest[0] == '!' && p.b.Len() == 0 || strings.HasPrefix(c, "#ENC[") {
		return c
	}
	return c[:len(c)-len(rest)] + " " + rest
}

func (p *fprinter) lineComment(c string) {
	if c != "" {
		p.w("  " + p.comment(c))
	}
}

func (p *fprinter) lines(ls []fline, indent int) {
	for _, l := range ls {
		p.blanks(l.blank)
		p.pad(indent)
		p.w(p.comment(l.text) + "\n")
	}
}

func (p *fprinter) document(d *fdoc) {
	p.lines(d.pre, 0)
	for _, dir := range d.dirs {
		p.w(dir + "\n")
	}
	p.w("---")
	p.after(d.root, d.root.val, 0, 0)
	p.lines(d.foot, 0)
}

func (p *fprinter) props(n *fnode) string {
	if n == nil || len(n.props) == 0 {
		return ""
	}
	return strings.Join(n.props, " ")
}

func (p *fprinter) raw(t *scan.Token) string { return string(p.src[t.Start.Offset:t.End.Offset]) }

func (p *fprinter) key(k *fnode) string {
	s := p.raw(k.tok)
	// A plain "-" key is valid only right before a flow indicator.
	if k.tok.Style == '|' || k.tok.Style == '>' || s == "-" || strings.Contains(s, "\n") {
		s = Quote(k.tok.Value)
	}
	if k.kind == falias {
		s += " "
	}
	if pr := p.props(k); pr != "" {
		s = pr + " " + s
	}
	return s
}

func (p *fprinter) scalar(n *fnode) string {
	t := n.tok
	raw := p.raw(t)
	switch {
	case n.kind == falias:
		return raw
	case n.coreTag && !strings.Contains(raw, "\n"):
		return raw
	case t.Style == 0 && !fplainString(t.Value) && !strings.Contains(raw, "\n"):
		if b := strings.ToLower(raw); !p.styleOnly && (b == "true" || b == "false") {
			return b
		}
		return raw
	case t.Style == '"' && !strings.Contains(raw, "\n"):
		return raw
	}
	return Quote(t.Value)
}

func (p *fprinter) withProps(n *fnode, s string) string {
	if pr := p.props(n); pr != "" {
		if s == "" {
			return pr
		}
		return pr + " " + s
	}
	return s
}

func (p *fprinter) inlineMap(n *fnode) string {
	parts := make([]string, 0, len(n.entries))
	for _, e := range n.entries {
		s := p.key(e.key)
		if e.val != nil {
			s += ":"
			if v := p.flowValue(e.val); v != "" {
				s += " " + v
			}
		}
		parts = append(parts, s)
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func (p *fprinter) flowValue(v *fnode) string {
	switch {
	case v.kind == fnull:
		return p.props(v)
	case v.kind == fmap && len(v.entries) == 0:
		return p.withProps(v, "{}")
	case v.kind == fseq && len(v.entries) == 0:
		return p.withProps(v, "[]")
	case v.kind == fmap:
		return p.withProps(v, p.inlineMap(v))
	}
	return p.withProps(v, p.scalar(v))
}

func (p *fprinter) after(e *fentry, v *fnode, col, child int) {
	switch {
	case v == nil || v.kind == fnull:
		if s := p.props(v); s != "" {
			p.w(" " + s)
		}
		p.lineComment(e.comment)
		p.w("\n")
	case p.literal(v):
		p.block(e, v, col+2)
	case v.kind == fscalar || v.kind == falias || v.inline || len(v.entries) == 0:
		p.w(" " + p.flowValue(v))
		c := e.comment
		if v.kind == fscalar && (v.tok.Style == '|' || v.tok.Style == '>') {
			c = strings.TrimSpace(p.fp.blockComment(v.tok) + " " + c)
		}
		p.lineComment(c)
		p.w("\n")
	default:
		if s := p.props(v); s != "" {
			p.w(" " + s)
		}
		p.lineComment(e.comment)
		p.w("\n")
		p.collection(v, child)
	}
}

// literal reports whether a block scalar can stay a block without breaking trailing-spaces or empty-lines.
func (p *fprinter) literal(v *fnode) bool {
	if v == nil || v.kind != fscalar || v.tok.Style != '|' && v.tok.Style != '>' {
		return false
	}
	keep, first, last := p.fp.blockLines(v.tok)
	if keep && strings.HasSuffix(v.tok.Value, "\n\n") {
		return false
	}
	for l := first; l <= last; l++ {
		line := string(p.fp.lineText(l))
		if len(line) > v.tok.Indent && strings.TrimRight(line, " \t") != line {
			return false
		}
	}
	return true
}

func (p *fprinter) collection(n *fnode, indent int) {
	for _, e := range n.entries {
		p.lines(e.head, indent)
		p.blanks(e.blank)
		p.pad(indent)
		p.entry(n, e, indent)
	}
	p.lines(n.foot, indent)
}

func (p *fprinter) entry(n *fnode, e *fentry, indent int) {
	if n.kind == fmap {
		p.w(p.key(e.key) + ":")
		p.after(e, e.val, indent, indent+2)
		return
	}
	p.w("-")
	v := e.val
	if v == nil || len(v.props) > 0 || e.comment != "" || v.inline || v.kind != fmap && v.kind != fseq ||
		len(v.entries) == 0 || len(v.entries[0].head) > 0 {
		p.after(e, v, indent, indent+2)
		return
	}
	p.w(" ")
	first := v.entries[0]
	p.entry(v, first, indent+2)
	rest := *v
	rest.entries = v.entries[1:]
	p.collection(&rest, indent+2)
}

func (p *fprinter) block(e *fentry, v *fnode, indent int) {
	fp := p.fp
	t := v.tok
	hdr := fp.blockHeader(t)
	if strings.ContainsAny(hdr, "123456789") {
		hdr = strings.Map(func(r rune) rune {
			if r >= '1' && r <= '9' {
				return '2'
			}
			return r
		}, hdr)
	}
	p.w(" " + p.withProps(v, hdr))
	c := fp.blockComment(t)
	if e.comment != "" {
		c = strings.TrimSpace(c + " " + e.comment)
	}
	p.lineComment(c)
	p.w("\n")
	_, first, last := fp.blockLines(t)
	for l := first; l <= last; l++ {
		line := fp.lineText(l)
		if len(line) <= t.Indent && blankText(line) {
			p.w("\n")
			continue
		}
		p.pad(indent)
		p.w(string(line[min(t.Indent, len(line)):]) + "\n")
	}
}
