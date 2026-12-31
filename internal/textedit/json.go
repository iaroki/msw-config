package textedit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"msw/internal/ytree"
)

type jnode struct {
	kind    byte
	start   int
	end     int
	parent  *jnode
	members []*jmember
	items   []*jnode
}

type jmember struct {
	key      string
	keyStart int
	val      *jnode
	comma    int
}

type jsonDoc struct {
	s        string
	eol      string
	unit     string
	trailing bool
	root     *jnode
}

func parseJSON(s string) (*jsonDoc, error) {
	d := &jsonDoc{s: s}
	if err := d.scan(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *jsonDoc) Bytes() []byte { return []byte(d.s) }

func (d *jsonDoc) scan() error {
	d.eol = eolOf(d.s)
	d.root, d.trailing = nil, false
	p := &jparser{s: d.s}
	if err := p.space(); err != nil {
		return err
	}
	if p.i < len(p.s) {
		if p.s[p.i] != '{' {
			return errors.New("json: root must be an object")
		}
		root, err := p.value()
		if err != nil {
			return err
		}
		if err := p.space(); err != nil {
			return err
		}
		if p.i != len(p.s) {
			return p.errorf("unexpected content after the root object")
		}
		d.root, d.trailing = root, p.trailing
	}
	d.unit = d.detectUnit()
	return nil
}

func (d *jsonDoc) detectUnit() string {
	if d.root != nil && len(d.root.members) > 0 {
		m := d.root.members[0]
		if d.firstOnLine(m.keyStart) {
			ind, base := d.lineIndent(m.keyStart), d.lineIndent(d.root.start)
			if len(ind) > len(base) && strings.HasPrefix(ind, base) {
				return ind[len(base):]
			}
		}
	}
	if strings.HasPrefix(d.s, "\t") || strings.Contains(d.s, "\n\t") {
		return "\t"
	}
	return "  "
}

func (d *jsonDoc) lineStart(off int) int { return strings.LastIndexByte(d.s[:off], '\n') + 1 }

func (d *jsonDoc) lineIndent(off int) string {
	ls := d.lineStart(off)
	j := skipBlanks(d.s, ls)
	return d.s[ls:min(j, off)]
}

func (d *jsonDoc) firstOnLine(off int) bool {
	return strings.Trim(d.s[d.lineStart(off):off], " \t") == ""
}

func lastMember(obj *jnode, key string) (int, *jmember) {
	for i := len(obj.members) - 1; i >= 0; i-- {
		if obj.members[i].key == key {
			return i, obj.members[i]
		}
	}
	return -1, nil
}

func (d *jsonDoc) lookup(path []string) (*jnode, int) {
	if d.root == nil || len(path) == 0 {
		return nil, -1
	}
	obj := d.root
	for i, seg := range path {
		idx, m := lastMember(obj, seg)
		if m == nil {
			return nil, -1
		}
		if i == len(path)-1 {
			return obj, idx
		}
		if m.val.kind != '{' {
			return nil, -1
		}
		obj = m.val
	}
	return nil, -1
}

func (d *jsonDoc) Get(path []string) (string, bool) {
	obj, i := d.lookup(path)
	if obj == nil {
		return "", false
	}
	v := obj.members[i].val
	out, err := compactJSON(d.s[v.start:v.end])
	return out, err == nil
}

func nest(path []string, v *ytree.Node) *ytree.Node {
	if len(path) == 0 {
		return v
	}
	m := ytree.NewMap()
	m.Entries = []*ytree.Entry{{Key: path[0], Value: nest(path[1:], v)}}
	return m
}

func (d *jsonDoc) Set(path []string, v *ytree.Node) error {
	if len(path) == 0 {
		return errors.New("json: empty path")
	}
	if err := encodeJSON(io.Discard, v, "", jsonStyle{mode: jsonCompact}); err != nil {
		return fmt.Errorf("%s: %w", pathText(path), err)
	}
	if d.root == nil {
		return d.createRoot(path, v)
	}
	obj := d.root
	for i, seg := range path {
		_, m := lastMember(obj, seg)
		if m == nil {
			return d.insert(obj, seg, nest(path[i+1:], v))
		}
		if i < len(path)-1 {
			if m.val.kind != '{' {
				return fmt.Errorf("json: %s is not an object", pathText(path[:i+1]))
			}
			obj = m.val
			continue
		}
		if jsonEqual(d.s[m.val.start:m.val.end], v) {
			return nil
		}
		text, err := d.render(v, d.lineIndent(m.keyStart), d.singleLine(obj))
		if err != nil {
			return err
		}
		d.s = d.s[:m.val.start] + text + d.s[m.val.end:]
	}
	return d.scan()
}

func (d *jsonDoc) singleLine(n *jnode) bool { return !strings.Contains(d.s[n.start:n.end], "\n") }

func (d *jsonDoc) createRoot(path []string, v *ytree.Node) error {
	text, err := d.render(nest(path, v), "", false)
	if err != nil {
		return err
	}
	if strings.TrimSpace(d.s) == "" {
		d.s = text + d.eol
	} else {
		if !strings.HasSuffix(d.s, "\n") {
			d.s += d.eol
		}
		d.s += text + d.eol
	}
	return d.scan()
}

func (d *jsonDoc) insert(obj *jnode, key string, v *ytree.Node) error {
	k := quoteJSON(key)
	if len(obj.members) == 0 && obj.parent != nil && d.singleLine(obj.parent) {
		val, err := d.render(v, "", true)
		if err != nil {
			return err
		}
		d.s = d.s[:obj.start+1] + k + ": " + val + d.s[obj.end-1:]
		return d.scan()
	}
	if len(obj.members) == 0 {
		base := d.lineIndent(obj.start)
		val, err := d.render(v, base+d.unit, false)
		if err != nil {
			return err
		}
		member := base + d.unit + k + ": " + val
		if d.trailing {
			member += ","
		}
		open := obj.start + 1
		if strings.TrimSpace(d.s[open:obj.end-1]) == "" {
			d.s = d.s[:open] + d.eol + member + d.eol + base + d.s[obj.end-1:]
		} else {
			d.s = d.s[:open] + d.eol + member + d.s[open:]
		}
		return d.scan()
	}
	last := obj.members[len(obj.members)-1]
	if d.singleLine(obj) {
		val, err := d.render(v, "", true)
		if err != nil {
			return err
		}
		at, text := last.val.end, ", "+k+": "+val
		if last.comma >= 0 {
			at, text = last.comma+1, " "+k+": "+val+","
		}
		d.s = d.s[:at] + text + d.s[at:]
		return d.scan()
	}
	ind := d.lineIndent(last.keyStart)
	val, err := d.render(v, ind, false)
	if err != nil {
		return err
	}
	member := ind + k + ": " + val
	after := last.val.end
	if last.comma >= 0 {
		after = last.comma + 1
		member += ","
	}
	if next, ok := lineRest(d.s, after); ok {
		d.s = d.s[:next] + member + d.eol + d.s[next:]
	} else {
		d.s = d.s[:after] + d.eol + member + d.s[after:]
	}
	if last.comma < 0 {
		d.s = d.s[:last.val.end] + "," + d.s[last.val.end:]
	}
	return d.scan()
}

func lineRest(s string, i int) (int, bool) {
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\r':
			i++
		case s[i] == '\n':
			return i + 1, true
		case strings.HasPrefix(s[i:], "//"):
			j := strings.IndexByte(s[i:], '\n')
			if j < 0 {
				return len(s), true
			}
			i += j
		case strings.HasPrefix(s[i:], "/*"):
			j := strings.Index(s[i:], "*/")
			if j < 0 || strings.Contains(s[i:i+j], "\n") {
				return i, false
			}
			i += j + 2
		default:
			return i, false
		}
	}
	return len(s), true
}

