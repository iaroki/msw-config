package textedit

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"msw/internal/ytree"
)

type tomlKind int

const (
	tomlLine tomlKind = iota
	tomlTable
	tomlArrayTable
	tomlKV
)

type tomlStmt struct {
	kind       tomlKind
	start, end int
	path       []string
	key        []string
	table      []string
	vs, ve     int
	style      style
}

type tomlDoc struct {
	s     string
	eol   string
	stmts []tomlStmt
}

func parseTOML(s string) (*tomlDoc, error) {
	d := &tomlDoc{s: s}
	if err := d.scan(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *tomlDoc) Bytes() []byte { return []byte(d.s) }

func (d *tomlDoc) errAt(i int, format string, args ...any) error {
	return fmt.Errorf("toml: line %d: %s", strings.Count(d.s[:i], "\n")+1, fmt.Sprintf(format, args...))
}

func skipBlanks(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

func (d *tomlDoc) scan() error {
	s := d.s
	d.eol = eolOf(s)
	d.stmts = d.stmts[:0]
	var table []string
	for i := 0; i < len(s); {
		st := tomlStmt{start: i}
		j := skipBlanks(s, i)
		switch {
		case j >= len(s) || s[j] == '\n' || s[j] == '\r' || s[j] == '#':
		case s[j] == '[':
			closer := "]"
			st.kind = tomlTable
			if strings.HasPrefix(s[j:], "[[") {
				closer = "]]"
				st.kind = tomlArrayTable
			}
			segs, k, err := parseTOMLKey(s, j+len(closer))
			if err != nil {
				return d.errAt(j, "%v", err)
			}
			k = skipBlanks(s, k)
			if !strings.HasPrefix(s[k:], closer) {
				return d.errAt(j, "unterminated table header")
			}
			st.path = segs
			table = segs
			j = k + len(closer)
		default:
			segs, k, err := parseTOMLKey(s, j)
			if err != nil {
				return d.errAt(j, "%v", err)
			}
			k2 := skipBlanks(s, k)
			if k2 >= len(s) || s[k2] != '=' {
				return d.errAt(j, "expected = after key")
			}
			k3 := skipBlanks(s, k2+1)
			ve, err := scanTOMLValue(s, k3)
			if err != nil {
				return d.errAt(k3, "%v", err)
			}
			if ve == k3 {
				return d.errAt(k3, "missing value")
			}
			st.kind = tomlKV
			st.key = segs
			st.table = table
			st.path = append(append([]string(nil), table...), segs...)
			st.vs, st.ve = k3, ve
			st.style = style{indent: s[i:j], pre: s[k:k2], sep: "=", post: s[k2+1 : k3]}
			j = ve
		}
		j = skipBlanks(s, j)
		if j < len(s) && s[j] == '#' {
			j = lineEnd(s, j)
		}
		if strings.HasPrefix(s[j:], "\r\n") {
			j++
		}
		if j < len(s) && s[j] != '\n' {
			return d.errAt(j, "unexpected %q", s[j:lineEnd(s, j)])
		}
		if j < len(s) {
			j++
		}
		st.end = j
		d.stmts = append(d.stmts, st)
		i = j
	}
	return nil
}

func lineEnd(s string, i int) int {
	if k := strings.IndexByte(s[i:], '\n'); k >= 0 {
		if k > 0 && s[i+k-1] == '\r' {
			return i + k - 1
		}
		return i + k
	}
	return len(s)
}

func isBareKey(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c >= 0x80
}

func parseTOMLKey(s string, i int) ([]string, int, error) {
	var segs []string
	for {
		i = skipBlanks(s, i)
		if i >= len(s) {
			return nil, i, errors.New("missing key")
		}
		switch s[i] {
		case '"', '\'':
			j, err := skipTOMLString(s, i)
			if err != nil {
				return nil, i, err
			}
			seg := s[i+1 : j-1]
			if s[i] == '"' {
				if seg, err = unescapeTOML(seg, false); err != nil {
					return nil, i, err
				}
			}
			segs = append(segs, seg)
			i = j
		default:
			j := i
			for j < len(s) && isBareKey(s[j]) {
				j++
			}
			if j == i {
				return nil, i, fmt.Errorf("invalid key character %q", s[i])
			}
			segs = append(segs, s[i:j])
			i = j
		}
		if k := skipBlanks(s, i); k < len(s) && s[k] == '.' {
			i = k + 1
			continue
		}
		return segs, i, nil
	}
}

func skipTOMLString(s string, i int) (int, error) {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		switch {
		case s[j] == '\\' && q == '"':
			j++
		case s[j] == q:
			return j + 1, nil
		case s[j] == '\n':
			return 0, errors.New("unterminated string")
		}
	}
	return 0, errors.New("unterminated string")
}

func skipTOMLMultiString(s string, i int) (int, error) {
	q := s[i : i+3]
	for j := i + 3; j < len(s); j++ {
		if q[0] == '"' && s[j] == '\\' {
			j++
			continue
		}
		if strings.HasPrefix(s[j:], q) {
			// Up to two extra quotes before the closing delimiter belong to the content.
			k := j + 3
			for k < len(s) && s[k] == q[0] && k-j < 5 {
				k++
			}
			return k, nil
		}
	}
	return 0, errors.New("unterminated multi-line string")
}

func scanTOMLValue(s string, i int) (int, error) {
	depth, end := 0, i
	for i < len(s) {
		c := s[i]
		switch {
		case strings.HasPrefix(s[i:], `"""`) || strings.HasPrefix(s[i:], `'''`):
			j, err := skipTOMLMultiString(s, i)
			if err != nil {
				return 0, err
			}
			i, end = j, j
			continue
		case c == '"' || c == '\'':
			j, err := skipTOMLString(s, i)
			if err != nil {
				return 0, err
			}
			i, end = j, j
			continue
		case c == '#':
			if depth == 0 {
				return end, nil
			}
			i = lineEnd(s, i)
			continue
		case c == '\n':
			if depth == 0 {
				return end, nil
			}
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			if depth--; depth < 0 {
				return 0, fmt.Errorf("unbalanced %q", c)
			}
		}
		i++
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			end = i
		}
	}
	if depth != 0 {
		return 0, errors.New("unterminated array or inline table")
	}
	return end, nil
}

