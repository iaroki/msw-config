package textedit

import (
	"fmt"
	"regexp"
	"strings"

	"msw/internal/ytree"
)

type lineDoc struct {
	f      Format
	o      Options
	ls     []row
	eol    string
	ws     bool
	sep    string
	before *regexp.Regexp
}

type style struct{ indent, pre, sep, post string }

func (s style) line(key, val string) string { return s.indent + key + s.pre + s.sep + s.post + val }

type keyLine struct {
	style
	key, value string
}

type region struct {
	start, end int
	header     bool
}

func parseLineDoc(f Format, s string, o Options) (*lineDoc, error) {
	d := &lineDoc{f: f, o: o, ls: splitLines(s), eol: eolOf(s)}
	switch o.Occurrence {
	case "", "first", "last":
	default:
		return nil, fmt.Errorf("occurrence must be first or last, got %q", o.Occurrence)
	}
	if f != KV {
		return d, nil
	}
	if d.o.Separator == "" {
		d.o.Separator = "="
	}
	d.sep = strings.TrimSpace(d.o.Separator)
	d.ws = d.sep == ""
	if o.InsertBefore != "" {
		re, err := regexp.Compile(o.InsertBefore)
		if err != nil {
			return nil, fmt.Errorf("insert_before: %w", err)
		}
		d.before = re
	}
	return d, nil
}

func (d *lineDoc) Bytes() []byte { return []byte(joinLines(d.ls)) }

func (d *lineDoc) parseKey(text string) (keyLine, bool) {
	body := strings.TrimLeft(text, " \t")
	if body == "" || body[0] == '#' || body[0] == ';' || d.f == INI && body[0] == '[' {
		return keyLine{}, false
	}
	var i, n int
	switch {
	case d.f == INI:
		i, n = strings.IndexAny(body, "=:"), 1
	case d.ws:
		i = strings.IndexAny(body, " \t")
		if i >= 0 {
			n = len(body[i:]) - len(strings.TrimLeft(body[i:], " \t"))
		}
	default:
		i, n = strings.Index(body, d.sep), len(d.sep)
	}
	if i <= 0 {
		return keyLine{}, false
	}
	key := strings.TrimRight(body[:i], " \t")
	if key == "" {
		return keyLine{}, false
	}
	rest := body[i+n:]
	val := strings.TrimLeft(rest, " \t")
	return keyLine{
		style: style{
			indent: text[:len(text)-len(body)],
			pre:    body[len(key):i],
			sep:    body[i : i+n],
			post:   rest[:len(rest)-len(val)],
		},
		key:   key,
		value: strings.TrimRight(val, " \t"),
	}, true
}

func sectionName(t string) (string, bool) {
	t = strings.TrimSpace(t)
	if !strings.HasPrefix(t, "[") {
		return "", false
	}
	j := strings.IndexByte(t, ']')
	if j < 0 {
		return "", false
	}
	if rest := strings.TrimSpace(t[j+1:]); rest != "" && rest[0] != '#' && rest[0] != ';' {
		return "", false
	}
	return strings.TrimSpace(t[1:j]), true
}