func (d *jsonDoc) Unset(path []string) error {
	for {
		obj, i := d.lookup(path)
		if obj == nil {
			return nil
		}
		d.remove(obj, i)
		if err := d.scan(); err != nil {
			return err
		}
	}
}

type span struct{ from, to int }

func (d *jsonDoc) remove(obj *jnode, idx int) {
	m := obj.members[idx]
	n := len(obj.members)
	after := m.val.end
	if m.comma >= 0 {
		after = m.comma + 1
	}
	var cuts []span
	if e, ok := lineRest(d.s, after); ok && d.firstOnLine(m.keyStart) {
		cuts = append(cuts, span{d.lineStart(m.keyStart), e})
		if idx == n-1 && idx > 0 && m.comma < 0 {
			p := obj.members[idx-1]
			cuts = append(cuts, span{p.comma, p.comma + 1})
		}
	} else {
		switch {
		case idx < n-1:
			cuts = append(cuts, span{m.keyStart, obj.members[idx+1].keyStart})
		case idx > 0 && m.comma >= 0:
			cuts = append(cuts, span{obj.members[idx-1].comma + 1, after})
		case idx > 0:
			cuts = append(cuts, span{obj.members[idx-1].val.end, after})
		default:
			cuts = append(cuts, span{m.keyStart, after})
		}
	}
	slices.SortFunc(cuts, func(a, b span) int { return b.from - a.from })
	for _, c := range cuts {
		d.s = d.s[:c.from] + d.s[c.to:]
	}
}

