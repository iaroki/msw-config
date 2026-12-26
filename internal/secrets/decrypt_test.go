package secrets

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/spec"
)

var _ spec.Decryptor = (*Decryptor)(nil)

const layerYAML = `kind: layer
version: 1
secrets:
  corp_repo_password: hunter2
  corp_api_token: tok-123
repos:
  apt:
    corp:
      uris: https://repo.example.corp/debian
`

func TestDecryptYAMLFull(t *testing.T) {
	k := newKey(t)
	useKey(t, k)
	enc := encryptFixture(t, FormatYAML, []byte(layerYAML), k.recipient, "")
	if !IsSopsFile("layer.sops.yaml", enc) {
		t.Fatal("encrypted layer not detected")
	}
	if strings.Contains(string(enc), "hunter2") || strings.Contains(string(enc), "repo.example.corp") {
		t.Fatalf("plaintext leaked:\n%s", enc)
	}
	got, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(layerYAML))
}

func TestDecryptYAMLEncryptedRegex(t *testing.T) {
	k := newKey(t)
	useKey(t, k)
	enc := encryptFixture(t, FormatYAML, []byte(layerYAML), k.recipient, "^(secrets|password|token|auth)$")
	tree := parseYAML(t, enc)
	if v := tree.Lookup("repos", "apt", "corp", "uris"); v == nil || v.Value != "https://repo.example.corp/debian" {
		t.Fatalf("structure should stay readable:\n%s", enc)
	}
	if v := tree.Lookup("secrets", "corp_repo_password"); v == nil || !strings.HasPrefix(v.Value, "ENC[") {
		t.Fatalf("secret not encrypted:\n%s", enc)
	}
	got, err := NewDecryptor("").Decrypt("layers/secrets.sops.yaml", enc)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(layerYAML))
	if p := spec.EncPaths(tree); len(p) != 2 {
		t.Fatalf("EncPaths = %v, want the two secrets", p)
	}
}

func TestDecryptFormats(t *testing.T) {
	k := newKey(t)
	useKey(t, k)
	binary := []byte("Host *\n  IdentityFile ~/.ssh/id_ed25519\n\x00\xff raw bytes\n")
	cases := []struct {
		name, path, format string
		plain              []byte
	}{
		{"binary", "files/ssh/config.sops", FormatBinary, binary},
		{"dotenv", "files/app.sops.env", FormatDotenv, []byte("TOKEN=abc\nPASSWORD=p@ss=word\n")},
		{"json", "files/app.sops.json", FormatJSON, []byte(`{"token": "abc", "nested": {"n": 1}}`)},
		{"ini", "files/app.sops.ini", FormatINI, []byte("[auth]\nuser = me\npassword = secret\n")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := FormatForPath(c.path); got != c.format {
				t.Fatalf("FormatForPath(%q) = %q, want %q", c.path, got, c.format)
			}
			enc := encryptFixture(t, c.format, c.plain, k.recipient, "")
			if !IsSopsFile(c.path, enc) {
				t.Fatalf("not detected as SOPS:\n%s", enc)
			}
			if IsSopsFile(c.path, c.plain) {
				t.Fatal("plaintext detected as SOPS")
			}
			got, err := DecryptFile(NewDecryptor(""), c.path, enc)
			if err != nil {
				t.Fatal(err)
			}
			switch c.format {
			case FormatBinary:
				if !bytes.Equal(got, c.plain) {
					t.Fatalf("got %q, want %q", got, c.plain)
				}
			case FormatJSON:
				for _, s := range []string{`"token": "abc"`, `"n": 1`} {
					if !strings.Contains(string(got), s) {
						t.Fatalf("missing %s in\n%s", s, got)
					}
				}
			case FormatINI:
				for _, s := range []string{"[auth]", "password", "secret"} {
					if !strings.Contains(string(got), s) {
						t.Fatalf("missing %s in\n%s", s, got)
					}
				}
			default:
				if string(got) != string(c.plain) {
					t.Fatalf("got %q, want %q", got, c.plain)
				}
			}
		})
	}
}

func TestDecryptMissingKey(t *testing.T) {
	owner, other := newKey(t), newKey(t)
	useKey(t, owner)
	enc := encryptFixture(t, FormatYAML, []byte(layerYAML), owner.recipient, "^secrets$")

	isolateKeys(t)
	_, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc)
	if !errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("no key: err = %v, want ErrNoKey", err)
	}
	if !strings.Contains(err.Error(), owner.recipient) {
		t.Fatalf("error should name the recipient: %v", err)
	}

	t.Setenv("SOPS_AGE_KEY", other.identity)
	if _, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc); !errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("wrong key: err = %v, want ErrNoKey", err)
	}

	t.Setenv("SOPS_AGE_KEY", owner.identity)
	if _, err := (&Decryptor{}).Decrypt("layer.sops.yaml", enc); !errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("disabled: err = %v, want ErrNoKey", err)
	}
	var nilDec *Decryptor
	if _, err := DecryptFile(nilDec, "layer.sops.yaml", enc); !errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("nil decryptor: err = %v, want ErrNoKey", err)
	}
}

func TestDecryptTamperedMAC(t *testing.T) {
	k := newKey(t)
	useKey(t, k)
	enc := encryptFixture(t, FormatYAML, []byte(layerYAML), k.recipient, "^secrets$")
	bad := bytes.Replace(enc, []byte("https://repo.example.corp/debian"), []byte("https://evil.example/debian"), 1)
	_, err := NewDecryptor("").Decrypt("layer.sops.yaml", bad)
	if err == nil || errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("tampered file: err = %v, want a MAC error", err)
	}
}

