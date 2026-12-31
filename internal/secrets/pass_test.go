package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/spec"
)

const passStub = `#!/bin/sh
echo "$@" >> "$(dirname "$0")/calls"
case "$3" in
  dev/token) printf 's3cret\nsecond line\nlogin: alice\nurl: https://x\n' ;;
  locked) echo "gpg: decryption failed: No secret key" >&2; exit 2 ;;
  broken) echo "something else" >&2; exit 1 ;;
  *) echo "Error: $3 is not in the password store." >&2; exit 1 ;;
esac
`

func passFixture(t *testing.T) (*PassResolver, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "pass")
	if err := os.WriteFile(bin, []byte(passStub), 0o755); err != nil {
		t.Fatal(err)
	}
	var seen []string
	r := &PassResolver{
		Binary:    func(string) (string, error) { return bin, nil },
		Sensitive: func(s string) { seen = append(seen, s) },
	}
	return r, dir
}

func TestPassResolver(t *testing.T) {
	r, dir := passFixture(t)
	cases := []struct {
		sec  spec.Secret
		want string
	}{
		{spec.Secret{Pass: "dev/token"}, "s3cret"},
		{spec.Secret{Pass: "dev/token", Line: 2}, "second line"},
		{spec.Secret{Pass: "dev/token", Field: "Login"}, "alice"},
		{spec.Secret{Pass: "dev/token", Field: "url"}, "https://x"},
	}
	for _, c := range cases {
		got, err := r.ResolveSecret("x", c.sec)
		if err != nil || got != c.want {
			t.Errorf("%+v: got %q, %v", c.sec, got, err)
		}
	}
	if r.Calls() != 1 {
		t.Errorf("one store call per entry, got %d", r.Calls())
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.TrimSpace(string(calls)) != "show -- dev/token" {
		t.Errorf("argv: %q", calls)
	}
	if _, err := r.ResolveSecret("x", spec.Secret{Pass: "dev/token", Line: 9}); err == nil || !strings.Contains(err.Error(), "no line 9") {
		t.Errorf("missing line: %v", err)
	}
	if _, err := r.ResolveSecret("x", spec.Secret{Pass: "dev/token", Field: "nope"}); err == nil {
		t.Error("missing field")
	}
}

func TestPassResolverErrors(t *testing.T) {
	r, _ := passFixture(t)
	if _, err := r.ResolveSecret("x", spec.Secret{Pass: "missing"}); err == nil || !strings.Contains(err.Error(), `no entry "missing"`) {
		t.Errorf("missing entry: %v", err)
	}
	if _, err := r.ResolveSecret("x", spec.Secret{Pass: "locked"}); !errors.Is(err, spec.ErrNoKey) {
		t.Errorf("decryption failure must be ErrNoKey: %v", err)
	}
	if _, err := r.ResolveSecret("x", spec.Secret{Pass: "broken"}); err == nil || errors.Is(err, spec.ErrNoKey) {
		t.Errorf("other failure: %v", err)
	}
	r.Binary = func(string) (string, error) { return filepath.Join(t.TempDir(), "nope"), nil }
	if _, err := r.ResolveSecret("x", spec.Secret{Passage: "a"}); err == nil || !strings.Contains(err.Error(), "passage is not installed") {
		t.Errorf("missing binary: %v", err)
	}
}
