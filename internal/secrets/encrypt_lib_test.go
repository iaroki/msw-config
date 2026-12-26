//go:build !nosopslib

package secrets

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/spec"
	"msw/internal/yamlout"
)

const statePlain = `---
# Managed by msw. Change it with "msw state ...", not by hand.
kind: "state"
version: 1
lineage: "2b9f6c1e-8d0a-4f4e-9a51-7b3c0e2d9f10"
serial: 17
spec: "debian.yaml"
host:
  hostname: "debian"
  machine: "sha256:4be1c0"
resources:
  dconf:
    /org/gnome/desktop/interface/enable-animations:
      value: "false"
      previous: "true"
  files:
    "~/.ssh/config":
      method: "copy"
      sensitive: true
      source_sha256: "c0ff"
      hmac: "hmac-sha256:7d1e"
      mode: "0600"
  packages.brew:
    neovim:
      origin: "created"
      pin: "0.11.*"
    ripgrep:
      origin: "created"
      pin: "14.*"
  services:  # comments are dropped
    keyd:
      enabled: true
      ports:
        # http
        - 80
        - 443
        - 80
`

type stateRepo struct {
	dir, path string
	key       testKey
}

func newStateRepo(t *testing.T, extraRule string) stateRepo {
	t.Helper()
	k := newKey(t)
	useKey(t, k)
	dir := t.TempDir()
	writeSopsConfig(t, dir, rule(`\.state\.yaml$`, extraRule, k.recipient), rule(`.*`, "", newKey(t).recipient))
	return stateRepo{dir: dir, path: filepath.Join(dir, "hosts", "debian.state.yaml"), key: k}
}

func (r stateRepo) encrypt(t *testing.T, plain string, prev []byte, rotate bool) []byte {
	t.Helper()
	out, err := EncryptYAML([]byte(plain), prev, EncryptOptions{FilePath: r.path, Rotate: rotate})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEncryptYAMLFresh(t *testing.T) {
	r := newStateRepo(t, "")
	enc := r.encrypt(t, statePlain, nil, false)
	tree := parseYAML(t, enc)
	for _, k := range []string{"kind", "version", "lineage", "serial"} {
		if v := tree.Get(k); v == nil || strings.HasPrefix(v.Value, "ENC[") {
			t.Errorf("%s should stay plaintext:\n%s", k, enc)
		}
	}
	for _, p := range [][]string{{"spec"}, {"host", "hostname"}, {"resources", "files", "~/.ssh/config", "source_sha256"}, {"resources", "services", "keyd", "enabled"}} {
		if v := tree.Lookup(p...); v == nil || !strings.HasPrefix(v.Value, "ENC[") {
			t.Errorf("%v should be encrypted:\n%s", p, enc)
		}
	}
	if tree.Lookup("resources", "packages.brew", "neovim") == nil {
		t.Error("resource addresses should stay readable")
	}
	for _, l := range strings.Split(string(enc), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			t.Errorf("comment kept in encrypted state: %s", l)
		}
	}
	if !strings.Contains(string(enc), r.key.recipient) {
		t.Fatalf("recipient from .sops.yaml missing:\n%s", enc)
	}
	got, err := DecryptYAML(NewDecryptor(""), r.path, enc)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(statePlain))
}

func TestEncryptYAMLStable(t *testing.T) {
	r := newStateRepo(t, "")
	enc1 := r.encrypt(t, statePlain, nil, false)
	plain2 := strings.Replace(statePlain, `origin: "created"`+"\n      pin: \"0.11.*\"", `origin: "adopted"`+"\n      pin: \"0.11.*\"", 1)
	if plain2 == statePlain {
		t.Fatal("test edit did not apply")
	}
	enc2 := r.encrypt(t, plain2, enc1, false)

	v1, v2 := encValues(t, enc1), encValues(t, enc2)
	changed := "resources/packages.brew/neovim/origin"
	if len(v1) != len(v2) || len(v1) < 10 {
		t.Fatalf("ENC values: %d before, %d after", len(v1), len(v2))
	}
	for p, c := range v1 {
		if p == changed {
			if v2[p] == c {
				t.Errorf("%s: changed value kept its ciphertext", p)
			}
			continue
		}
		if v2[p] != c {
			t.Errorf("%s: unchanged value got new ciphertext", p)
		}
	}

	l1, l2 := strings.Split(string(enc1), "\n"), strings.Split(string(enc2), "\n")
	if len(l1) != len(l2) {
		t.Fatalf("line count changed: %d -> %d", len(l1), len(l2))
	}
	var diff []string
	for i := range l1 {
		if l1[i] != l2[i] {
			diff = append(diff, strings.TrimSpace(l2[i]))
		}
	}
	if len(diff) < 2 || len(diff) > 3 {
		t.Fatalf("want the changed leaf, mac and maybe lastmodified to differ, got %d lines:\n%s", len(diff), strings.Join(diff, "\n"))
	}
	for _, d := range diff {
		if !strings.HasPrefix(d, "origin:") && !strings.HasPrefix(d, "mac:") && !strings.HasPrefix(d, "lastmodified:") {
			t.Errorf("unexpected changed line: %s", d)
		}
	}

	got, err := DecryptYAML(NewDecryptor(""), r.path, enc2)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(plain2))

	if _, err := exec.LookPath("sops"); err == nil {
		path := writeFile(t, r.path, string(enc2))
		out, err := (&CLI{}).Decrypt(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		assertSameYAML(t, out, []byte(plain2))
	}
}