func (d *lineDoc) keyEq(a, b string) bool {
	if d.o.IgnoreCase {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func (d *lineDoc) regions(path []string) ([]region, string, error) {
	if d.f == KV {
		if len(path) != 1 {
			return nil, "", fmt.Errorf("kv: path must be a single key, got %q", pathText(path))
		}
		end := len(d.ls)
		if d.before != nil {
			for i, l := range d.ls {
				if d.before.MatchString(l.text) {
					end = i
					break
				}
			}
		}
		return []region{{0, end, end < len(d.ls)}}, path[0], nil
	}
	var headers []int
	var names []string
	for i, l := range d.ls {
		if name, ok := sectionName(l.text); ok {
			headers = append(headers, i)
			names = append(names, name)
		}
	}
	headers = append(headers, len(d.ls))
	switch len(path) {
	case 1:
		return []region{{0, headers[0], len(names) > 0}}, path[0], nil
	case 2:
		var rs []region
		for i, name := range names {
			if name == path[0] {
				rs = append(rs, region{headers[i] + 1, headers[i+1], i+1 < len(names)})
			}
		}
		return rs, path[1], nil
	}
	return nil, "", fmt.Errorf("ini: path must be [section, key] or [key], got %q", pathText(path))
}

func (d *lineDoc) find(rs []region, key string) []int {
	var out []int
	for _, r := range rs {
		for i := r.start; i < r.end; i++ {
			if kl, ok := d.parseKey(d.ls[i].text); ok && d.keyEq(kl.key, key) {
				out = append(out, i)
			}
		}
	}
	return out
}

func (d *lineDoc) pick(idx []int) int {
	if d.f == KV && d.o.Occurrence == "first" {
		return idx[0]
	}
	return idx[len(idx)-1]
}

func (d *lineDoc) Get(path []string) (string, bool) {
	rs, key, err := d.regions(path)
	if err != nil {
		return "", false
	}
	idx := d.find(rs, key)
	if len(idx) == 0 {
		return "", false
	}
	kl, _ := d.parseKey(d.ls[d.pick(idx)].text)
	return kl.value, true
}

func (d *lineDoc) Set(path []string, v *ytree.Node) error {
	val, err := renderScalar(v)
	if err != nil {
		return fmt.Errorf("%s: %w", pathText(path), err)
	}
	rs, key, err := d.regions(path)
	if err != nil {
		return err
	}
	if idx := d.find(rs, key); len(idx) > 0 {
		i := d.pick(idx)
		kl, _ := d.parseKey(d.ls[i].text)
		if kl.value == val {
			return nil
		}
		st := kl.style
		if kl.value == "" && st.post == "" && !d.ws {
			st.post = st.pre
		}
		d.ls[i].text = st.line(kl.key, val)
		return nil
	}
	if len(rs) == 0 {
		var texts []string
		if n := len(d.ls); n > 0 && !isBlank(d.ls[n-1].text) {
			texts = append(texts, "")
		}
		st := d.styleNear(nil, len(d.ls))
		texts = append(texts, "["+path[0]+"]", st.line(key, val))
		d.ls = insertLines(d.ls, len(d.ls), d.eol, texts...)
		return nil
	}
	at, st := d.insertPoint(rs, key)
	d.ls = insertLines(d.ls, at, d.eol, st.line(key, val))
	return nil
}

func (d *lineDoc) Unset(path []string) error {
	rs, key, err := d.regions(path)
	if err != nil {
		return err
	}
	idx := d.find(rs, key)
	if len(idx) == 0 {
		return nil
	}
	drop := map[int]bool{}
	for _, i := range idx {
		drop[i] = true
	}
	d.ls = deleteLines(d.ls, func(i int) bool { return drop[i] })
	return nil
}

func (d *lineDoc) defaultRe(key string) *regexp.Regexp {
	sep := `[=:]`
	if d.f == KV {
		sep = regexp.QuoteMeta(d.sep)
		if d.ws {
			sep = `\s`
		}
	}
	flags := ""
	if d.o.IgnoreCase {
		flags = "(?i)"
	}
	return regexp.MustCompile(flags + `^\s*[#;]\s*` + regexp.QuoteMeta(key) + `\s*(=|` + sep + `|\s)`)
}

func (d *lineDoc) insertPoint(rs []region, key string) (int, style) {
	re := d.defaultRe(key)
	first := d.f == KV && d.o.Occurrence == "first"
	hit := -1
scan:
	for _, r := range rs {
		for i := r.start; i < r.end; i++ {
			if re.MatchString(d.ls[i].text) {
				hit = i
				if first {
					break scan
				}
			}
		}
	}
	if hit >= 0 {
		if st, ok := d.commentStyle(d.ls[hit].text, false); ok {
			return hit + 1, st
		}
		return hit + 1, d.styleNear(rs, hit+1)
	}
	r := rs[len(rs)-1]
	at := endOfRegion(d.ls, r.start, r.end, r.header)
	return at, d.styleNear(rs, at)
}

// endOfRegion skips trailing blank lines, and comments glued to a following header or insert_before line.
func endOfRegion(ls []row, start, end int, header bool) int {
	i := end
	if header {
		for i > start && isComment(ls[i-1].text) {
			i--
		}
	}
	for i > start && isBlank(ls[i-1].text) {
		i--
	}
	return i
}

func (d *lineDoc) commentStyle(text string, tight bool) (style, bool) {
	body := strings.TrimLeft(text, " \t")
	indent := text[:len(text)-len(body)]
	body = strings.TrimLeft(body, "#;")
	rest := strings.TrimLeft(body, " \t")
	if tight && rest != body {
		return style{}, false
	}
	kl, ok := d.parseKey(rest)
	if !ok || tight && d.f == INI && kl.sep != "=" {
		return style{}, false
	}
	kl.indent = indent
	return kl.style, true
}

func (d *lineDoc) styleNear(rs []region, at int) style {
	for _, r := range rs {
		if at < r.start || at > r.end {
			continue
		}
		for _, commented := range []bool{false, true} {
			for _, i := range nearOrder(r.start, r.end, at) {
				if st, ok := d.lineStyle(d.ls[i].text, commented); ok {
					return st
				}
			}
		}
	}
	if d.f == INI {
		for _, i := range nearOrder(0, len(d.ls), at) {
			if st, ok := d.lineStyle(d.ls[i].text, false); ok {
				return st
			}
		}
		return style{pre: " ", sep: "=", post: " "}
	}
	return style{sep: d.o.Separator}
}

func (d *lineDoc) lineStyle(text string, commented bool) (style, bool) {
	if commented {
		if !isComment(text) {
			return style{}, false
		}
		return d.commentStyle(text, true)
	}
	kl, ok := d.parseKey(text)
	return kl.style, ok
}

func nearOrder(start, end, at int) []int {
	var out []int
	for i := min(at, end) - 1; i >= start; i-- {
		out = append(out, i)
	}
	for i := max(at, start); i < end; i++ {
		out = append(out, i)
	}
	return out
}