func unsupportedTOML(format string, args ...any) error {
	return fmt.Errorf("unsupported TOML structure: "+format, args...)
}

func tomlPath(path []string) string {
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = tomlKey(p)
	}
	return strings.Join(parts, ".")
}

func (d *tomlDoc) locate(path []string) (target int, tableExists bool, err error) {
	if len(path) == 0 {
		return -1, false, errors.New("toml: empty path")
	}
	table := path[:len(path)-1]
	target, tableExists = -1, len(table) == 0
	for i, st := range d.stmts {
		switch st.kind {
		case tomlTable, tomlArrayTable:
			if st.kind == tomlArrayTable && hasPrefix(table, st.path) {
				return -1, false, unsupportedTOML("array of tables [[%s]]", tomlPath(st.path))
			}
			if hasPrefix(st.path, path) {
				return -1, false, fmt.Errorf("toml: %s is a table", tomlPath(path))
			}
			if st.kind == tomlTable && samePath(st.path, table) {
				tableExists = true
			}
		case tomlKV:
			switch {
			case samePath(st.path, path):
				if len(st.key) > 1 {
					return -1, false, unsupportedTOML("dotted key %s", tomlPath(st.key))
				}
				target = i
			case len(st.path) < len(path) && hasPrefix(path, st.path):
				if strings.HasPrefix(d.s[st.vs:st.ve], "{") {
					return -1, false, unsupportedTOML("inline table %s", tomlPath(st.path))
				}
				return -1, false, fmt.Errorf("toml: %s is not a table", tomlPath(st.path))
			case len(path) < len(st.path) && hasPrefix(st.path, path):
				if len(st.key) > 1 && len(path) > len(st.table) {
					return -1, false, unsupportedTOML("dotted key %s", tomlPath(st.key))
				}
				return -1, false, fmt.Errorf("toml: %s is a table", tomlPath(path))
			case len(st.key) > 1 && len(table) > len(st.table) && hasPrefix(st.path, table):
				return -1, false, unsupportedTOML("dotted key %s", tomlPath(st.key))
			}
		}
	}
	return target, tableExists, nil
}

func (d *tomlDoc) Get(path []string) (string, bool) {
	t, _, err := d.locate(path)
	if err != nil || t < 0 {
		return "", false
	}
	return d.s[d.stmts[t].vs:d.stmts[t].ve], true
}

