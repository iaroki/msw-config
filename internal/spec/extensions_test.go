package spec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

type fakeResolver struct {
	vals  map[string]string
	err   error
	calls []string
}

func (f *fakeResolver) ResolveSecret(name string, s Secret) (string, error) {
	f.calls = append(f.calls, s.Backend()+":"+s.Path())
	if f.err != nil {
		return "", f.err
	}
	v, ok := f.vals[s.Path()]
	if !ok {
		return "", fmt.Errorf("no entry %q", s.Path())
	}
	return v, nil
}

func loadWith(t *testing.T, dir, name string, r SecretResolver) (*Spec, error) {
	t.Helper()
	return Load(context.Background(), filepath.Join(dir, name), Options{Facts: debianFacts, SecretResolver: r, Env: func(string) (string, bool) { return "", false }})
}

func issuesText(is Issues) string {
	var b strings.Builder
	for _, i := range is {
		b.WriteString(i.String() + "\n")
	}
	return b.String()
}

func TestPassSecretRefs(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"layer.yaml": layerYAML("secrets:\n  token:\n    pass: \"old/path\"\n    line: 2\n"),
		"spec.yaml": specYAML("include:\n  - \"layer.yaml\"\nsecrets:\n  token:\n    passage: \"dev/token\"\n  plain: \"x\"\n" +
			"scripts:\n  login:\n    run: \"echo hi\"\n    env:\n      TOKEN: \"${secret.token}\"\n      AGAIN: \"${secret.token}\"\n"),
	})
	r := &fakeResolver{vals: map[string]string{"dev/token": "s3cret"}}
	s, err := loadWith(t, dir, "spec.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	sec := s.Secrets["token"]
	if sec.Passage != "dev/token" || sec.Pass != "" || sec.Line != 0 {
		t.Fatalf("a spec ref replaces the layer's as a whole: %+v", sec)
	}
	if got := s.Scripts["login"].Env["TOKEN"]; got != "s3cret" {
		t.Fatalf("env: %q", got)
	}
	if len(r.calls) != 1 {
		t.Fatalf("one store call per path, got %v", r.calls)
	}
	if got := s.Scripts["login"].SensitiveEnv; len(got) != 2 {
		t.Fatalf("sensitive env: %v", got)
	}
	if v, ok, err := s.SecretValue("token"); err != nil || !ok || v != "s3cret" {
		t.Fatalf("SecretValue: %q %v %v", v, ok, err)
	}
	if len(s.PlaintextSecrets) != 1 || s.PlaintextSecrets[0] != "plain" {
		t.Fatalf("refs are not plaintext secrets: %v", s.PlaintextSecrets)
	}
	if is := Validate(s, debianFacts); is.HasErrors() {
		t.Fatal(is.Err())
	}
}

func TestPassSecretUnresolvedAndUnavailable(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": specYAML("secrets:\n  token:\n    pass: \"dev/token\"\nscripts:\n  login:\n    run: \"echo hi\"\n    env:\n      TOKEN: \"${secret.token}\"\n"),
	})
	s, err := loadWith(t, dir, "spec.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Scripts["login"].Env["TOKEN"]; got != UnresolvedSecret("pass") {
		t.Fatalf("without a resolver: %q", got)
	}
	if !s.HasUnknown("scripts", "login", "env") || s.HasUnknown("files") {
		t.Fatalf("unknown paths: %v", s.UnknownPaths)
	}
	s, err = loadWith(t, dir, "spec.yaml", &fakeResolver{err: fmt.Errorf("%w: gpg failed", ErrNoKey)})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Scripts["login"].Env["TOKEN"]; got != UnavailableSecret("pass") {
		t.Fatalf("no key: %q", got)
	}
	if _, err := loadWith(t, dir, "spec.yaml", &fakeResolver{err: errors.New("boom")}); err == nil || !strings.Contains(err.Error(), "secrets.token (pass dev/token): boom") {
		t.Fatalf("hard error: %v", err)
	}
}

