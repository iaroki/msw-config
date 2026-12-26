package spec

import (
	"path"
	"slices"
	"strings"

	"msw/internal/facts"
	"msw/internal/ytree"
)

var whenKeys = []string{"os", "distro", "desktop", "hostname", "arch", "codename", "version", "wsl", "user"}

// EvalWhen evaluates a condition map: keys combine with AND, a list means OR,
// values are globs and "!" negates.
func EvalWhen(n *ytree.Node, f facts.Facts) (bool, error) {
	if n.IsNull() {
		return true, nil
	}
	if !n.IsMap() {
		return false, ytree.Errorf(n.Pos, "when: expected a map of conditions")
	}
	for _, e := range n.Entries {
		ok, err := evalKey(e, f)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func evalKey(e *ytree.Entry, f facts.Facts) (bool, error) {
	if !slices.Contains(whenKeys, e.Key) {
		return false, ytree.Errorf(e.KeyPos, "when: unknown condition %q (allowed: %s)", e.Key, strings.Join(whenKeys, ", "))
	}
	if e.Key == "wsl" {
		if !e.Value.IsScalar() || e.Value.Type != ytree.BoolType {
			return false, ytree.Errorf(e.Value.Pos, "when.wsl: expected true or false")
		}
		return (e.Value.Value == "true") == f.WSL, nil
	}
	var pats []*ytree.Node
	switch {
	case e.Value.IsSeq():
		pats = e.Value.Items
	case e.Value.IsScalar():
		pats = []*ytree.Node{e.Value}
	default:
		return false, ytree.Errorf(e.Value.Pos, "when.%s: expected a string or a list of strings", e.Key)
	}
	values := factValues(e.Key, f)
	// A list is OR over positive patterns; negated patterns must all hold.
	anyPositive, matchedPositive := false, false
	for _, p := range pats {
		if !p.IsScalar() {
			return false, ytree.Errorf(p.Pos, "when.%s: expected a string", e.Key)
		}
		pat := p.Value
		neg := strings.HasPrefix(pat, "!")
		pat = strings.TrimPrefix(pat, "!")
		m := false
		for _, v := range values {
			ok, err := path.Match(pat, v)
			if err != nil {
				return false, ytree.Errorf(p.Pos, "when.%s: bad pattern %q", e.Key, p.Value)
			}
			m = m || ok
		}
		if neg {
			if m {
				return false, nil
			}
			continue
		}
		anyPositive = true
		if m {
			matchedPositive = true
		}
	}
	return !anyPositive || matchedPositive, nil
}

func factValues(key string, f facts.Facts) []string {
	switch key {
	case "distro":
		return append([]string{f.Distro}, f.IDLike...)
	case "os":
		if f.OS == "darwin" {
			return []string{"darwin", "macos"}
		}
		return []string{f.OS}
	}
	v, _ := f.Value(key)
	return []string{v}
}

// resolvePerDistro picks the value of a per-distro map ({debian: "x", fedora: "y"}).
// ok is false when no key matches this machine.
func resolvePerDistro(n *ytree.Node, f facts.Facts) (*ytree.Node, bool) {
	for _, c := range f.DistroCandidates() {
		if v := n.Get(c); v != nil {
			return v, true
		}
	}
	if v := n.Get("default"); v != nil {
		return v, true
	}
	return nil, false
}

// describeWhen renders a condition map for messages, e.g. "os=linux, distro=debian|ubuntu".
func describeWhen(n *ytree.Node) string {
	parts := []string{}
	for _, e := range n.Entries {
		v := e.Value.Value
		if e.Value.IsSeq() {
			vs := []string{}
			for _, it := range e.Value.Items {
				vs = append(vs, it.Value)
			}
			v = strings.Join(vs, "|")
		}
		parts = append(parts, e.Key+"="+v)
	}
	return strings.Join(parts, ", ")
}