type jparser struct {
	s        string
	i        int
	trailing bool
}

func (p *jparser) errorf(format string, args ...any) error {
	return fmt.Errorf("json: line %d: %s", strings.Count(p.s[:min(p.i, len(p.s))], "\n")+1, fmt.Sprintf(format, args...))
}

func (p *jparser) space() error {
	if p.i == 0 && strings.HasPrefix(p.s, "\ufeff") {
		p.i = 3
	}
	for p.i < len(p.s) {
		switch {
		case strings.IndexByte(" \t\r\n", p.s[p.i]) >= 0:
			p.i++
		case strings.HasPrefix(p.s[p.i:], "//"):
			if j := strings.IndexByte(p.s[p.i:], '\n'); j >= 0 {
				p.i += j
			} else {
				p.i = len(p.s)
			}
		case strings.HasPrefix(p.s[p.i:], "/*"):
			j := strings.Index(p.s[p.i+2:], "*/")
			if j < 0 {
				return p.errorf("unterminated comment")
			}
			p.i += j + 4
		default:
			return nil
		}
	}
	return nil
}

var jsonNumberRe = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

func (p *jparser) value() (*jnode, error) {
	if p.i >= len(p.s) {
		return nil, p.errorf("unexpected end of input")
	}
	start := p.i
	switch c := p.s[p.i]; c {
	case '{':
		return p.object()
	case '[':
		return p.array()
	case '"':
		end, err := p.str()
		if err != nil {
			return nil, err
		}
		p.i = end
		return &jnode{start: start, end: end}, nil
	}
	j := p.i
	for j < len(p.s) && (isBareKey(p.s[j]) || p.s[j] == '+' || p.s[j] == '.') {
		j++
	}
	tok := p.s[p.i:j]
	if tok != "true" && tok != "false" && tok != "null" && !jsonNumberRe.MatchString(tok) {
		return nil, p.errorf("invalid value %q", p.s[p.i:max(j, min(p.i+1, len(p.s)))])
	}
	p.i = j
	return &jnode{start: start, end: j}, nil
}

func (p *jparser) str() (int, error) {
	for j := p.i + 1; j < len(p.s); j++ {
		switch p.s[j] {
		case '\\':
			j++
		case '"':
			return j + 1, nil
		case '\n':
			return 0, p.errorf("unterminated string")
		}
	}
	return 0, p.errorf("unterminated string")
}

