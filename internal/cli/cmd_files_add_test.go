package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func addEnv(t *testing.T) (*env, string) {
	e := newEnv(t)
	home := filepath.Join(e.dir, "home")
	e.facts.Home = home
	return e, home
}

func TestFilesAddUserFile(t *testing.T) {
	e, home := addEnv(t)
	writeTestFile(t, filepath.Join(home, ".zshrc"), "export EDITOR=vim\n")
	sp := e.spec("# my machine\npackages:\n  system:\n    install:\n      - \"git\"  # vcs\n")
	out, code := e.run("files", "add", "-s", sp, "~/.zshrc")
	if code != 0 || !strings.Contains(out, "Added ~/.zshrc as files/zshrc (copy) in debian.yaml; msw plan adopts it.") {
		t.Fatalf("add: %d\n%s", code, out)
	}
	got := readTestFile(t, sp)
	if !strings.Contains(got, "# my machine\n") || !strings.Contains(got, "- \"git\"  # vcs\n") || !strings.Contains(got, "files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n") {
		t.Fatalf("spec:\n%s", got)
	}
	if readTestFile(t, filepath.Join(e.dir, "files", "zshrc")) != "export EDITOR=vim\n" {
		t.Fatal("source not copied")
	}
	out, code = e.run("plan", "-s", sp)
	if code != 0 || !strings.Contains(out, "= ~/.zshrc") || !strings.Contains(out, "adopt") || strings.Contains(out, "~ ~/.zshrc") {
		t.Fatalf("plan must only adopt:\n%s", out)
	}

	if out, code := e.run("files", "add", "-s", sp, "~/.zshrc"); code == 0 || !strings.Contains(out, "already managed by files.user.files/zshrc") {
		t.Fatalf("managed twice: %s", out)
	}
	writeTestFile(t, filepath.Join(home, ".config", "zshrc"), "other")
	if out, code := e.run("files", "add", "-s", sp, "~/.config/zshrc"); code == 0 || !strings.Contains(out, "files/zshrc already exists") {
		t.Fatalf("existing source: %s", out)
	}
}

func TestFilesAddDirectoryTemplateAndLayer(t *testing.T) {
	e, home := addEnv(t)
	writeTestFile(t, filepath.Join(home, ".config", "alacritty", "alacritty.toml"), "[font]\nsize = 12\n")
	writeTestFile(t, filepath.Join(home, ".config", "alacritty", "cache", "x"), "junk")
	writeTestFile(t, filepath.Join(home, ".config", "alacritty", ".git", "HEAD"), "ref")
	writeTestFile(t, filepath.Join(home, ".gitconfig"), "[user]\n\tname = me\n")
	layer := writeTestFile(t, filepath.Join(e.dir, "layers", "dev.yaml"), "---\nkind: \"layer\"\nversion: 1\n")
	sp := e.spec("include:\n  - \"layers/dev.yaml\"\n")

	out, code := e.run("files", "add", "-s", sp, "--to", "layers/dev.yaml", "--ignore", "cache", "~/.config/alacritty")
	if code != 0 {
		t.Fatalf("add dir: %s", out)
	}
	got := readTestFile(t, layer)
	if !strings.Contains(got, "../files/alacritty/:\n      dest: \"~/.config/alacritty/\"\n      ignore:\n        - \"cache\"\n") {
		t.Fatalf("layer:\n%s", got)
	}
	src := filepath.Join(e.dir, "files", "alacritty")
	if readTestFile(t, filepath.Join(src, "alacritty.toml")) == "" {
		t.Fatal("tree not copied")
	}
	for _, skip := range []string{"cache", ".git"} {
		if _, err := os.Stat(filepath.Join(src, skip)); !os.IsNotExist(err) {
			t.Errorf("%s copied", skip)
		}
	}

	out, code = e.run("files", "add", "-s", sp, "--method", "template", "~/.gitconfig")
	if code != 0 || !strings.Contains(out, "as files/gitconfig.tmpl (template)") {
		t.Fatalf("template: %s", out)
	}
	if got := readTestFile(t, sp); !strings.Contains(got, "files/gitconfig.tmpl:\n      dest: \"~/.gitconfig\"\n      method: \"template\"\n") {
		t.Fatalf("spec:\n%s", got)
	}
	out, code = e.run("plan", "-s", sp)
	if code != 0 || strings.Count(out, "adopt") < 2 || strings.Contains(out, "to change") && !strings.Contains(out, "0 to change") {
		t.Fatalf("plan after adding a directory and a template:\n%s", out)
	}
}

func TestFilesAddPrivateFileAndSymlink(t *testing.T) {
	e, home := addEnv(t)
	writeTestFile(t, filepath.Join(home, ".ssh", "config"), "Host x\n")
	if err := os.Chmod(filepath.Join(home, ".ssh", "config"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, ".vimrc"), "set nu\n")
	sp := e.spec("")
	out, code := e.run("files", "add", "-s", sp, "~/.ssh/config")
	if code != 0 || !strings.Contains(out, "is written 0600") || !strings.Contains(out, "looks like it holds credentials") {
		t.Fatalf("private file: %s", out)
	}
	if fi, _ := os.Stat(filepath.Join(e.dir, "files", "ssh", "config")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("source mode %v", fi.Mode())
	}
	if got := readTestFile(t, sp); !strings.Contains(got, "files/ssh/config:\n      dest: \"~/.ssh/config\"\n      mode: \"0600\"\n") {
		t.Fatalf("spec:\n%s", got)
	}
	out, code = e.run("files", "add", "-s", sp, "--method", "symlink", "~/.vimrc")
	if code != 0 || !strings.Contains(out, "replaces it with a link and keeps the original as ~/.vimrc.msw-orig") {
		t.Fatalf("symlink: %s", out)
	}
	out, code = e.run("plan", "-s", sp)
	if code != 0 || !strings.Contains(out, "~/.ssh/config") || !strings.Contains(out, "~/.vimrc") {
		t.Fatalf("plan:\n%s", out)
	}
	if strings.Contains(out, "~ ~/.ssh/config") {
		t.Fatalf("a 0600 file must adopt, not change mode:\n%s", out)
	}
}