func (d *tomlDoc) Set(path []string, v *ytree.Node) error {
	val, err := tomlValue(v)
	if err != nil {
		return fmt.Errorf("%s: %w", pathText(path), err)
	}
	t, tableExists, err := d.locate(path)
	if err != nil {
		return err
	}
	if t >= 0 {
		st := d.stmts[t]
		if tomlEqual(d.s[st.vs:st.ve], v) {
			return nil
		}
		d.s = d.s[:st.vs] + val + d.s[st.ve:]
		return d.scan()
	}
	key := tomlKey(path[len(path)-1])
	table := path[:len(path)-1]
	if tableExists {
		at, st := d.insertPoint(table)
		d.s = insertText(d.s, at, st.line(key, val), d.eol)
		return d.scan()
	}
	st := style{pre: " ", sep: "=", post: " "}
	for i := len(d.stmts) - 1; i >= 0; i-- {
		if d.stmts[i].kind == tomlKV {
			st = d.stmts[i].style
			st.indent = ""
			break
		}
	}
	var b strings.Builder
	if d.s != "" && !strings.HasSuffix(d.s, "\n") {
		b.WriteString(d.eol)
	}
	if n := len(d.stmts); n > 0 && !isBlank(d.s[d.stmts[n-1].start:d.stmts[n-1].end]) {
		b.WriteString(d.eol)
	}
	b.WriteString("[" + tomlPath(table) + "]" + d.eol + st.line(key, val) + d.eol)
	d.s += b.String()
	return d.scan()
}

func (d *tomlDoc) Unset(path []string) error {
	for {
		t, _, err := d.locate(path)
		if err != nil || t < 0 {
			return err
		}
		st := d.stmts[t]
		rest := d.s[:st.start] + d.s[st.end:]
		if st.end == len(d.s) && !strings.HasSuffix(d.s, "\n") {
			rest = strings.TrimSuffix(strings.TrimSuffix(rest, "\n"), "\r")
		}
		d.s = rest
		if err := d.scan(); err != nil {
			return err
		}
	}
}

func (d *tomlDoc) insertPoint(table []string) (int, style) {
	hdr, end := -1, len(d.stmts)
	if len(table) > 0 {
		for i, st := range d.stmts {
			if st.kind == tomlTable && samePath(st.path, table) {
				hdr = i
			}
		}
	}
	for i := hdr + 1; i < len(d.stmts); i++ {
		if d.stmts[i].kind == tomlTable || d.stmts[i].kind == tomlArrayTable {
			end = i
			break
		}
	}
	k := end
	if end < len(d.stmts) {
		for k > hdr+1 && d.stmts[k-1].kind == tomlLine && d.isCommentStmt(k-1) {
			k--
		}
	}
	for k > hdr+1 && d.stmts[k-1].kind == tomlLine && !d.isCommentStmt(k-1) {
		k--
	}
	at := 0
	if k > 0 {
		at = d.stmts[k-1].end
	}
	st := style{pre: " ", sep: "=", post: " "}
	for _, i := range nearOrder(hdr+1, end, k) {
		if d.stmts[i].kind == tomlKV {
			st = d.stmts[i].style
			break
		}
	}
	return at, st
}

func (d *tomlDoc) isCommentStmt(i int) bool {
	return strings.TrimSpace(d.s[d.stmts[i].start:d.stmts[i].end]) != ""
}

func insertText(s string, at int, text, eol string) string {
	if at > 0 && s[at-1] != '\n' {
		text = eol + text
	}
	return s[:at] + text + eol + s[at:]
}

func tomlKey(k string) string {
	if k == "" {
		return `""`
	}
	for i := 0; i < len(k); i++ {
		if !isBareKey(k[i]) || k[i] >= 0x80 {
			return tomlString(k)
		}
	}
	return k
}

func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

