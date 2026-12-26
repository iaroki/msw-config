package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"msw/internal/config"
)

func isolateAge(t *testing.T, e *env) {
	t.Helper()
	t.Setenv("HOME", filepath.Join(e.dir, "home"))
	for _, k := range []string{"SOPS_AGE_KEY", "SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY_CMD", "SOPS_AGE_SSH_PRIVATE_KEY_FILE", "SOPS_AGE_SSH_PRIVATE_KEY_CMD", "SOPS_EDITOR"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

func newAgeKey(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func yamllintFiles(t *testing.T, cfg string, files ...string) {
	t.Helper()
	bin := "/opt/homebrew/bin/yamllint"
	if _, err := os.Stat(bin); err != nil {
		p, err := exec.LookPath("yamllint")
		if err != nil {
			t.Log("yamllint not installed; lint check skipped")
			return
		}
		bin = p
	}
	out, err := exec.Command(bin, append([]string{"-s", "-c", cfg}, files...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("yamllint: %v\n%s", err, out)
	}
}

const repoYamllint = "../../examples/workstation/.yamllint"

func readTestFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInitScaffold(t *testing.T) {
	e := newEnv(t)
	isolateAge(t, e)
	id := newAgeKey(t)
	keyFile := filepath.Join(e.dir, "keys.txt")
	if err := os.WriteFile(keyFile, []byte("# created: 2026-12-26T12:00:00Z\n# public key: "+id.Recipient().String()+"\n"+id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOPS_AGE_KEY_FILE", keyFile)
	dir := filepath.Join(e.dir, "repo")
	out, code := e.run("init", dir)
	if code != 0 || !strings.Contains(out, "create  debian.yaml") || strings.Contains(out, "note: no age key") {
		t.Fatalf("init: %d\n%s", code, out)
	}
	for _, f := range []string{"debian.yaml", "layers/base.yaml", "files/.gitkeep", ".yamllint", ".sops.yaml", "msw.yaml", "msw.schema.json", ".gitignore"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("missing %s", f)
		}
	}
	if got, want := readTestFile(t, filepath.Join(dir, ".yamllint")), readTestFile(t, repoYamllint); got != want {
		t.Fatalf(".yamllint differs from %s:\n%s", repoYamllint, got)
	}
	sops := readTestFile(t, filepath.Join(dir, ".sops.yaml"))
	if !strings.Contains(sops, id.Recipient().String()) || !strings.Contains(sops, `path_regex: "files/.*\\.sops$"`) || !strings.Contains(sops, `path_regex: "\\.sops\\.(yaml|json)$"`) {
		t.Fatalf(".sops.yaml:\n%s", sops)
	}
	if strings.Contains(sops, "AGE-SECRET-KEY") {
		t.Fatal(".sops.yaml leaks the secret key")
	}
	sp := readTestFile(t, filepath.Join(dir, "debian.yaml"))
	for _, want := range []string{"# yaml-language-server: $schema=msw.schema.json\n---\n", "kind: \"spec\"", "  os: \"linux\"", "  distro: \"debian\"", "  - \"layers/base.yaml\""} {
		if !strings.Contains(sp, want) {
			t.Fatalf("spec lacks %q:\n%s", want, sp)
		}
	}
	src, err := config.LoadFile(filepath.Join(dir, "msw.yaml"), config.ScopeRepo)
	if err != nil || src == nil {
		t.Fatalf("msw.yaml: %v", err)
	}
	if _, err := config.Resolve([]config.Source{*src}, func(string) string { return "" }, nil, nil); err != nil {
		t.Fatalf("msw.yaml is not a valid repo config: %v", err)
	}
	yamllintFiles(t, filepath.Join(dir, ".yamllint"),
		filepath.Join(dir, "debian.yaml"), filepath.Join(dir, "layers/base.yaml"), filepath.Join(dir, ".yamllint"),
		filepath.Join(dir, ".sops.yaml"), filepath.Join(dir, "msw.yaml"))
	if out, code := e.run("validate", "-s", filepath.Join(dir, "debian.yaml")); code != 0 {
		t.Fatalf("validate scaffold: %d\n%s", code, out)
	}

	marker := sp + "# edited\n"
	if err := os.WriteFile(filepath.Join(dir, "debian.yaml"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code = e.run("init", dir)
	if code != 0 || !strings.Contains(out, "skip    debian.yaml (already exists)") || strings.Contains(out, "create ") {
		t.Fatalf("second init: %d\n%s", code, out)
	}
	if readTestFile(t, filepath.Join(dir, "debian.yaml")) != marker {
		t.Fatal("init overwrote an existing file")
	}
}

func TestInitWithoutAgeKey(t *testing.T) {
	e := newEnv(t)
	isolateAge(t, e)
	dir := filepath.Join(e.dir, "repo")
	out, code := e.run("init", dir)
	if code != 0 || !strings.Contains(out, "note: no age key found") {
		t.Fatalf("init: %d\n%s", code, out)
	}
	if sops := readTestFile(t, filepath.Join(dir, ".sops.yaml")); !strings.Contains(sops, agePlaceholder) {
		t.Fatalf(".sops.yaml:\n%s", sops)
	}
	yamllintFiles(t, repoYamllint, filepath.Join(dir, ".sops.yaml"))
}

func TestFmtDirectories(t *testing.T) {
	e := newEnv(t)
	ugly := "kind: layer\nversion: 1\n"
	for _, f := range []string{"layers/a.yaml", "layers/sub/b.yml", "layers/x.state.yaml", "layers/.hidden/c.yaml", "layers/notes.txt"} {
		p := filepath.Join(e.dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(ugly), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, code := e.run("fmt", "--check", filepath.Join(e.dir, "layers"))
	if code != 1 || !strings.Contains(out, "a.yaml") || !strings.Contains(out, "b.yml") || strings.Contains(out, "state") || strings.Contains(out, "c.yaml") || strings.Contains(out, "notes") {
		t.Fatalf("fmt --check dir: %d\n%s", code, out)
	}
}
