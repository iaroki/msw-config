package gvariant

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// Normalize renders GVariant text canonically for loose comparison: type annotations and integer widths are dropped.
func Normalize(s string) (string, error) { return normalize(s, "", false) }

// NormalizeAs renders GVariant text canonically as type typ, or as the type the text implies when typ is "".
// It keeps every type the bare text would not imply, as in "uint32 300" or "@as []",
// and fails when the text holds a value of another type.
func NormalizeAs(s, typ string) (string, error) { return normalize(s, typ, true) }

func normalize(s, typ string, typed bool) (string, error) {
	p := &parser{s: s, typed: typed}
	v, _, err := p.canonical(typ)
	if err != nil {
		return "", err
	}
	if p.peek() != 0 {
		return "", p.errf("unexpected %q", p.s[p.i:])
	}
	return v, nil
}

// Equal reports whether two GVariant texts denote the same value, ignoring types; it compares trimmed text if either does not parse.
func Equal(a, b string) bool {
	na, errA := Normalize(a)
	nb, errB := Normalize(b)
	if errA != nil || errB != nil {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return na == nb
}

// EqualAs reports whether two GVariant texts hold the same value of type typ, or of the same implied type when typ is "".
// A text that does not hold a value of that type equals only the same text.
func EqualAs(a, b, typ string) bool {
	na, errA := NormalizeAs(a, typ)
	nb, errB := NormalizeAs(b, typ)
	if errA != nil || errB != nil {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return na == nb
}

var typeKeywords = map[string]string{
	"boolean": "b", "byte": "y", "int16": "n", "uint16": "q", "int32": "i", "uint32": "u", "int64": "x",
	"uint64": "t", "handle": "h", "double": "d", "string": "s", "objectpath": "o", "signature": "g",
}

var keywordOf = func() map[string]string {
	m := map[string]string{}
	for k, t := range typeKeywords {
		m[t] = k
	}
	return m
}()

var unescapes = map[byte]byte{'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}

type parser struct {
	s string
	i int
	// typed keeps the types of the value and of variant contents that their bare text would not imply.
	typed bool
}

func (p *parser) errf(format string, args ...any) error {
	return fmt.Errorf("gvariant: offset %d: %s", p.i, fmt.Sprintf(format, args...))
}

func (p *parser) peek() byte {
	for p.i < len(p.s) && strings.IndexByte(" \t\n\r\v\f", p.s[p.i]) >= 0 {
		p.i++
	}
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func (p *parser) eat(c byte) bool {
	if p.peek() == c {
		p.i++
		return true
	}
	return false
}

func (p *parser) expect(c byte) error {
	if !p.eat(c) {
		return p.errf("expected %q", c)
	}
	return nil
}

func (p *parser) word() string {
	j := p.i
	for j < len(p.s) && (isAlnum(p.s[j]) || p.s[j] == '_') {
		j++
	}
	return p.s[p.i:j]
}

// canonical reads one value twice: first to infer its type, which must fit want unless want is "",
// then to render it as that type, so the result no longer depends on how the text was written.
func (p *parser) canonical(want string) (string, string, error) {
	start := p.i
	_, t, err := p.value("")
	if err != nil {
		return "", "", err
	}
	t = defaultTypes(t)
	if want != "" {
		u, err := fit(t, want)
		if err != nil {
			return "", "", fmt.Errorf("gvariant: %q has type %s, not %s", strings.TrimSpace(p.s[start:p.i]), t, want)
		}
		t = u
	}
	end := p.i
	p.i = start
	v, _, err := p.value(t)
	if err != nil {
		return "", "", err
	}
	p.i = end
	if p.typed {
		if implied, err := typeOf(v); err != nil || implied != t {
			v = annotation(t) + v
		}
	}
	return v, t, nil
}

// typeOf is the type GVariant text implies on its own.
func typeOf(s string) (string, error) {
	p := &parser{s: s}
	_, t, err := p.value("")
	if err == nil && p.peek() != 0 {
		err = p.errf("unexpected %q", p.s[p.i:])
	}
	return defaultTypes(t), err
}

func annotation(t string) string {
	if k, ok := keywordOf[t]; ok {
		return k + " "
	}
	return "@" + t + " "
}

// value parses one value; hint is the type known from context, or "" or "*" for none. It returns the value
// rendered for that context and its type, where N is a number and S a string whose exact type is still open.
func (p *parser) value(hint string) (string, string, error) {
	c := p.peek()
	if strings.HasPrefix(hint, "m") && c != '@' {
		if w := p.word(); w != "just" && w != "nothing" {
			v, t, err := p.value(hint[1:])
			return "just " + v, "m" + t, err
		}
	}
	switch {
	case c == 0:
		return "", "", p.errf("unexpected end of input")
	case c == '@':
		t, rest, err := nextType(p.s[p.i+1:])
		if err != nil {
			return "", "", p.errf("%v", err)
		}
		p.i = len(p.s) - len(rest)
		return p.typedValue(t)
	case c == '[':
		p.i++
		elem := "*"
		if strings.HasPrefix(hint, "a") {
			elem = hint[1:]
		}
		items, types, err := p.list(']', func(int) string { return elem })
		if err != nil {
			return "", "", err
		}
		for _, t := range types {
			if elem, err = unify(elem, t); err != nil {
				return "", "", p.errf("array: %v", err)
			}
		}
		return "[" + strings.Join(items, ", ") + "]", "a" + elem, nil
	case c == '(':
		p.i++
		hints := tupleTypes(hint)
		items, types, err := p.list(')', func(i int) string {
			if i < len(hints) {
				return hints[i]
			}
			return ""
		})
		if err != nil {
			return "", "", err
		}
		t := "(" + strings.Join(types, "") + ")"
		if len(items) == 1 {
			return "(" + items[0] + ",)", t, nil
		}
		return "(" + strings.Join(items, ", ") + ")", t, nil
	case c == '{':
		p.i++
		return p.dict(hint)
	case c == '<':
		p.i++
		v, _, err := p.canonical("")
		if err != nil {
			return "", "", err
		}
		return "<" + v + ">", "v", p.expect('>')
	case c == '\'' || c == '"':
		s, err := p.str(false)
		t := "S"
		if isOneOf(hint, stringTypes) {
			t = hint
		}
		return quote(s), t, err
	case c == 'b' && p.i+1 < len(p.s) && (p.s[p.i+1] == '\'' || p.s[p.i+1] == '"'):
		p.i++
		s, err := p.str(true)
		return quoteBytes(s), "ay", err
	case c == '-' || c == '+' || c == '.' || isDigit(c):
		return p.number(hint)
	}
	w := p.word()
	switch w {
	case "":
		return "", "", p.errf("unexpected %q", c)
	case "true", "false":
		p.i += len(w)
		return w, "b", nil
	case "nothing":
		p.i += len(w)
		if strings.HasPrefix(hint, "m") {
			return w, hint, nil
		}
		return w, "m*", nil
	case "just":
		p.i += len(w)
		v, t, err := p.value(strings.TrimPrefix(hint, "m"))
		return "just " + v, "m" + t, err
	case "inf", "nan":
		return p.number(hint)
	}
	t, ok := typeKeywords[w]
	if !ok {
		return "", "", p.errf("unknown keyword %q", w)
	}
	p.i += len(w)
	return p.typedValue(t)
}

// typedValue parses a value annotated with type t, as in "@u 5" or "uint32 5".
func (p *parser) typedValue(t string) (string, string, error) {
	v, vt, err := p.value(t)
	if err != nil {
		return "", "", err
	}
	u, err := fit(vt, t)
	if err != nil {
		return "", "", p.errf("%v", err)
	}
	return v, u, nil
}

func (p *parser) list(end byte, hint func(int) string) (items, types []string, err error) {
	err = p.seq(end, func(i int) error {
		v, t, err := p.value(hint(i))
		items, types = append(items, v), append(types, t)
		return err
	})
	return items, types, err
}

func (p *parser) seq(end byte, item func(int) error) error {
	for i := 0; !p.eat(end); i++ {
		if i > 0 {
			if err := p.expect(','); err != nil {
				return err
			}
			if p.eat(end) {
				break
			}
		}
		if err := item(i); err != nil {
			return err
		}
	}
	return nil
}

// dict parses a dictionary {k: v, ...} or a single dict entry {k, v} after the opening brace.
func (p *parser) dict(hint string) (string, string, error) {
	kh, vh := entryTypes(strings.TrimPrefix(hint, "a"))
	if kh == "" {
		kh, vh = "*", "*"
	}
	if p.eat('}') {
		return "{}", "a{" + kh + vh + "}", nil
	}
	kt, vt := kh, vh
	next := func(hint string, typ *string) (string, error) {
		v, t, err := p.value(hint)
		if err == nil {
			*typ, err = unify(*typ, t)
		}
		return v, err
	}
	k, err := next(kh, &kt)
	if err != nil {
		return "", "", err
	}
	if p.eat(',') {
		v, err := next(vh, &vt)
		if err != nil {
			return "", "", err
		}
		return "{" + k + ", " + v + "}", "{" + kt + vt + "}", p.expect('}')
	}
	var parts []string
	for {
		if err := p.expect(':'); err != nil {
			return "", "", err
		}
		v, err := next(vh, &vt)
		if err != nil {
			return "", "", err
		}
		parts = append(parts, k+": "+v)
		if p.eat('}') {
			break
		}
		if err := p.expect(','); err != nil {
			return "", "", err
		}
		if p.eat('}') {
			break
		}
		if k, err = next(kh, &kt); err != nil {
			return "", "", err
		}
	}
	return "{" + strings.Join(parts, ", ") + "}", "a{" + kt + vt + "}", nil
}

func (p *parser) number(hint string) (string, string, error) {
	start := p.i
	for p.i < len(p.s) && (isAlnum(p.s[p.i]) || strings.IndexByte("+-.", p.s[p.i]) >= 0) {
		p.i++
	}
	tok := p.s[start:p.i]
	if hint == "d" || isFloatToken(tok) {
		f, err := strconv.ParseFloat(tok, 64)
		if err != nil {
			return "", "", p.errf("invalid number %q", tok)
		}
		return formatDouble(f), "d", nil
	}
	n, ok := new(big.Int).SetString(tok, 0)
	if !ok {
		return "", "", p.errf("invalid number %q", tok)
	}
	if isOneOf(hint, numberTypes) {
		return n.String(), hint, nil
	}
	return n.String(), "N", nil
}

func isFloatToken(tok string) bool {
	t := strings.ToLower(strings.TrimLeft(tok, "+-"))
	if strings.HasPrefix(t, "0x") {
		return false
	}
	return strings.ContainsAny(t, ".e") || strings.HasPrefix(t, "inf") || strings.HasPrefix(t, "nan")
}

// str parses a quoted string; bytes selects bytestring escapes (octal) over string escapes (\u, \U).
func (p *parser) str(bytes bool) (string, error) {
	q := p.s[p.i]
	p.i++
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		if c == q {
			return b.String(), nil
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if p.i == len(p.s) {
			break
		}
		e := p.s[p.i]
		p.i++
		switch {
		case !bytes && (e == 'u' || e == 'U'):
			n := 4
			if e == 'U' {
				n = 8
			}
			if p.i+n > len(p.s) {
				return "", p.errf("short \\%c escape", e)
			}
			r, err := strconv.ParseUint(p.s[p.i:p.i+n], 16, 32)
			if err != nil {
				return "", p.errf("invalid \\%c escape", e)
			}
			b.WriteRune(rune(r))
			p.i += n
		case bytes && e >= '0' && e <= '7':
			v := e - '0'
			for k := 0; k < 2 && p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '7'; k++ {
				v = v<<3 | (p.s[p.i] - '0')
				p.i++
			}
			b.WriteByte(v)
		case bytes && e == '\n':
		case unescapes[e] != 0:
			b.WriteByte(unescapes[e])
		default:
			b.WriteByte(e)
		}
	}
	return "", p.errf("unterminated string")
}

func quoteBytes(s string) string {
	var b strings.Builder
	b.WriteString("b'")
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 0x20 && c < 0x7f:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\%03o`, c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isAlnum(c byte) bool { return isDigit(c) || (c|0x20) >= 'a' && (c|0x20) <= 'z' }