func TestEncryptYAMLUnchangedReturnsPrev(t *testing.T) {
	r := newStateRepo(t, "")
	enc1 := r.encrypt(t, statePlain, nil, false)
	enc2 := r.encrypt(t, statePlain, enc1, false)
	if !bytes.Equal(enc1, enc2) {
		t.Fatal("unchanged plaintext should return prev byte for byte")
	}
}

func TestEncryptYAMLKeyPathIsPartOfCiphertext(t *testing.T) {
	r := newStateRepo(t, "")
	enc1 := r.encrypt(t, statePlain, nil, false)
	plain2 := strings.Replace(statePlain, "    ripgrep:", "    fd:", 1)
	enc2 := r.encrypt(t, plain2, enc1, false)
	v1, v2 := encValues(t, enc1), encValues(t, enc2)
	if v2["resources/packages.brew/fd/origin"] == v1["resources/packages.brew/ripgrep/origin"] {
		t.Fatal("a value under a new key path must not reuse ciphertext bound to the old path")
	}
	if v2["resources/packages.brew/neovim/origin"] != v1["resources/packages.brew/neovim/origin"] {
		t.Fatal("untouched sibling changed")
	}
	got, err := DecryptYAML(NewDecryptor(""), r.path, enc2)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(plain2))
}

func TestEncryptYAMLRotate(t *testing.T) {
	r := newStateRepo(t, "")
	enc1 := r.encrypt(t, statePlain, nil, false)
	enc2 := r.encrypt(t, statePlain, enc1, true)
	v1, v2 := encValues(t, enc1), encValues(t, enc2)
	for p, c := range v1 {
		if v2[p] == c {
			t.Errorf("%s: rotate kept the old ciphertext", p)
		}
	}
	if a, b := parseYAML(t, enc1).Lookup("sops", "age"), parseYAML(t, enc2).Lookup("sops", "age"); a == nil || b == nil || a.Items[0].Get("enc").Value == b.Items[0].Get("enc").Value {
		t.Fatal("rotate should wrap a new data key")
	}
	got, err := DecryptYAML(NewDecryptor(""), r.path, enc2)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(statePlain))
}

func TestEncryptYAMLPrevNotReusable(t *testing.T) {
	r := newStateRepo(t, "")
	for name, prev := range map[string][]byte{
		"plaintext": []byte(statePlain),
		"garbage":   []byte("\x00not yaml sops"),
	} {
		t.Run(name, func(t *testing.T) {
			enc := r.encrypt(t, statePlain, prev, false)
			got, err := DecryptYAML(NewDecryptor(""), r.path, enc)
			if err != nil {
				t.Fatal(err)
			}
			assertSameYAML(t, got, []byte(statePlain))
		})
	}

	t.Run("foreign key", func(t *testing.T) {
		foreign := newKey(t)
		prev := encryptFixture(t, FormatYAML, []byte(statePlain), foreign.recipient, "")
		enc := r.encrypt(t, statePlain, prev, false)
		if strings.Contains(string(enc), foreign.recipient) || !strings.Contains(string(enc), r.key.recipient) {
			t.Fatalf("expected a fresh encryption for the .sops.yaml recipient:\n%s", enc)
		}
	})
}

