package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/secrets"
)

func writeTestFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func encryptLayer(t *testing.T, path, plain string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	enc, err := secrets.EncryptYAML([]byte(plain), nil, secrets.EncryptOptions{FilePath: path})
	if err != nil {
		if _, lerr := exec.LookPath("sops"); lerr != nil {
			t.Skipf("cannot encrypt without the sops CLI in this build: %v", err)
		}
		t.Fatal(err)
	}
	return writeTestFile(t, path, string(enc))
}

func sopsRules(recipient string) string {
	return "---\ncreation_rules:\n" +
		"  - path_regex: \"files/.*\\\\.sops$\"\n    age: \"" + recipient + "\"\n" +
		"  - path_regex: \"\\\\.sops\\\\.(yaml|json)$\"\n    age: \"" + recipient + "\"\n"
}

func TestDecryptAndSecretList(t *testing.T) {
	e := newEnv(t)
	isolateAge(t, e)
	id := newAgeKey(t)
	t.Setenv("SOPS_AGE_KEY", id.String())
	writeTestFile(t, filepath.Join(e.dir, ".sops.yaml"), sopsRules(id.Recipient().String()))
	layer := encryptLayer(t, filepath.Join(e.dir, "layers", "secrets.sops.yaml"),
		"---\nkind: \"layer\"\nversion: 1\nsecrets:\n  api_token: \"tok-123-plain\"\n")
	if raw := readTestFile(t, layer); strings.Contains(raw, "tok-123-plain") {
		t.Fatalf("fixture not encrypted:\n%s", raw)
	}

	out, code := e.run("decrypt", layer)
	if code != 0 || !strings.Contains(out, "---\nkind: \"layer\"") || !strings.Contains(out, "api_token: \"tok-123-plain\"") || strings.Contains(out, "sops:") {
		t.Fatalf("decrypt: %d\n%s", code, out)
	}
	dst := filepath.Join(e.dir, "secrets.decrypted.yaml")
	if out, code := e.run("decrypt", layer, "-o", dst); code != 0 || out != "" {
		t.Fatalf("decrypt -o: %d\n%s", code, out)
	}
	st, err := os.Stat(dst)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("decrypt -o mode: %v %v", st, err)
	}
	if !strings.Contains(readTestFile(t, dst), "tok-123-plain") {
		t.Fatal("decrypt -o content")
	}
	yamllintFiles(t, repoYamllint, dst)

	plain := writeTestFile(t, filepath.Join(e.dir, "plain.yaml"), "---\nkind: \"layer\"\nversion: 1\n")
	if out, code := e.run("decrypt", plain); code != 1 || !strings.Contains(out, "not a SOPS file") {
		t.Fatalf("decrypt plaintext: %d\n%s", code, out)
	}

	sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\n")
	out, code = e.run("secret", "list", "-s", sp)
	if code != 0 || !strings.Contains(out, "layers/secrets.sops.yaml (yaml)\n  secrets.api_token\n") {
		t.Fatalf("secret list: %d\n%s", code, out)
	}
	if strings.Contains(out, "tok-123-plain") || strings.Contains(out, "ENC[") {
		t.Fatalf("secret list printed a value:\n%s", out)
	}
}