func TestDecryptIdentityFile(t *testing.T) {
	k := newKey(t)
	useKey(t, k)
	enc := encryptFixture(t, FormatYAML, []byte(layerYAML), k.recipient, "")
	isolateKeys(t)
	idFile := writeFile(t, filepath.Join(t.TempDir(), "keys.txt"), "# test\n"+k.identity+"\n")
	got, err := NewDecryptor(idFile).Decrypt("layer.sops.yaml", enc)
	if err != nil {
		t.Fatal(err)
	}
	assertSameYAML(t, got, []byte(layerYAML))
	if os.Getenv("SOPS_AGE_KEY_FILE") != idFile {
		t.Fatalf("SOPS_AGE_KEY_FILE = %q, want %q", os.Getenv("SOPS_AGE_KEY_FILE"), idFile)
	}
}

func TestIsSopsFileNegative(t *testing.T) {
	cases := map[string]string{
		"plain.yaml":       "kind: spec\nsops: notamap\n",
		"nomac.yaml":       "kind: spec\nsops:\n  version: 3.9.0\n",
		"broken.yaml":      "sops: [\n",
		"plain.json":       `{"sops": {"version": "3"}}`,
		"plain.env":        "SOPS_MAC=x\nsops_version=1\n",
		"plain.ini":        "[auth]\nmac = 1\n[sops]\nversion = 3\n",
		"config.sops":      `{"sops": {"mac": "x"}}`,
		"random.bin":       "\x00\x01sops\xff",
		"nosopsword.yaml":  "kind: layer\n",
		"jsonarray.sops":   `[{"data": 1, "sops": {"mac": "x"}}]`,
		"yamlbinary.sops":  "data: x\nsops:\n  mac: y\n",
		"emptyfile.ini":    "",
		"wrongcase.ENV":    "sops_mac=x\n",
		"sectionless.ini":  "mac = x\n",
		"dotenv-mid.env":   "A=1\n#sops_mac=x\n",
		"trailing.json":    `{"sops": {"mac": "x"}} trailing`,
		"sopsinvalue.yaml": "key: sops\nmac: x\n",
	}
	for name, data := range cases {
		if IsSopsFile(name, []byte(data)) {
			t.Errorf("IsSopsFile(%q) = true", name)
		}
	}
	positives := map[string]string{
		"a.yml":       "kind: layer\nsops:\n  mac: ENC[x]\n",
		"a.env":       "A=ENC[x]\nsops_mac=ENC[y]\n",
		"a.ini":       "[auth]\na = ENC[x]\n\n[sops]\nversion = 3\nmac = ENC[y]\n",
		"config.sops": "{\n\t\"data\": \"ENC[x]\",\n\t\"sops\": {\"mac\": \"ENC[y]\"}\n}",
	}
	for name, data := range positives {
		if !IsSopsFile(name, []byte(data)) {
			t.Errorf("IsSopsFile(%q) = false", name)
		}
	}
}

func TestDecryptKeySources(t *testing.T) {
	k := newKey(t)
	cases := map[string]func(t *testing.T){
		"SOPS_AGE_KEY_FILE": func(t *testing.T) {
			t.Setenv("SOPS_AGE_KEY_FILE", writeFile(t, filepath.Join(t.TempDir(), "keys.txt"), k.identity+"\n"))
		},
		"SOPS_AGE_KEY_CMD": func(t *testing.T) {
			script := writeFile(t, filepath.Join(t.TempDir(), "key.sh"), "#!/bin/sh\necho '"+k.identity+"'\n")
			if err := os.Chmod(script, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SOPS_AGE_KEY_CMD", script)
		},
		"default key file": func(t *testing.T) {
			writeFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "sops", "age", "keys.txt"), k.identity+"\n")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			useKey(t, k)
			enc := encryptFixture(t, FormatYAML, []byte(layerYAML), k.recipient, "^secrets$")
			isolateKeys(t)
			if _, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc); !errors.Is(err, spec.ErrNoKey) {
				t.Fatalf("before setup: err = %v, want ErrNoKey", err)
			}
			setup(t)
			got, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc)
			if err != nil {
				t.Fatal(err)
			}
			assertSameYAML(t, got, []byte(layerYAML))
		})
	}
}

func TestDecryptSSHKey(t *testing.T) {
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen not installed")
	}
	isolateKeys(t)
	key := filepath.Join(os.Getenv("HOME"), ".ssh", "id_ed25519")
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	recipient := strings.TrimSpace(string(pub))

	enc := encryptFixture(t, FormatYAML, []byte(layerYAML), recipient, "")
	got, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc)
	if err != nil {
		t.Fatalf("~/.ssh/id_ed25519: %v", err)
	}
	assertSameYAML(t, got, []byte(layerYAML))

	moved := filepath.Join(t.TempDir(), "deploy_key")
	if err := os.Rename(key, moved); err != nil {
		t.Fatal(err)
	}
	enc = encryptFixture(t, FormatYAML, []byte(layerYAML), recipient, "")
	if _, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc); !errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("key moved away: err = %v, want ErrNoKey", err)
	}
	t.Setenv("SOPS_AGE_SSH_PRIVATE_KEY_FILE", moved)
	if _, err := NewDecryptor("").Decrypt("layer.sops.yaml", enc); err != nil {
		t.Fatalf("SOPS_AGE_SSH_PRIVATE_KEY_FILE: %v", err)
	}
}