func TestEncryptYAMLIgnoresRuleSelection(t *testing.T) {
	r := newStateRepo(t, "    encrypted_regex: '^secrets$'\n")
	enc := r.encrypt(t, statePlain, nil, false)
	tree := parseYAML(t, enc)
	if v := tree.Lookup("host", "hostname"); v == nil || !strings.HasPrefix(v.Value, "ENC[") {
		t.Fatalf("encrypted_regex from the rule must not apply to state:\n%s", enc)
	}
	if v := tree.Lookup("sops", "encrypted_regex"); v != nil {
		t.Fatalf("metadata should only carry unencrypted_regex:\n%s", enc)
	}
}

func TestEncryptYAMLErrors(t *testing.T) {
	r := newStateRepo(t, "")
	if _, err := EncryptYAML([]byte(statePlain), nil, EncryptOptions{}); err == nil {
		t.Error("missing FilePath: want error")
	}
	if _, err := EncryptYAML([]byte(statePlain), nil, EncryptOptions{FilePath: r.path, UnencryptedRegex: "("}); err == nil {
		t.Error("bad regex: want error")
	}
	if _, err := EncryptYAML([]byte(statePlain), nil, EncryptOptions{FilePath: filepath.Join(t.TempDir(), "x.state.yaml"), ConfigPath: filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Error("missing config: want error")
	}
	writeSopsConfig(t, r.dir, rule(`^other/`, "", r.key.recipient))
	if _, err := EncryptYAML([]byte(statePlain), nil, EncryptOptions{FilePath: r.path}); err == nil {
		t.Error("no matching rule: want error")
	}
	enc := encryptFixture(t, FormatYAML, []byte(statePlain), r.key.recipient, "")
	if _, err := EncryptYAML(enc, nil, EncryptOptions{FilePath: r.path}); err == nil {
		t.Error("already encrypted plaintext: want error")
	}
}

func TestEncryptYAMLExplicitConfig(t *testing.T) {
	k := newKey(t)
	useKey(t, k)
	conf := t.TempDir()
	writeSopsConfig(t, conf, rule(`state\.yaml$`, "", k.recipient))
	path := filepath.Join(t.TempDir(), "remote", "x.state.yaml")
	enc, err := EncryptYAML([]byte(statePlain), nil, EncryptOptions{FilePath: path, ConfigPath: filepath.Join(conf, ".sops.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	isolateKeys(t)
	if _, err := DecryptYAML(NewDecryptor(""), path, enc); !errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("err = %v, want ErrNoKey", err)
	}
}

func TestEncryptYAMLSurvivesRestyle(t *testing.T) {
	r := newStateRepo(t, "")
	restyle := func(b []byte) []byte { return yamlout.Marshal(parseYAML(t, b)) }
	enc1 := restyle(r.encrypt(t, statePlain, nil, false))
	got, err := DecryptYAML(NewDecryptor(""), r.path, enc1)
	if err != nil {
		t.Fatalf("restyled state does not decrypt: %v\n%s", err, enc1)
	}
	assertSameYAML(t, got, []byte(statePlain))

	plain2 := strings.Replace(statePlain, `hostname: "debian"`, `hostname: "debian2"`, 1)
	enc2 := restyle(r.encrypt(t, plain2, enc1, false))
	v1, v2 := encValues(t, enc1), encValues(t, enc2)
	for p, c := range v1 {
		if (v2[p] == c) == (p == "host/hostname") {
			t.Errorf("%s: unexpected ciphertext reuse state", p)
		}
	}
	got, err = DecryptYAML(NewDecryptor(""), r.path, enc2)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(plain2))
}

func TestEncryptYAMLReusesUnwrappedKey(t *testing.T) {
	r := newStateRepo(t, "")
	enc1 := r.encrypt(t, statePlain, nil, false)
	if _, err := DecryptYAML(NewDecryptor(""), r.path, enc1); err != nil {
		t.Fatal(err)
	}
	isolateKeys(t)
	plain2 := strings.Replace(statePlain, `mode: "0600"`, `mode: "0640"`, 1)
	enc2 := r.encrypt(t, plain2, enc1, false)
	if encValues(t, enc2)["host/hostname"] != encValues(t, enc1)["host/hostname"] {
		t.Fatal("state read earlier in the run should re-encrypt stably without asking for the key again")
	}
}

func TestDecryptBlankKeyCommand(t *testing.T) {
	k := newKey(t)
	useKey(t, k)
	enc := encryptFixture(t, FormatYAML, []byte(layerYAML), k.recipient, "")
	t.Setenv("SOPS_AGE_KEY_CMD", " ")
	t.Setenv("SOPS_AGE_SSH_PRIVATE_KEY_CMD", "")
	got, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(layerYAML))
}
