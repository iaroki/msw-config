// Package gvariant converts YAML values to GVariant text, compares GVariant text, and reads dconf dumps and GSettings schemas.
package gvariant

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"msw/internal/ytree"
)

// Encode renders v as GVariant text for dconf write; typ is a GSettings type signature, or "" to infer one.
// With a type, raw { gvariant: "..." } parts must hold values of that type.
func Encode(v *ytree.Node, typ string) (string, error) {
	if typ == "" {
		return encode(v, "*")
	}
	if _, rest, err := nextType(typ); err != nil || rest != "" {
		return "", fmt.Errorf("invalid GVariant type %q", typ)
	}
	s, err := encode(v, typ)
	if err != nil {
		return "", err
	}
	if _, err := NormalizeAs(s, typ); err != nil {
		return "", err
	}
	return s, nil
}

var intTypes = map[byte]struct {
	bits    int
	signed  bool
	keyword string
}{
	'y': {8, false, "byte "},
	'n': {16, true, "int16 "},
	'q': {16, false, "uint16 "},
	'i': {32, true, ""},
	'u': {32, false, "uint32 "},
	'x': {64, true, "int64 "},
	't': {64, false, "uint64 "},
}

var stringKeywords = map[byte]string{'s': "", 'o': "objectpath ", 'g': "signature "}

func encode(n *ytree.Node, t string) (string, error) {
	if raw, ok, err := rawValue(n); ok || err != nil {
		return raw, err
	}
	switch c := t[0]; c {
	case '*', '?', 'r':
		it, err := infer(n)
		if err != nil {
			return "", err
		}
		return encode(n, it)
	case 'b':
		if !n.IsScalar() || n.Type != ytree.BoolType {
			return "", mismatch(n, t)
		}
		return n.Value, nil
	case 'y', 'n', 'q', 'i', 'u', 'x', 't':
		return encodeInt(n, t)
	case 'h':
		return "", errors.New(`GVariant type "h" (handle) is not supported`)
	case 'd':
		if !n.IsScalar() || (n.Type != ytree.IntType && n.Type != ytree.FloatType) {
			return "", mismatch(n, t)
		}
		f, err := parseFloat(n.Value)
		if err != nil {
			return "", fmt.Errorf("invalid number %q", n.Value)
		}
		return formatDouble(f), nil
	case 's', 'o', 'g':
		if !n.IsString() {
			return "", mismatch(n, t)
		}
		return stringKeywords[c] + quote(n.Value), nil
	case 'v':
		it, err := infer(n)
		if err != nil {
			return "", err
		}
		s, err := encode(n, it)
		return "<" + s + ">", err
	case 'm':
		if n.IsNull() {
			return "@" + concrete(t) + " nothing", nil
		}
		s, err := encode(n, t[1:])
		return "just " + s, err
	case 'a':
		if t[1] == '{' {
			return encodeDict(n, t)
		}
		return encodeArray(n, t)
	case '(':
		return encodeTuple(n, t)
	case '{':
		if !n.IsMap() || len(n.Entries) != 1 {
			return "", fmt.Errorf("expected a map with one entry for GVariant type %q, got %s", t, n.KindName())
		}
		k, v := entryTypes(t)
		e := n.Entries[0]
		ks, err := encodeKey(e.Key, k)
		if err != nil {
			return "", err
		}
		vs, err := encode(e.Value, v)
		if err != nil {
			return "", fmt.Errorf("%s: %w", e.Key, err)
		}
		return "{" + ks + ", " + vs + "}", nil
	}
	return "", fmt.Errorf("unsupported GVariant type %q", t)
}

func rawValue(n *ytree.Node) (string, bool, error) {
	if !n.IsMap() || n.Get("gvariant") == nil {
		return "", false, nil
	}
	v := n.Get("gvariant")
	if len(n.Entries) != 1 || !v.IsString() {
		return "", true, errors.New(`{gvariant: ...} must have a single string value`)
	}
	return v.Value, true, nil
}

func infer(n *ytree.Node) (string, error) {
	if _, ok, err := rawValue(n); ok || err != nil {
		return "*", err
	}
	switch {
	case n.IsNull():
		return "", errors.New("null has no GVariant value")
	case n.IsMap():
		return "", errors.New(`a map needs a schema type or {gvariant: "..."}`)
	case n.IsSeq():
		elem := "*"
		for _, it := range n.Items {
			t, err := infer(it)
			if err != nil {
				return "", err
			}
			if elem, err = widen(elem, t); err != nil {
				return "", err
			}
		}
		return "a" + elem, nil
	}
	switch n.Type {
	case ytree.BoolType:
		return "b", nil
	case ytree.IntType:
		if _, err := strconv.ParseInt(n.Value, 10, 32); err == nil {
			return "i", nil
		}
		if _, err := strconv.ParseInt(n.Value, 10, 64); err == nil {
			return "x", nil
		}
		return "t", nil
	case ytree.FloatType:
		return "d", nil
	}
	return "s", nil
}

// widen picks one inferred type for list items, widening numbers to the largest type any item needs.
func widen(a, b string) (string, error) {
	switch {
	case a == "*" || a == b:
		return b, nil
	case b == "*":
		return a, nil
	case a[0] == 'a' && b[0] == 'a':
		e, err := widen(a[1:], b[1:])
		return "a" + e, err
	case numRank(a) >= 0 && numRank(b) >= 0:
		if numRank(a) > numRank(b) {
			return a, nil
		}
		return b, nil
	}
	return "", fmt.Errorf("list mixes %s and %s values", typeName(a), typeName(b))
}

