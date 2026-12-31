package spec

import (
	"errors"
	"fmt"
	"strings"

	"msw/internal/ytree"
)

// SecretResolver reads secrets that reference a password store.
// An error wrapping ErrNoKey means the store could not decrypt the entry.
type SecretResolver interface {
	ResolveSecret(name string, s Secret) (string, error)
}

// UnresolvedSecret is the value of a password store secret in commands that do not need real values.
func UnresolvedSecret(backend string) string { return "ENC[msw:unresolved:" + backend + "]" }

// UnavailableSecret is the value of a password store secret that could not be decrypted.
func UnavailableSecret(backend string) string { return "ENC[msw:unavailable:" + backend + "]" }

// IsUnknownValue reports whether a sensitive value still holds ciphertext or a placeholder.
func IsUnknownValue(v string) bool { return strings.Contains(v, "ENC[") }

type secretResult struct {
	val string
	err error
}

type secretStore struct {
	resolver SecretResolver
	refs     map[string]Secret
	done     map[string]secretResult
	byPath   map[string]secretResult
}

func newSecretStore(r SecretResolver) *secretStore {
	return &secretStore{resolver: r, refs: map[string]Secret{}, done: map[string]secretResult{}, byPath: map[string]secretResult{}}
}

func (st *secretStore) add(name string, n *ytree.Node) error {
	var s Secret
	if err := ytree.Decode(n, &s); err != nil {
		return err
	}
	if !s.IsRef() {
		return ytree.Errorf(n.Pos, "secrets.%s: expected a string or a map with pass or passage", name)
	}
	st.refs[name] = s
	return nil
}

func (st *secretStore) value(name string) (string, error) {
	if r, ok := st.done[name]; ok {
		return r.val, r.err
	}
	s := st.refs[name]
	r := st.resolve(name, s)
	st.done[name] = r
	return r.val, r.err
}

func (st *secretStore) resolve(name string, s Secret) secretResult {
	if st.resolver == nil {
		return secretResult{val: UnresolvedSecret(s.Backend())}
	}
	if IsUnknownValue(s.Path()) || IsUnknownValue(s.Field) {
		return secretResult{val: UnavailableSecret(s.Backend())}
	}
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%s", s.Backend(), s.Path(), s.Line, s.Field)
	if r, ok := st.byPath[key]; ok {
		return r
	}
	v, err := st.resolver.ResolveSecret(name, s)
	r := secretResult{val: v}
	switch {
	case errors.Is(err, ErrNoKey):
		r.val = UnavailableSecret(s.Backend())
	case err != nil:
		r = secretResult{err: fmt.Errorf("secrets.%s (%s %s): %w", name, s.Backend(), s.Path(), err)}
	}
	st.byPath[key] = r
	return r
}

// SecretValue returns a secret's value, reading a password store reference on first use.
// The value starts with ENC[ when it cannot be decrypted or the command does not resolve references.
func (s *Spec) SecretValue(name string) (string, bool, error) {
	sec, ok := s.Secrets[name]
	if !ok {
		return "", false, nil
	}
	if !sec.IsRef() {
		return sec.Value, true, nil
	}
	if s.secrets == nil {
		return UnresolvedSecret(sec.Backend()), true, nil
	}
	if _, ok := s.secrets.refs[name]; !ok {
		s.secrets.refs[name] = sec
	}
	v, err := s.secrets.value(name)
	return v, true, err
}

// HasUnknown reports whether a sensitive value under the given tree path could not be decrypted.
func (s *Spec) HasUnknown(prefix ...string) bool {
	for _, p := range s.UnknownPaths {
		if len(p) >= len(prefix) && slicesEqual(p[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func unknownPaths(t *ytree.Node) [][]string {
	var out [][]string
	for _, e := range t.Entries {
		if e.Key == "secrets" || e.Key == "vars" {
			continue
		}
		e.Value.Walk(func(p []string, n *ytree.Node) bool {
			if n.IsScalar() && n.Sensitive && IsUnknownValue(n.Value) {
				out = append(out, append([]string{e.Key}, p...))
			}
			return true
		})
	}
	return out
}
