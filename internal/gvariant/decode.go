package gvariant

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"msw/internal/ytree"
)

// Decode turns GVariant text into the YAML value that Encode turns back into it: EqualAs the text when typ is a
// GSettings type, Equal to it when typ is "" and the type the text implies applies. Type annotations are dropped
// and doubles stay floats. It fails for values YAML can only hold as {gvariant: "..."}: variants, maybe values,
// bytestrings, handles, dicts with non-string keys, and, without a typ, tuples and dicts.
func Decode(text, typ string) (*ytree.Node, error) {
	if typ != "" {
		if _, rest, err := nextType(typ); err != nil || rest != "" {
			return nil, fmt.Errorf("invalid GVariant type %q", typ)
		}
	}
	p := &parser{s: text}
	canon, t, err := p.canonical(typ)
	if err != nil {
		return nil, err
	}
	if p.peek() != 0 {
		return nil, p.errf("unexpected %q", p.s[p.i:])
	}
	n, err := (&parser{s: canon}).tree(t)
	if err != nil {
		return nil, err
	}
	enc, err := Encode(n, typ)
	if err == nil && !sameText(enc, text, typ) {
		err = fmt.Errorf("it encodes back as %s", enc)
	}
	if err != nil {
		return nil, fmt.Errorf("gvariant: %s has no YAML form without {gvariant: ...}: %w", strings.TrimSpace(text), err)
	}
	return n, nil
}

func sameText(a, b, typ string) bool {
	if typ == "" {
		return Equal(a, b)
	}
	return EqualAs(a, b, typ)
}

// tree reads a value of type t from text as canonical renders it.
func (p *parser) tree(t string) (*ytree.Node, error) {
	c := p.peek()
	switch k := t[0]; {
	case k == 'b':
		w := p.word()
		p.i += len(w)
		if w != "true" && w != "false" {
			return nil, p.errf("expected a boolean, got %q", w)
		}
		return ytree.NewBool(w == "true"), nil
	case isOneOf(t, "ynqiuxt"):
		v, _, err := p.number(t)
		return &ytree.Node{Kind: ytree.ScalarKind, Type: ytree.IntType, Value: v}, err
	case k == 'd':
		v, _, err := p.number(t)
		if err != nil {
			return nil, err
		}
		f, err := strconv.ParseFloat(v, 64)
		return floatNode(f), err
	case isOneOf(t, stringTypes):
		return p.stringTree()
	case k == 'a' && c == 'b':
		return nil, errors.New("gvariant: bytestrings are not supported")
	case k == 'a' && t[1] == '{':
		return p.dictTree(t[1:], ':')
	case k == 'a':
		n := ytree.NewSeq()
		return n, p.items('[', ']', func(int) error {
			it, err := p.tree(t[1:])
			n.Items = append(n.Items, it)
			return err
		})
	case k == '(':
		types := tupleTypes(t)
		n := ytree.NewSeq()
		return n, p.items('(', ')', func(i int) error {
			if i >= len(types) {
				return p.errf("too many items for tuple type %s", t)
			}
			it, err := p.tree(types[i])
			n.Items = append(n.Items, it)
			return err
		})
	case k == '{':
		return p.dictTree(t, ',')
	case k == 'v':
		return nil, errors.New("gvariant: variants are not supported")
	case k == 'm':
		return nil, errors.New("gvariant: maybe values are not supported")
	}
	return nil, fmt.Errorf("gvariant: type %s is not supported", t)
}

func (p *parser) stringTree() (*ytree.Node, error) {
	if c := p.peek(); c != '\'' && c != '"' {
		return nil, p.errf("expected a string")
	}
	s, err := p.str(false)
	return ytree.NewString(s), err
}

// dictTree reads a dict of entry type t, or a single entry {k, v} when sep is ','.
func (p *parser) dictTree(t string, sep byte) (*ytree.Node, error) {
	kt, vt := entryTypes(t)
	if kt != "*" && !isOneOf(kt, stringTypes) {
		return nil, fmt.Errorf("gvariant: dict keys of type %s are not supported, only strings", kt)
	}
	n := ytree.NewMap()
	return n, p.items('{', '}', func(int) error {
		k, err := p.stringTree()
		if err != nil {
			return err
		}
		if n.Get(k.Value) != nil {
			return p.errf("duplicate dict key %q", k.Value)
		}
		if err := p.expect(sep); err != nil {
			return err
		}
		v, err := p.tree(vt)
		n.Entries = append(n.Entries, &ytree.Entry{Key: k.Value, Value: v})
		return err
	})
}

func (p *parser) items(open, end byte, item func(int) error) error {
	if err := p.expect(open); err != nil {
		return err
	}
	return p.seq(end, item)
}

// floatNode keeps a dot or a YAML special form in the text, so YAML reads it back as a float.
func floatNode(f float64) *ytree.Node {
	var s string
	switch a := math.Abs(f); {
	case math.IsNaN(f):
		s = ".nan"
	case math.IsInf(f, 1):
		s = ".inf"
	case math.IsInf(f, -1):
		s = "-.inf"
	case a == 0 || a >= 1e-4 && a < 1e16:
		s = strconv.FormatFloat(f, 'f', -1, 64)
	default:
		s = strconv.FormatFloat(f, 'e', -1, 64)
	}
	if mant, exp, ok := strings.Cut(s, "e"); !strings.Contains(mant, ".") {
		s = mant + ".0"
		if ok {
			s += "e" + exp
		}
	}
	return &ytree.Node{Kind: ytree.ScalarKind, Type: ytree.FloatType, Value: s}
}