func (p *jparser) object() (*jnode, error) {
	n := &jnode{kind: '{', start: p.i}
	p.i++
	for {
		if err := p.space(); err != nil {
			return nil, err
		}
		if p.i >= len(p.s) {
			return nil, p.errorf("unterminated object")
		}
		if p.s[p.i] == '}' {
			p.i++
			n.end = p.i
			return n, nil
		}
		if p.s[p.i] != '"' {
			return nil, p.errorf("expected a member name")
		}
		ks := p.i
		ke, err := p.str()
		if err != nil {
			return nil, err
		}
		var key string
		if err := json.Unmarshal([]byte(p.s[ks:ke]), &key); err != nil {
			return nil, p.errorf("invalid member name %s", p.s[ks:ke])
		}
		p.i = ke
		if err := p.space(); err != nil {
			return nil, err
		}
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return nil, p.errorf("expected : after %s", p.s[ks:ke])
		}
		p.i++
		if err := p.space(); err != nil {
			return nil, err
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		v.parent = n
		m := &jmember{key: key, keyStart: ks, val: v, comma: -1}
		n.members = append(n.members, m)
		if err := p.space(); err != nil {
			return nil, err
		}
		if p.i < len(p.s) && p.s[p.i] == ',' {
			m.comma = p.i
			p.i++
			if err := p.space(); err != nil {
				return nil, err
			}
			if p.i < len(p.s) && p.s[p.i] == '}' {
				p.trailing = true
			}
			continue
		}
		if p.i >= len(p.s) || p.s[p.i] != '}' {
			return nil, p.errorf("expected , or }")
		}
	}
}

func (p *jparser) array() (*jnode, error) {
	n := &jnode{kind: '[', start: p.i}
	p.i++
	for {
		if err := p.space(); err != nil {
			return nil, err
		}
		if p.i >= len(p.s) {
			return nil, p.errorf("unterminated array")
		}
		if p.s[p.i] == ']' {
			p.i++
			n.end = p.i
			return n, nil
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		v.parent = n
		n.items = append(n.items, v)
		if err := p.space(); err != nil {
			return nil, err
		}
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			if err := p.space(); err != nil {
				return nil, err
			}
			if p.i < len(p.s) && p.s[p.i] == ']' {
				p.trailing = true
			}
			continue
		}
		if p.i >= len(p.s) || p.s[p.i] != ']' {
			return nil, p.errorf("expected , or ]")
		}
	}
}

func skipJSONSpace(s string, i int) int {
	p := &jparser{s: s, i: i}
	_ = p.space()
	return p.i
}

func stripJSONC(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '"':
			j := i + 1
			for j < len(s) && s[j] != '"' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j+1, len(s))
			b.WriteString(s[i:j])
			i = j
		case strings.HasPrefix(s[i:], "//") || strings.HasPrefix(s[i:], "/*"):
			b.WriteByte(' ')
			i = skipJSONSpace(s, i)
		case c == ',':
			if k := skipJSONSpace(s, i+1); k < len(s) && (s[k] == ']' || s[k] == '}') {
				i++
				continue
			}
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func compactJSON(s string) (string, error) {
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(stripJSONC(s))); err != nil {
		return "", err
	}
	return b.String(), nil
}

const (
	jsonPretty = iota
	jsonInline
	jsonCompact
)

type jsonStyle struct {
	unit, eol string
	mode      int
}

func (d *jsonDoc) render(v *ytree.Node, indent string, inline bool) (string, error) {
	st := jsonStyle{unit: d.unit, eol: d.eol, mode: jsonPretty}
	if inline {
		st.mode = jsonInline
	}
	var b strings.Builder
	if err := encodeJSON(&b, v, indent, st); err != nil {
		return "", err
	}
	return b.String(), nil
}

