package cli

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"msw/internal/secrets"
)

const canary = "canary-7f3a9c2e-plaintext"

func TestNoPlaintextLeaks(t *testing.T) {
	e := newEnv(t)
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY_CMD", "SOPS_AGE_SSH_PRIVATE_KEY_FILE"} {
		t.Setenv(k, "")
	}
	t.Setenv("SOPS_AGE_KEY", id.String())
	rules := "---\ncreation_rules:\n  - path_regex: \"\\\\.sops\\\\.yaml$|\\\\.state\\\\.yaml$\"\n    age: \"" + id.Recipient().String() + "\"\n"
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(e.dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".sops.yaml", rules)
	plain := "---\nkind: \"layer\"\nversion: 1\nsecrets:\n  token: \"" + canary + "\"\n"
	enc, err := secrets.EncryptYAML([]byte(plain), nil, secrets.EncryptOptions{FilePath: filepath.Join(e.dir, "layers", "secrets.sops.yaml"), UnencryptedRegex: "^(kind|version)$"})
	if err != nil {
		t.Fatal(err)
	}
	write("layers/secrets.sops.yaml", string(enc))
	if strings.Contains(string(enc), canary) {
		t.Fatal("fixture not encrypted")
	}
	write("files/netrc.tmpl", "machine example.com password {{ secret \"token\" }}\n")
	home := filepath.Join(e.dir, "home")
	e.facts.Home = home
	sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\nfiles:\n  user:\n    files/netrc.tmpl:\n      dest: \"~/.netrc\"\n      method: \"template\"\npackages:\n  system:\n    install:\n      - \"htop\"\n")

	var outputs []string
	for _, args := range [][]string{
		{"plan", "-s", sp},
		{"plan", "-s", sp, "--output", "json"},
		{"plan", "-s", sp, "--out", filepath.Join(e.dir, "saved-plan.yaml")},
		{"apply", "-s", sp, "-vv"},
		{"render", "-s", sp},
		{"plan", "-s", sp, "-vv"},
	} {
		out, code := e.run(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, out)
		}
		outputs = append(outputs, out)
	}
	got, err := os.ReadFile(filepath.Join(home, ".netrc"))
	if err != nil || !strings.Contains(string(got), canary) {
		t.Fatalf("template not rendered with the secret: %q %v", got, err)
	}
	if info, _ := os.Stat(filepath.Join(home, ".netrc")); info.Mode().Perm() != 0o600 {
		t.Fatalf("sensitive file mode %v", info.Mode().Perm())
	}
	for i, o := range outputs {
		if strings.Contains(o, canary) {
			t.Fatalf("output %d leaks the secret:\n%s", i, o)
		}
	}
	logs, _ := filepath.Glob(filepath.Join(e.dir, "state", "msw", "logs", "*.log"))
	logged := false
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		logged = logged || strings.Contains(string(b), "cmd=")
	}
	if !logged {
		t.Fatalf("no command was logged in %v, so the log check below proves nothing", logs)
	}
	err = filepath.WalkDir(e.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == filepath.Join(home, ".netrc") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), canary) {
			t.Errorf("%s contains the plaintext secret", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