var (
	tomlFloatRe = regexp.MustCompile(`^[+-]?(0|[1-9](_?[0-9])*)(\.[0-9](_?[0-9])*)?([eE][+-]?[0-9](_?[0-9])*)?$`)
	tomlIntRe   = regexp.MustCompile(`^[+-]?(0|[1-9](_?[0-9])*)$`)
	tomlHexRe   = regexp.MustCompile(`^0x[0-9A-Fa-f](_?[0-9A-Fa-f])*$`)
	tomlOctRe   = regexp.MustCompile(`^0o[0-7](_?[0-7])*$`)
	tomlBinRe   = regexp.MustCompile(`^0b[01](_?[01])*$`)
	tomlDateRe  = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}|\d{2}:\d{2})`)
)

func tomlFloat(t string) (string, error) {
	low := strings.ToLower(t)
	sign := ""
	if low != "" && (low[0] == '+' || low[0] == '-') {
		sign, low = low[:1], low[1:]
	}
	switch low {
	case ".inf", "inf":
		return sign + "inf", nil
	case ".nan", "nan":
		return sign + "nan", nil
	}
	if tomlFloatRe.MatchString(t) && strings.ContainsAny(t, ".eE") {
		return t, nil
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(t, "_", ""), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return "", fmt.Errorf("invalid float %q", t)
	}
	out := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(out, ".e") {
		out += ".0"
	}
	return out, nil
}

func tomlValue(v *ytree.Node) (string, error) {
	switch {
	case v.IsNull():
		return "", errors.New("TOML has no null value")
	case v.IsMap():
		return "", errors.New("a map must be set key by key")
	case v.IsSeq():
		parts := make([]string, len(v.Items))
		for i, it := range v.Items {
			s, err := tomlValue(it)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	}
	switch v.Type {
	case ytree.BoolType, ytree.IntType:
		return v.Value, nil
	case ytree.FloatType:
		return tomlFloat(v.Value)
	}
	return tomlString(v.Value), nil
}

type tomlDatetime string

func tomlEqual(raw string, v *ytree.Node) bool {
	got, err := parseTOMLValue(raw)
	if err != nil {
		return false
	}
	want, ok := tomlPlain(v)
	return ok && tomlSame(got, want)
}

func tomlPlain(v *ytree.Node) (any, bool) {
	switch {
	case v.IsNull():
		return nil, false
	case v.IsMap():
		m := make(map[string]any, len(v.Entries))
		for _, e := range v.Entries {
			x, ok := tomlPlain(e.Value)
			if !ok {
				return nil, false
			}
			m[e.Key] = x
		}
		return m, true
	case v.IsSeq():
		out := make([]any, len(v.Items))
		for i, it := range v.Items {
			x, ok := tomlPlain(it)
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
	case ytree.IntType:
		i, err := strconv.ParseInt(v.Value, 10, 64)
		return i, err == nil
	case ytree.FloatType:
		s, err := tomlFloat(v.Value)
		if err != nil {
			return nil, false
		}
		x, err := tomlScalar(s)
		return x, err == nil
	}
	return v.Value, true
}

func tomlSame(a, b any) bool {
	switch x := a.(type) {
	case tomlDatetime:
		y, ok := b.(string)
		return ok && string(x) == y
	case float64:
		y, ok := b.(float64)
		return ok && (x == y || math.IsNaN(x) && math.IsNaN(y))
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !tomlSame(x[i], y[i]) {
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
			if !ok || !tomlSame(xv, yv) {
				return false
			}
		}
		return true
	}
	return a == b
}

type tomlParser struct {
	s string
	i int
}

func parseTOMLValue(s string) (any, error) {
	p := &tomlParser{s: s}
	p.space()
	v, err := p.value()
	if err != nil {
		return nil, err
	}
	p.space()
	if p.i != len(p.s) {
		return nil, fmt.Errorf("unexpected %q after value", p.s[p.i:])
	}
	return v, nil
}

func (p *tomlParser) space() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\r', '\n':
			p.i++
		case '#':
			p.i = lineEnd(p.s, p.i)
		default:
			return
		}
	}
}

func (p *tomlParser) peek() byte {
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func trimFirstNewline(s string) string {
	if strings.HasPrefix(s, "\r\n") {
		return s[2:]
	}
	return strings.TrimPrefix(s, "\n")
}

func (p *tomlParser) value() (any, error) {
	rest := p.s[p.i:]
	switch {
	case strings.HasPrefix(rest, `"""`), strings.HasPrefix(rest, `'''`):
		j, err := skipTOMLMultiString(p.s, p.i)
		if err != nil {
			return nil, err
		}
		body := trimFirstNewline(p.s[p.i+3 : j-3])
		basic := rest[0] == '"'
		p.i = j
		if basic {
			return unescapeTOML(body, true)
		}
		return body, nil
	case rest != "" && (rest[0] == '"' || rest[0] == '\''):
		j, err := skipTOMLString(p.s, p.i)
		if err != nil {
			return nil, err
		}
		body := p.s[p.i+1 : j-1]
		p.i = j
		if rest[0] == '"' {
			return unescapeTOML(body, false)
		}
		return body, nil
	case rest != "" && rest[0] == '[':
		p.i++
		arr := []any{}
		for {
			p.space()
			if p.peek() == ']' {
				p.i++
				return arr, nil
			}
			x, err := p.value()
			if err != nil {
				return nil, err
			}
			arr = append(arr, x)
			p.space()
			switch p.peek() {
			case ',':
				p.i++
			case ']':
			default:
				return nil, errors.New("expected , or ] in array")
			}
		}
	case rest != "" && rest[0] == '{':
		p.i++
		m := map[string]any{}
		for {
			p.space()
			if p.peek() == '}' {
				p.i++
				return m, nil
			}
			keys, j, err := parseTOMLKey(p.s, p.i)
			if err != nil {
				return nil, err
			}
			p.i = skipBlanks(p.s, j)
			if p.peek() != '=' {
				return nil, errors.New("expected = in inline table")
			}
			p.i = skipBlanks(p.s, p.i+1)
			x, err := p.value()
			if err != nil {
				return nil, err
			}
			cur := m
			for _, k := range keys[:len(keys)-1] {
				next, ok := cur[k].(map[string]any)
				if !ok {
					next = map[string]any{}
					cur[k] = next
				}
				cur = next
			}
			cur[keys[len(keys)-1]] = x
			p.space()
			switch p.peek() {
			case ',':
				p.i++
			case '}':
			default:
				return nil, errors.New("expected , or } in inline table")
			}
		}
	}
	j := p.i
	for j < len(p.s) && !strings.ContainsRune(",]}#\n", rune(p.s[j])) {
		j++
	}
	tok := strings.TrimRight(p.s[p.i:j], " \t\r")
	p.i = j
	return tomlScalar(tok)
}

func tomlScalar(tok string) (any, error) {
	clean := strings.ReplaceAll(tok, "_", "")
	switch {
	case tok == "true", tok == "false":
		return tok == "true", nil
	case tomlIntRe.MatchString(tok):
		return strconv.ParseInt(clean, 10, 64)
	case tomlHexRe.MatchString(tok):
		return strconv.ParseInt(clean[2:], 16, 64)
	case tomlOctRe.MatchString(tok):
		return strconv.ParseInt(clean[2:], 8, 64)
	case tomlBinRe.MatchString(tok):
		return strconv.ParseInt(clean[2:], 2, 64)
	case tomlFloatRe.MatchString(tok):
		return strconv.ParseFloat(clean, 64)
	case tomlDateRe.MatchString(tok):
		return tomlDatetime(tok), nil
	}
	switch strings.TrimLeft(tok, "+-") {
	case "inf":
		if strings.HasPrefix(tok, "-") {
			return math.Inf(-1), nil
		}
		return math.Inf(1), nil
	case "nan":
		return math.NaN(), nil
	}
	return nil, fmt.Errorf("invalid TOML value %q", tok)
}

func unescapeTOML(s string, multiline bool) (string, error) {
	if !strings.ContainsRune(s, '\\') {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if multiline {
			j := skipBlanks(s, i+1)
			if strings.HasPrefix(s[j:], "\n") || strings.HasPrefix(s[j:], "\r\n") {
				for j < len(s) && strings.ContainsRune(" \t\r\n", rune(s[j])) {
					j++
				}
				i = j - 1
				continue
			}
		}
		i++
		if i >= len(s) {
			return "", errors.New("trailing backslash")
		}
		switch s[i] {
		case 'b':
			b.WriteByte('\b')
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case 'e':
			b.WriteByte(0x1b)
		case '"', '\\':
			b.WriteByte(s[i])
		case 'x', 'u', 'U':
			n := map[byte]int{'x': 2, 'u': 4, 'U': 8}[s[i]]
			if i+1+n > len(s) {
				return "", fmt.Errorf("short \\%c escape", s[i])
			}
			r, err := strconv.ParseUint(s[i+1:i+1+n], 16, 32)
			if err != nil || !utf8.ValidRune(rune(r)) {
				return "", fmt.Errorf("invalid \\%c escape", s[i])
			}
			b.WriteRune(rune(r))
			i += n
		default:
			return "", fmt.Errorf("invalid escape \\%c", s[i])
		}
	}
	return b.String(), nil
}

// DropEmptyTable removes the header of a TOML table left with no keys or comments; other formats are unchanged.
func DropEmptyTable(doc Doc, table []string) error {
	d, ok := doc.(*tomlDoc)
	if !ok || len(table) == 0 {
		return nil
	}
	h := -1
	for i, st := range d.stmts {
		if st.kind == tomlTable && samePath(st.path, table) {
			h = i
			break
		}
	}
	if h < 0 {
		return nil
	}
	last, next := h, false
	for i := h + 1; i < len(d.stmts); i++ {
		st := d.stmts[i]
		if st.kind == tomlTable || st.kind == tomlArrayTable {
			next = true
			break
		}
		if st.kind != tomlLine || !isBlank(d.s[st.start:st.end]) {
			return nil
		}
		last = i
	}
	start, end := d.stmts[h].start, d.stmts[last].end
	if !next && h > 0 && d.stmts[h-1].kind == tomlLine && isBlank(d.s[d.stmts[h-1].start:d.stmts[h-1].end]) {
		start = d.stmts[h-1].start
	}
	d.s = d.s[:start] + d.s[end:]
	return d.scan()
}
