package secrets

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"filippo.io/age"

	"msw/internal/ytree"
)

type testKey struct {
	recipient string
	identity  string
}

func newKey(t *testing.T) testKey {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return testKey{recipient: id.Recipient().String(), identity: id.String()}
}

// isolateKeys hides every key source sops would otherwise find on this machine.
func isolateKeys(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	for _, k := range []string{"SOPS_AGE_KEY", "SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY_CMD", "SOPS_AGE_SSH_PRIVATE_KEY_FILE", "SOPS_AGE_SSH_PRIVATE_KEY_CMD", "SOPS_EDITOR", "EDITOR"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

// useKey isolates key sources and makes k the only available identity.
func useKey(t *testing.T, k testKey) {
	t.Helper()
	isolateKeys(t)
	t.Setenv("SOPS_AGE_KEY", k.identity)
}

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeSopsConfig(t *testing.T, dir string, rules ...string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, ".sops.yaml"), "creation_rules:\n"+strings.Join(rules, ""))
}

func rule(pathRegex, extra string, recipients ...string) string {
	return "  - path_regex: '" + pathRegex + "'\n" + extra + "    age: '" + strings.Join(recipients, ",") + "'\n"
}

func needSops(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sops"); err != nil {
		t.Skip("sops CLI not installed")
	}
}

func parseYAML(t *testing.T, data []byte) *ytree.Node {
	t.Helper()
	n, err := ytree.Parse("test.yaml", data)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}
	return n
}

func assertSameYAML(t *testing.T, got, want []byte) {
	t.Helper()
	g := parseYAML(t, got)
	g.Delete("sops")
	if !reflect.DeepEqual(g.Plain(), parseYAML(t, want).Plain()) {
		t.Fatalf("plaintext differs\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// encValues maps the key path of every ENC[...] value outside the sops metadata to its ciphertext.
func encValues(t *testing.T, data []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	parseYAML(t, data).Walk(func(p []string, n *ytree.Node) bool {
		if len(p) > 0 && p[0] == "sops" {
			return false
		}
		if n.IsScalar() && strings.HasPrefix(n.Value, "ENC[") {
			out[strings.Join(p, "/")] = n.Value
		}
		return true
	})
	return out
}