func encodeJSON(w io.Writer, v *ytree.Node, indent string, st jsonStyle) error {
	var err error
	put := func(s string) {
		if err == nil {
			_, err = io.WriteString(w, s)
		}
	}
	sep, colon := ",", ":"
	switch st.mode {
	case jsonInline:
		sep, colon = ", ", ": "
	case jsonPretty:
		colon = ": "
	}
	group := func(open, closer string, n int, each func(i int, indent string) error) error {
		if n == 0 {
			put(open + closer)
			return err
		}
		put(open)
		inner := indent + st.unit
		for i := range n {
			if i > 0 {
				put(sep)
			}
			if st.mode == jsonPretty {
				put(st.eol + inner)
			}
			if e := each(i, inner); e != nil {
				return e
			}
		}
		if st.mode == jsonPretty {
			put(st.eol + indent)
		}
		put(closer)
		return err
	}
	switch {
	case v.IsNull():
		put("null")
	case v.IsMap():
		return group("{", "}", len(v.Entries), func(i int, inner string) error {
			e := v.Entries[i]
			put(quoteJSON(e.Key) + colon)
			if err := encodeJSON(w, e.Value, inner, st); err != nil {
				return fmt.Errorf("%s: %w", e.Key, err)
			}
			return nil
		})
	case v.IsSeq():
		return group("[", "]", len(v.Items), func(i int, inner string) error {
			return encodeJSON(w, v.Items[i], inner, st)
		})
	default:
		s, e := jsonScalar(v)
		if e != nil {
			return e
		}
		put(s)
	}
	return err
}

func jsonScalar(v *ytree.Node) (string, error) {
	switch v.Type {
	case ytree.BoolType:
		return v.Value, nil
	case ytree.IntType:
		if !jsonNumberRe.MatchString(v.Value) {
			return "", fmt.Errorf("invalid JSON number %q", v.Value)
		}
		return v.Value, nil
	case ytree.FloatType:
		if jsonNumberRe.MatchString(v.Value) {
			return v.Value, nil
		}
		f, err := strconv.ParseFloat(strings.TrimPrefix(v.Value, "+"), 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return "", fmt.Errorf("%s cannot be written as JSON", v.Value)
		}
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	}
	return quoteJSON(v.Value), nil
}

func quoteJSON(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func jsonEqual(raw string, v *ytree.Node) bool {
	dec := json.NewDecoder(strings.NewReader(stripJSONC(raw)))
	dec.UseNumber()
	var got any
	if err := dec.Decode(&got); err != nil {
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	want, ok := jsonPlain(v)
	return ok && jsonSame(got, want)
}

func jsonPlain(v *ytree.Node) (any, bool) {
	switch {
	case v.IsNull():
		return nil, true
	case v.IsMap():
		m := make(map[string]any, len(v.Entries))
		for _, e := range v.Entries {
			x, ok := jsonPlain(e.Value)
			if !ok {
				return nil, false
			}
			m[e.Key] = x
		}
		return m, true
	case v.IsSeq():
		out := make([]any, len(v.Items))
		for i, it := range v.Items {
			x, ok := jsonPlain(it)
			if !ok {
				return nil, false
			}
			out[i] = x
		}
		return out, true
	}
	switch v.Type {
	case ytree.BoolType:
		return v.Value == "true", true
	case ytree.IntType, ytree.FloatType:
		s, err := jsonScalar(v)
		return json.Number(s), err == nil
	}
	return v.Value, true
}

func jsonSame(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		if xi, err := x.Int64(); err == nil {
			if yi, err := y.Int64(); err == nil {
				return xi == yi
			}
		}
		xf, e1 := x.Float64()
		yf, e2 := y.Float64()
		return e1 == nil && e2 == nil && xf == yf
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonSame(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			yv, ok := y[k]
			if !ok || !jsonSame(xv, yv) {
				return false
			}
		}
		return true
	}
	return a == b
}
