package gvariant

import (
	"errors"
	"fmt"
	"strings"
)

const (
	basicTypes  = "bynqiuxthdsog?"
	numberTypes = "ynqiuxthd"
	stringTypes = "sog"
)

// nextType splits the first complete GVariant type off s.
func nextType(s string) (t, rest string, err error) { return scanType(s, basicTypes) }

// splitTypes splits a sequence of complete types; besides GVariant types it accepts the parser's
// N (a number of any type), S (a string of any type) and * as a dict key (an empty dict's).
func splitTypes(s string) []string {
	var out []string
	for s != "" {
		t, rest, err := scanType(s, basicTypes+"NS*")
		if err != nil {
			return nil
		}
		out = append(out, t)
		s = rest
	}
	return out
}

func scanType(s, basic string) (t, rest string, err error) {
	if s == "" {
		return "", "", errors.New("missing GVariant type")
	}
	switch c := s[0]; {
	case strings.IndexByte(basic+"v*r", c) >= 0:
		return s[:1], s[1:], nil
	case c == 'a' || c == 'm':
		e, rest, err := scanType(s[1:], basic)
		if err != nil {
			return "", "", err
		}
		return s[:1+len(e)], rest, nil
	case c == '(':
		i := 1
		for i < len(s) && s[i] != ')' {
			e, _, err := scanType(s[i:], basic)
			if err != nil {
				return "", "", err
			}
			i += len(e)
		}
		if i == len(s) {
			return "", "", fmt.Errorf("unterminated tuple type %q", s)
		}
		return s[:i+1], s[i+1:], nil
	case c == '{':
		k, rest, err := scanType(s[1:], basic)
		if err != nil {
			return "", "", err
		}
		if strings.IndexByte(basic, k[0]) < 0 {
			return "", "", fmt.Errorf("dict key type %q is not a basic type", k)
		}
		v, rest, err := scanType(rest, basic)
		if err != nil {
			return "", "", err
		}
		if rest == "" || rest[0] != '}' {
			return "", "", fmt.Errorf("unterminated dict entry type %q", s)
		}
		n := len(k) + len(v) + 2
		return s[:n], s[n:], nil
	}
	return "", "", fmt.Errorf("invalid GVariant type character %q", s[0])
}

func tupleTypes(t string) []string {
	if !strings.HasPrefix(t, "(") {
		return nil
	}
	return splitTypes(t[1 : len(t)-1])
}

func entryTypes(t string) (k, v string) {
	if !strings.HasPrefix(t, "{") {
		return "", ""
	}
	if ts := splitTypes(t[1 : len(t)-1]); len(ts) == 2 {
		return ts[0], ts[1]
	}
	return "", ""
}

// unify merges the types of two values that must have one type: * matches any type, N any number type and S any string type.
// A value without "just" also takes a maybe type, as in GLib, where only the first array item carries the type.
func unify(a, b string) (string, error) { return merge(a, b, true) }

// fit reads a value of type v as type want; a maybe value does not fit a type without the maybe.
func fit(v, want string) (string, error) { return merge(v, want, false) }

// merge unifies a and b; a bare a may take b's maybe, and with both the reverse holds too.
func merge(a, b string, both bool) (string, error) {
	switch {
	case a == b:
		return a, nil
	case a == "*" || a == "N" && isOneOf(b, numberTypes) || a == "S" && isOneOf(b, stringTypes):
		return b, nil
	case b == "*" || b == "N" && isOneOf(a, numberTypes) || b == "S" && isOneOf(a, stringTypes):
		return a, nil
	}
	mismatch := fmt.Errorf("types %s and %s do not match", a, b)
	if a == "" || b == "" {
		return "", mismatch
	}
	if (a[0] == 'm') != (b[0] == 'm') {
		if a[0] == 'm' {
			if !both {
				return "", mismatch
			}
			a, b = b, a
		}
		e, err := merge(a, b[1:], both)
		if err != nil {
			return "", mismatch
		}
		return "m" + e, nil
	}
	if a[0] != b[0] {
		return "", mismatch
	}
	switch a[0] {
	case 'a', 'm':
		e, err := merge(a[1:], b[1:], both)
		if err != nil {
			return "", mismatch
		}
		return a[:1] + e, nil
	case '(', '{':
		as, bs := splitTypes(a[1:len(a)-1]), splitTypes(b[1:len(b)-1])
		if len(as) != len(bs) {
			return "", mismatch
		}
		out := a[:1]
		for i := range as {
			u, err := merge(as[i], bs[i], both)
			if err != nil {
				return "", mismatch
			}
			out += u
		}
		return out + a[len(a)-1:], nil
	}
	return "", mismatch
}

func isOneOf(t, chars string) bool { return len(t) == 1 && strings.Contains(chars, t) }

// defaultTypes gives untyped numbers and strings the types GVariant text defaults them to.
func defaultTypes(t string) string { return strings.NewReplacer("N", "i", "S", "s").Replace(t) }