func TestFilesAddSystemFile(t *testing.T) {
	e, _ := addEnv(t)
	etc := writeTestFile(t, filepath.Join(t.TempDir(), "etc", "keyd", "default.conf"), "[ids]\n*\n")
	sp := e.spec("")
	out, code := e.run("files", "add", "-s", sp, etc)
	if code != 0 {
		t.Fatalf("system add: %s", out)
	}
	rel := "files" + etc
	if readTestFile(t, filepath.Join(e.dir, filepath.FromSlash(rel))) != "[ids]\n*\n" {
		t.Fatal("system source not copied under files/<abs path>")
	}
	got := readTestFile(t, sp)
	if !strings.Contains(got, "system:\n    "+rel+":\n      dest: \""+etc+"\"\n      owner: ") {
		t.Fatalf("system entry must record a non-root owner:\n%s", got)
	}
}

func TestFilesAddRefusals(t *testing.T) {
	e, home := addEnv(t)
	writeTestFile(t, filepath.Join(home, ".zshrc"), "x\n")
	sp := e.spec("")
	if out, code := e.run("files", "add", "-s", sp, "--to", "layers/other.yaml", "~/.zshrc"); code == 0 || !strings.Contains(out, "is not a local file of the spec") {
		t.Fatalf("unknown target: %s", out)
	}
	if out, code := e.run("files", "add", "-s", sp, "~/missing"); code == 0 || !strings.Contains(out, "does not exist") {
		t.Fatalf("missing: %s", out)
	}
	if out, code := e.run("files", "add", "-s", sp, "--as", "../outside", "~/.zshrc"); code == 0 || !strings.Contains(out, "outside the spec directory") {
		t.Fatalf("outside: %s", out)
	}
	writeTestFile(t, filepath.Join(home, ".a"), "a")
	if out, code := e.run("files", "add", "-s", sp, "--as", "x", "~/.zshrc", "~/.a"); code == 0 || !strings.Contains(out, "one path at a time") {
		t.Fatalf("--as with two paths: %s", out)
	}
}

func TestFilesAddSOPSTargetRefused(t *testing.T) {
	e, home := addEnv(t)
	isolateAge(t, e)
	id := newAgeKey(t)
	t.Setenv("SOPS_AGE_KEY", id.String())
	writeTestFile(t, filepath.Join(e.dir, ".sops.yaml"), sopsRules(id.Recipient().String()))
	encryptLayer(t, filepath.Join(e.dir, "layers", "secrets.sops.yaml"), "---\nkind: \"layer\"\nversion: 1\nsecrets:\n  a: \"b\"\n")
	writeTestFile(t, filepath.Join(home, ".zshrc"), "x\n")
	sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\n")
	if out, code := e.run("files", "add", "-s", sp, "--to", "layers/secrets.sops.yaml", "~/.zshrc"); code == 0 || !strings.Contains(out, "SOPS-encrypted") {
		t.Fatalf("sops target: %s", out)
	}
}

func TestFilesAddEncrypt(t *testing.T) {
	e, home := addEnv(t)
	writeTestFile(t, filepath.Join(home, ".aws", "credentials"), "aws_secret_access_key = PLAINTEXT-SECRET\n")
	seen := filepath.Join(t.TempDir(), "stdin")
	stub := writeTestFile(t, filepath.Join(t.TempDir(), "sops"), "#!/bin/sh\ncat > '"+seen+"'\necho \"$@\" >> '"+seen+".args'\nprintf '{\"data\": \"ENC[AES256_GCM,data:abc,type:str]\", \"sops\": {\"version\": \"3.9.0\"}}\\n'\n")
	if err := os.Chmod(stub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MSW_BIN_SOPS", stub)
	sp := e.spec("")
	out, code := e.run("files", "add", "-s", sp, "--encrypt", "~/.aws/credentials")
	if code != 0 || !strings.Contains(out, "as files/aws/credentials.sops (copy)") || strings.Contains(out, "looks like it holds credentials") {
		t.Fatalf("encrypt: %s", out)
	}
	if readTestFile(t, seen) != "aws_secret_access_key = PLAINTEXT-SECRET\n" {
		t.Fatal("plaintext must reach sops on stdin")
	}
	if args := readTestFile(t, seen+".args"); !strings.Contains(args, "encrypt --filename-override "+filepath.Join(e.dir, "files", "aws", "credentials.sops")) {
		t.Fatalf("sops args: %s", args)
	}
	err := filepath.WalkDir(e.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(p, home) {
			return err
		}
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "PLAINTEXT-SECRET") {
			t.Errorf("plaintext in the repo: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
