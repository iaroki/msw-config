//go:build nosopslib

package secrets

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptYAMLWithCLI(t *testing.T) {
	needSops(t)
	k := newKey(t)
	useKey(t, k)
	dir := t.TempDir()
	writeSopsConfig(t, dir, rule(`\.state\.yaml$`, "", k.recipient))
	path := filepath.Join(dir, "debian.state.yaml")
	plain := "---\nkind: \"state\"\nversion: 1\nserial: 3\nhost:\n  hostname: \"debian\"\n"

	enc1, err := EncryptYAML([]byte(plain), nil, EncryptOptions{FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	tree := parseYAML(t, enc1)
	if v := tree.Get("serial"); v == nil || v.Value != "3" {
		t.Fatalf("serial should stay plaintext:\n%s", enc1)
	}
	if v := tree.Lookup("host", "hostname"); v == nil || !strings.HasPrefix(v.Value, "ENC[") {
		t.Fatalf("hostname should be encrypted:\n%s", enc1)
	}
	got, err := DecryptYAML(NewDecryptor(""), path, enc1)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(plain))

	enc2, err := EncryptYAML([]byte(plain), enc1, EncryptOptions{FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if encValues(t, enc2)["host/hostname"] == encValues(t, enc1)["host/hostname"] {
		t.Fatal("the CLI build re-encrypts every value")
	}

	elsewhere := filepath.Join(t.TempDir(), "remote", "x.state.yaml")
	enc3, err := EncryptYAML([]byte(plain), nil, EncryptOptions{FilePath: elsewhere, ConfigPath: filepath.Join(dir, ".sops.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(enc3), k.recipient) {
		t.Fatalf("explicit config not used:\n%s", enc3)
	}
}
