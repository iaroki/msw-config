package spec

import (
	"maps"
	"slices"
	"strings"

	"msw/internal/facts"
	"msw/internal/ytree"
)

// noInterp lists top-level keys whose values are not interpolated by the main walk.
var noInterp = map[string]bool{"secrets": true, "match": true, "vars": true}

type interp struct {
	vars    map[string]*ytree.Node
	secrets map[string]*ytree.Node
	// plaintext names the secrets whose winning value was not SOPS-encrypted.
	plaintext map[string]bool
	facts     facts.Facts
	env       func(string) (string, bool)
	store     *secretStore
	// done marks vars that are already expanded, so "$${" escapes are not expanded twice.
	done map[string]bool
}

// newInterp collects vars and secrets from file trees in precedence order (later wins), then --var,
// and expands every var so a cycle or an unknown reference is reported even when nothing uses it.
func newInterp(trees []*ytree.Node, opts Options) (*interp, error) {
	in := &interp{vars: map[string]*ytree.Node{}, secrets: map[string]*ytree.Node{}, plaintext: map[string]bool{}, facts: opts.Facts, env: opts.Env, done: map[string]bool{}, store: newSecretStore(opts.SecretResolver)}
	for _, t := range trees {
		if v := t.Get("vars"); v.IsMap() {
			for _, e := range v.Entries {
				in.vars[e.Key] = e.Value
			}
		}
		if s := t.Get("secrets"); s.IsMap() {
			for _, e := range s.Entries {
				switch {
				case e.Value.IsMap():
					if err := in.store.add(e.Key, e.Value); err != nil {
						return nil, err
					}
					in.plaintext[e.Key] = false
				case e.Value.IsScalar():
					delete(in.store.refs, e.Key)
					in.plaintext[e.Key] = !e.Value.Sensitive
					e.Value.Sensitive = true
				default:
					return nil, ytree.Errorf(e.Value.Pos, "secrets.%s: expected a string or a map with pass or passage", e.Key)
				}
				in.secrets[e.Key] = e.Value
			}
		}
	}
	for k, v := range opts.Vars {
		n := ytree.NewString(v)
		n.Pos = ytree.Pos{File: "--var " + k}
		in.vars[k] = n
	}
	for _, name := range slices.Sorted(maps.Keys(in.vars)) {
		// Decoding reports non-scalar vars with their position.
		if in.vars[name].IsScalar() {
			if _, _, err := in.lookupVar(name, in.vars[name].Pos, nil); err != nil {
				return nil, err
			}
		}
	}
	return in, nil
}

// expandTree interpolates the values of one file tree in place.
func (in *interp) expandTree(t *ytree.Node) error {
	for _, e := range t.Entries {
		if noInterp[e.Key] {
			continue
		}
		var err error
		e.Value.Walk(func(_ []string, c *ytree.Node) bool {
			if err == nil {
				err = in.expandNode(c, nil)
			}
			return err == nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (in *interp) expandNode(n *ytree.Node, stack []string) error {
	if !n.IsString() || !strings.Contains(n.Value, "$") {
		return nil
	}
	s, sens, err := in.expand(n.Value, n.Pos, stack)
	if err != nil {
		return err
	}
	n.Value = s
	n.Sensitive = n.Sensitive || sens
	return nil
}

// expand replaces ${...} references; "$${" is a literal "${".
func (in *interp) expand(s string, pos ytree.Pos, stack []string) (string, bool, error) {
	var b strings.Builder
	sensitive := false
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") {
			b.WriteString("${")
			i += 3
			continue
		}
		if !strings.HasPrefix(s[i:], "${") {
			b.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i:], '}')
		if end < 0 {
			return "", false, ytree.Errorf(pos, "unterminated ${ in %q", s)
		}
		val, sens, err := in.lookup(strings.TrimSpace(s[i+2:i+end]), pos, stack)
		if err != nil {
			return "", false, err
		}
		sensitive = sensitive || sens
		b.WriteString(val)
		i += end + 1
	}
	return b.String(), sensitive, nil
}

func (in *interp) lookup(ref string, pos ytree.Pos, stack []string) (string, bool, error) {
	if name, ok := strings.CutPrefix(ref, "facts."); ok {
		v, ok := in.facts.Value(name)
		if !ok {
			return "", false, ytree.Errorf(pos, "unknown fact ${%s}", ref)
		}
		return v, false, nil
	}
	if name, ok := strings.CutPrefix(ref, "env."); ok {
		v, ok := in.env(name)
		if !ok {
			return "", false, ytree.Errorf(pos, "environment variable %s is not set (${%s})", name, ref)
		}
		return v, false, nil
	}
	if name, ok := strings.CutPrefix(ref, "secret."); ok {
		n, ok := in.secrets[name]
		if !ok {
			return "", false, ytree.Errorf(pos, "unknown secret ${%s}; define it in a secrets: map", ref)
		}
		if n.IsMap() {
			v, err := in.store.value(name)
			if err != nil {
				return "", false, ytree.Errorf(pos, "%v", err)
			}
			return v, true, nil
		}
		return n.Value, true, nil
	}
	return in.lookupVar(ref, pos, stack)
}

func (in *interp) lookupVar(name string, pos ytree.Pos, stack []string) (string, bool, error) {
	n, ok := in.vars[name]
	if !ok {
		return "", false, ytree.Errorf(pos, "unknown variable ${%s}", name)
	}
	if !n.IsScalar() {
		return "", false, ytree.Errorf(n.Pos, "vars.%s: expected a string, got %s", name, n.KindName())
	}
	if !in.done[name] {
		if slices.Contains(stack, name) {
			return "", false, ytree.Errorf(pos, "variable cycle: %s -> %s", strings.Join(stack, " -> "), name)
		}
		if err := in.expandNode(n, append(stack, name)); err != nil {
			return "", false, err
		}
		in.done[name] = true
	}
	return n.Value, n.Sensitive, nil
}