func numRank(t string) int {
	if len(t) != 1 {
		return -1
	}
	return strings.IndexByte("ixtd", t[0])
}

func encodeInt(n *ytree.Node, t string) (string, error) {
	if !n.IsScalar() || n.Type != ytree.IntType {
		return "", mismatch(n, t)
	}
	k := intTypes[t[0]]
	var s string
	var err error
	if k.signed {
		var i int64
		i, err = strconv.ParseInt(n.Value, 10, k.bits)
		s = strconv.FormatInt(i, 10)
	} else {
		var u uint64
		u, err = strconv.ParseUint(n.Value, 10, k.bits)
		s = strconv.FormatUint(u, 10)
		if t == "y" {
			s = fmt.Sprintf("0x%02x", u)
		}
	}
	if errors.Is(err, strconv.ErrRange) || (err != nil && strings.HasPrefix(n.Value, "-")) {
		return "", fmt.Errorf("%s is out of range for GVariant type %q", n.Value, t)
	}
	if err != nil {
		return "", fmt.Errorf("%q is not an integer", n.Value)
	}
	return k.keyword + s, nil
}

func encodeArray(n *ytree.Node, t string) (string, error) {
	if !n.IsSeq() {
		return "", mismatch(n, t)
	}
	if len(n.Items) == 0 {
		return "@" + concrete(t) + " []", nil
	}
	parts := make([]string, len(n.Items))
	for i, it := range n.Items {
		s, err := encode(it, t[1:])
		if err != nil {
			return "", fmt.Errorf("[%d]: %w", i, err)
		}
		parts[i] = s
	}
	return "[" + strings.Join(parts, ", ") + "]", nil
}

func encodeDict(n *ytree.Node, t string) (string, error) {
	if !n.IsMap() {
		return "", mismatch(n, t)
	}
	if len(n.Entries) == 0 {
		return "@" + concrete(t) + " {}", nil
	}
	k, v := entryTypes(t[1:])
	parts := make([]string, len(n.Entries))
	for i, e := range n.Entries {
		ks, err := encodeKey(e.Key, k)
		if err != nil {
			return "", err
		}
		vs, err := encode(e.Value, v)
		if err != nil {
			return "", fmt.Errorf("%s: %w", e.Key, err)
		}
		parts[i] = ks + ": " + vs
	}
	return "{" + strings.Join(parts, ", ") + "}", nil
}

func encodeKey(key, t string) (string, error) {
	n := ytree.NewString(key)
	switch t[0] {
	case 'b':
		if key == "true" || key == "false" {
			n.Type = ytree.BoolType
		}
	case 'y', 'n', 'q', 'i', 'u', 'x', 't':
		n.Type = ytree.IntType
	case 'd':
		n.Type = ytree.FloatType
	}
	s, err := encode(n, t)
	if err != nil {
		return "", fmt.Errorf("key %q: %w", key, err)
	}
	return s, nil
}

func encodeTuple(n *ytree.Node, t string) (string, error) {
	types := tupleTypes(t)
	if !n.IsSeq() || len(n.Items) != len(types) {
		return "", fmt.Errorf("expected a list of %d items for GVariant type %q, got %s", len(types), t, describe(n))
	}
	parts := make([]string, len(types))
	for i, it := range n.Items {
		s, err := encode(it, types[i])
		if err != nil {
			return "", fmt.Errorf("[%d]: %w", i, err)
		}
		parts[i] = s
	}
	if len(parts) == 1 {
		return "(" + parts[0] + ",)", nil
	}
	return "(" + strings.Join(parts, ", ") + ")", nil
}

func describe(n *ytree.Node) string {
	if n.IsSeq() {
		return fmt.Sprintf("a list of %d", len(n.Items))
	}
	return n.KindName()
}

func concrete(t string) string { return strings.ReplaceAll(t, "*", "s") }

func mismatch(n *ytree.Node, t string) error {
	return fmt.Errorf("expected %s for GVariant type %q, got %s", typeName(t), t, n.KindName())
}

func typeName(t string) string {
	switch t[0] {
	case 'b':
		return "bool"
	case 'y', 'n', 'q', 'i', 'u', 'x', 't':
		return "int"
	case 'd':
		return "number"
	case 's', 'o', 'g':
		return "string"
	case 'a':
		if strings.HasPrefix(t, "a{") {
			return "map"
		}
		return "list"
	case '(':
		return "list"
	case '{':
		return "map"
	}
	return "value"
}

func parseFloat(s string) (float64, error) {
	switch strings.ToLower(strings.TrimPrefix(s, "+")) {
	case ".inf":
		return math.Inf(1), nil
	case "-.inf":
		return math.Inf(-1), nil
	case ".nan":
		return math.NaN(), nil
	}
	return strconv.ParseFloat(s, 64)
}

func formatDouble(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}

var escapes = map[rune]byte{'\a': 'a', '\b': 'b', '\f': 'f', '\n': 'n', '\r': 'r', '\t': 't', '\v': 'v'}

func quote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch {
		case r == '\'' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case escapes[r] != 0:
			b.WriteByte('\\')
			b.WriteByte(escapes[r])
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}