func TestPassSecretValidation(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": specYAML("secrets:\n  a:\n    pass: \"x\"\n    passage: \"y\"\n  b:\n    pass: \"-x\"\n  c:\n    pass: \"x\"\n    line: 2\n    field: \"login\"\n"),
	})
	s, err := loadWith(t, dir, "spec.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := issuesText(Validate(s, debianFacts))
	for _, want := range []string{"secrets.a: set pass or passage, not both", "secrets.b: \"-x\" is not a password store path", "secrets.c: set line or field, not both"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	dir = writeFiles(t, map[string]string{"spec.yaml": specYAML("secrets:\n  a:\n    line: 2\n")})
	if _, err := loadWith(t, dir, "spec.yaml", nil); err == nil || !strings.Contains(err.Error(), "pass or passage") {
		t.Fatalf("map without a store: %v", err)
	}
}

func TestExtensionSectionsValidate(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"run.sh": "echo hi\n",
		"spec.yaml": specYAML(`secrets:
  tok: "abc"
scripts:
  ok:
    run_file: "run.sh"
    watch:
      - "run.sh"
  both:
    run: "x"
    run_file: "run.sh"
  bad-creates:
    run: "x"
    creates: "relative"
  root-secret:
    run: "x"
    sudo: true
    env:
      T: "${secret.tok}"
  missing:
    run_file: "nope.sh"
downloads:
  lazygit:
    github: "jesseduffield/lazygit"
    version: "v0.44.1"
  bad-url:
    url: "http://example.com/x"
  bad-links:
    url: "https://example.com/x.tgz"
    links:
      "~/.local/bin/x": "bin/x"
  traversal:
    url: "https://example.com/x.tgz"
    dest: "~/.local/opt/x/"
    links:
      "~/.local/bin/x": "../evil"
git:
  ~/.tmux/plugins/tpm:
    repo: "https://github.com/tmux-plugins/tpm"
    ref: "v3.1.0"
  ~/.tmux/plugins/tpm/inner: "https://example.com/inner"
  ~/pinned:
    repo: "https://example.com/r"
    ref: "0123456789abcdef0123456789abcdef01234567"
    depth: 1
edits:
  /etc/dnf/dnf.conf:
    format: "ini"
    set:
      main:
        max_parallel_downloads: 10
  ~/.bashrc:
    blocks:
      bad name: "x"
    lines:
      - "set -o vi"
      - line: "export EDITOR=vim"
        match: "^export EDITOR=("
  ~/text.conf:
    set:
      a: "b"
  ~/settings.json:
    lines:
      - "x"
  ~/.tmux/plugins/tpm/tpm.conf:
    lines:
      - "x"
  ~/sshd:
    format: "kv"
    separator: " "
    occurrence: "middle"
`),
	})
	s, err := loadWith(t, dir, "spec.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := issuesText(Validate(s, debianFacts))
	for _, want := range []string{
		"scripts.both: set exactly one of run and run_file",
		"scripts.bad-creates: creates must start with ~/ or /",
		"scripts.root-secret: env T holds a secret",
		"scripts.missing: nope.sh does not exist",
		"downloads.bad-url: url must use https",
		"downloads.bad-links: links need a directory dest",
		"downloads.traversal.links: \"../evil\" must be a path inside the download",
		"git.~/pinned: depth cannot be used with a commit ref",
		"git.~/.tmux/plugins/tpm/inner is inside git.~/.tmux/plugins/tpm",
		"edits.~/.tmux/plugins/tpm/tpm.conf is inside git.~/.tmux/plugins/tpm",
		"edits.~/.bashrc: block name \"bad name\"",
		"edits.~/.bashrc: match: error parsing regexp",
		"edits.~/text.conf: set and unset need a format",
		"edits.~/settings.json: blocks and lines are not supported in json",
		"edits.~/sshd: occurrence must be first or last",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"scripts.ok", "downloads.lazygit", "/etc/dnf/dnf.conf"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected issue for %s:\n%s", unwanted, got)
		}
	}
	if got := s.Scripts["ok"].RunSrc.Path; got != filepath.Join(dir, "run.sh") {
		t.Errorf("run_file location: %q", got)
	}
	if got := s.Edits["~/.bashrc"].Lines[1]; got.Match != "^export EDITOR=(" || got.Line != "export EDITOR=vim" {
		t.Errorf("edit line: %+v", got)
	}
}

func TestEditsSecretsAndKeyWarnings(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": specYAML(`secrets:
  npm: "abc"
edits:
  ~/.npmrc:
    format: "kv"
    set:
      "//registry.npmjs.org/:_authToken": "${secret.npm}"
  /etc/ssh/sshd_config:
    format: "kv"
    set:
      PasswordAuthentication: "no"
  ~/.bashrc:
    lines:
      - line: "export T=${secret.npm}"
        match: "^export T="
      - line: "x"
        match: "${secret.npm}"
      - "plain ${secret.npm}"
`),
	})
	s, err := loadWith(t, dir, "spec.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := issuesText(Validate(s, debianFacts))
	if strings.Contains(got, "_authToken") || strings.Contains(got, "PasswordAuthentication") || strings.Contains(got, "lines.0.line") {
		t.Errorf("edits values may hold secrets and their keys are not secrets:\n%s", got)
	}
	if !strings.Contains(got, "edits.~/.bashrc.lines.1.match holds a sensitive value") {
		t.Errorf("a secret in match must be rejected:\n%s", got)
	}
	if !strings.Contains(got, "a line with a secret needs match:") {
		t.Errorf("a secret line without match must be rejected:\n%s", got)
	}
	if !s.Edits["~/.bashrc"].Lines[0].Sensitive {
		t.Error("line sensitivity")
	}
}

func TestEditsMergePerDest(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"layer.yaml": layerYAML("edits:\n  ~/.bashrc:\n    lines:\n      - \"a\"\n    blocks:\n      x: \"1\"\nscripts:\n  s:\n    run: \"old\"\n    creates: \"~/x\"\n"),
		"spec.yaml":  specYAML("include:\n  - \"layer.yaml\"\nedits:\n  ~/.bashrc:\n    lines:\n      - \"b\"\n    blocks:\n      y: \"2\"\nscripts:\n  s:\n    run: \"new\"\n"),
	})
	s, err := loadWith(t, dir, "spec.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	e := s.Edits["~/.bashrc"]
	if len(e.Lines) != 2 || len(e.Blocks) != 2 {
		t.Fatalf("edits merge per dest: %+v", e)
	}
	if sc := s.Scripts["s"]; sc.Run != "new" || sc.Creates != "" {
		t.Fatalf("scripts replace as a whole: %+v", sc)
	}
}