func TestSecretCheck(t *testing.T) {
	e := newEnv(t)
	isolateAge(t, e)
	id := newAgeKey(t)
	t.Setenv("SOPS_AGE_KEY", id.String())
	writeTestFile(t, filepath.Join(e.dir, ".sops.yaml"), sopsRules(id.Recipient().String()))
	encryptLayer(t, filepath.Join(e.dir, "layers", "ok.sops.yaml"), "---\nkind: \"layer\"\nversion: 1\nsecrets:\n  a: \"b\"\n")
	leak := writeTestFile(t, filepath.Join(e.dir, "files", "ssh", "config.sops"), "Host *\n  IdentityFile ~/.ssh/id\n")
	plainLayer := writeTestFile(t, filepath.Join(e.dir, "layers", "plain.yaml"), "---\nkind: \"layer\"\nversion: 1\nsecrets:\n  corp_password: \"hunter2\"\n")
	sp := e.spec("")

	out, code := e.run("secret", "check", "-s", sp)
	if code != 1 {
		t.Fatalf("check: %d\n%s", code, out)
	}
	for _, want := range []string{
		"files/ssh/config.sops: matches .sops.yaml rule \"files/.*\\\\.sops$\" but is not SOPS-encrypted",
		"layers/plain.yaml: secrets.corp_password is plaintext",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("check output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ok.sops.yaml") || strings.Contains(out, "hunter2") {
		t.Fatalf("check output:\n%s", out)
	}

	out, code = e.run("secret", "check", "-s", sp, plainLayer)
	if code != 1 || strings.Contains(out, "config.sops") {
		t.Fatalf("check one file: %d\n%s", code, out)
	}

	os.Remove(leak)
	os.Remove(plainLayer)
	out, code = e.run("secret", "check", "-s", sp)
	if code != 0 || !strings.Contains(out, "secret check: ok") {
		t.Fatalf("clean check: %d\n%s", code, out)
	}
}

// A SOPS mac is one unbreakable scalar longer than line-length allows.
func sopsLintConfig(t *testing.T, dir string) string {
	t.Helper()
	cfg := strings.Replace(readTestFile(t, repoYamllint), "    max: 210\n", "    max: 210\n    allow-non-breakable-inline-mappings: true\n", 1)
	return writeTestFile(t, filepath.Join(dir, "sops.yamllint"), cfg)
}

func TestSecretAuthoringWithSopsCLI(t *testing.T) {
	if _, err := exec.LookPath("sops"); err != nil {
		t.Skip("sops CLI not installed")
	}
	e := newEnv(t)
	isolateAge(t, e)
	id := newAgeKey(t)
	t.Setenv("SOPS_AGE_KEY", id.String())
	writeTestFile(t, filepath.Join(e.dir, ".sops.yaml"), sopsRules(id.Recipient().String()))
	layer := writeTestFile(t, filepath.Join(e.dir, "layers", "secrets.sops.yaml"), "---\nkind: \"layer\"\nversion: 1\nsecrets:\n  first: \"one\"\n")

	if out, code := e.run("secret", "encrypt", "--in-place", layer); code != 0 {
		t.Fatalf("encrypt: %d\n%s", code, out)
	}
	if raw := readTestFile(t, layer); strings.Contains(raw, "\"one\"") || !strings.Contains(raw, "sops:") || !strings.HasPrefix(raw, "---\n") {
		t.Fatalf("encrypt --in-place:\n%s", raw)
	}
	lintCfg := sopsLintConfig(t, e.dir)
	yamllintFiles(t, lintCfg, layer)
	out, code := e.runIn("s3cond-value\n", "secret", "set", layer, "second")
	if code != 0 || strings.Contains(out, "s3cond-value") || !strings.Contains(out, "Set secrets.second in") {
		t.Fatalf("set: %d\n%s", code, out)
	}
	out, code = e.run("decrypt", layer)
	if code != 0 || !strings.Contains(out, "second: \"s3cond-value\"") || !strings.Contains(out, "first: \"one\"") {
		t.Fatalf("decrypt after set: %d\n%s", code, out)
	}
	if out, code := e.run("secret", "rotate", layer); code != 0 || !strings.Contains(out, "rotated") {
		t.Fatalf("rotate: %d\n%s", code, out)
	}
	if out, code := e.run("decrypt", layer); code != 0 || !strings.Contains(out, "s3cond-value") {
		t.Fatalf("decrypt after rotate: %d\n%s", code, out)
	}
	yamllintFiles(t, lintCfg, layer)
	if out, err := exec.Command("sops", "decrypt", layer).CombinedOutput(); err != nil || !strings.Contains(string(out), "s3cond-value") {
		t.Fatalf("sops decrypt after restyle: %v\n%s", err, out)
	}

	src := writeTestFile(t, filepath.Join(e.dir, "files", "ssh", "config.sops"), "Host *\n  IdentitiesOnly yes\n")
	sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\nfiles:\n  user:\n    files/ssh/config.sops: \"~/.ssh/config\"\n")
	if out, code := e.run("secret", "check", "-s", sp); code != 1 || !strings.Contains(out, "files/ssh/config.sops: matches") {
		t.Fatalf("check before encrypt: %d\n%s", code, out)
	}
	if out, code := e.run("secret", "encrypt", "--in-place", src); code != 0 {
		t.Fatalf("encrypt binary: %d\n%s", code, out)
	}
	out, code = e.run("secret", "list", "-s", sp)
	if code != 0 || !strings.Contains(out, "files/ssh/config.sops (binary, whole file)") || !strings.Contains(out, "layers/secrets.sops.yaml (yaml)\n  kind\n  version\n  secrets.first\n  secrets.second\n") {
		t.Fatalf("list: %d\n%s", code, out)
	}
	if strings.Contains(out, "IdentitiesOnly") || strings.Contains(out, "s3cond-value") {
		t.Fatalf("list printed a value:\n%s", out)
	}
	if out, code := e.run("secret", "check", "-s", sp); code != 0 {
		t.Fatalf("check after encrypt: %d\n%s", code, out)
	}
	if out, code := e.run("decrypt", src); code != 0 || out != "Host *\n  IdentitiesOnly yes\n" {
		t.Fatalf("decrypt binary: %d\n%q", code, out)
	}
	out, code = e.run("secret", "rotate", "-s", sp)
	if code != 0 || !strings.Contains(out, "rotated layers/secrets.sops.yaml") || !strings.Contains(out, "rotated files/ssh/config.sops") {
		t.Fatalf("rotate closure: %d\n%s", code, out)
	}
	if out, code = e.run("secret", "updatekeys", "-s", sp); code != 0 || !strings.Contains(out, "updated keys of layers/secrets.sops.yaml") {
		t.Fatalf("updatekeys closure: %d\n%s", code, out)
	}
	if out, code := e.run("decrypt", layer); code != 0 || !strings.Contains(out, "s3cond-value") {
		t.Fatalf("decrypt after closure rotate: %d\n%s", code, out)
	}
}

func TestSecretEncryptHonoursFmtAfterWrite(t *testing.T) {
	if _, err := exec.LookPath("sops"); err != nil {
		t.Skip("sops CLI not installed")
	}
	e := newEnv(t)
	isolateAge(t, e)
	id := newAgeKey(t)
	t.Setenv("SOPS_AGE_KEY", id.String())
	writeTestFile(t, filepath.Join(e.dir, ".sops.yaml"), sopsRules(id.Recipient().String()))
	writeTestFile(t, filepath.Join(e.dir, "msw.yaml"), "---\nkind: \"config\"\nversion: 1\nlint:\n  fmt_after_write: false\n")
	layer := writeTestFile(t, filepath.Join(e.dir, "layers", "secrets.sops.yaml"), "---\nkind: \"layer\"\nversion: 1\nsecrets:\n  first: \"one\"\n")
	if out, code := e.run("secret", "encrypt", "--in-place", layer); code != 0 {
		t.Fatalf("encrypt: %d\n%s", code, out)
	}
	if raw := readTestFile(t, layer); strings.HasPrefix(raw, "---\n") || !strings.Contains(raw, "sops:") {
		t.Fatalf("restyled despite fmt_after_write: false:\n%s", raw)
	}
}
