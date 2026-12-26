package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/spec"
	"msw/internal/yamlout"
)

func TestSopsKeyPath(t *testing.T) {
	if got := SopsKeyPath("secrets", "corp_api_token"); got != `["secrets"]["corp_api_token"]` {
		t.Fatalf("got %s", got)
	}
	if got := SopsKeyPath(`we"ird`); got != `['we"ird']` {
		t.Fatalf("got %s", got)
	}
}

func TestCLIMissingBinary(t *testing.T) {
	_, err := (&CLI{Bin: filepath.Join(t.TempDir(), "sops")}).Decrypt(context.Background(), "x.yaml")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestCLIAuthoring(t *testing.T) {
	needSops(t)
	ctx := context.Background()
	k1, k2 := newKey(t), newKey(t)
	useKey(t, k1)
	repo := t.TempDir()
	writeSopsConfig(t, repo, rule(`\.sops\.yaml$`, "    encrypted_regex: '^secrets$'\n", k1.recipient))
	plain := "kind: layer\nversion: 1\nsecrets:\n  password: hunter2\n"
	file := writeFile(t, filepath.Join(repo, "layers", "secrets.sops.yaml"), plain)

	// Run from elsewhere: sops must still find the repo .sops.yaml.
	t.Chdir(t.TempDir())
	var c CLI

	out, err := c.Encrypt(ctx, file, false)
	if err != nil {
		t.Fatal(err)
	}
	if !IsSopsFile(file, out) {
		t.Fatalf("not encrypted:\n%s", out)
	}
	if b, _ := os.ReadFile(file); string(b) != plain {
		t.Fatal("encrypt without --in-place changed the file")
	}
	if out, err := c.Encrypt(ctx, file, true); err != nil || out != nil {
		t.Fatalf("in-place: %q, %v", out, err)
	}
	enc1, _ := os.ReadFile(file)
	if !IsSopsFile(file, enc1) {
		t.Fatalf("in-place encrypt did not encrypt:\n%s", enc1)
	}

	value := "p@ss \"quoted\"\nsecond line"
	if err := c.Set(ctx, file, SopsKeyPath("secrets", "token"), []byte(value)); err != nil {
		t.Fatal(err)
	}
	dec, err := c.Decrypt(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	tree := parseYAML(t, dec)
	if got := tree.Lookup("secrets", "token"); got == nil || got.Value != value {
		t.Fatalf("set value: %v\n%s", got, dec)
	}
	if got := tree.Lookup("secrets", "password"); got == nil || got.Value != "hunter2" {
		t.Fatalf("existing value lost:\n%s", dec)
	}

	enc2, _ := os.ReadFile(file)
	if err := c.Rotate(ctx, file); err != nil {
		t.Fatal(err)
	}
	enc3, _ := os.ReadFile(file)
	v2, v3 := encValues(t, enc2), encValues(t, enc3)
	for p, ct := range v2 {
		if v3[p] == ct {
			t.Errorf("%s: rotate kept ciphertext", p)
		}
	}

	writeSopsConfig(t, repo, rule(`\.sops\.yaml$`, "    encrypted_regex: '^secrets$'\n", k1.recipient, k2.recipient))
	if err := c.UpdateKeys(ctx, file); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOPS_AGE_KEY", k2.identity)
	if _, err := c.Decrypt(ctx, file); err != nil {
		t.Fatalf("new recipient cannot decrypt after updatekeys: %v", err)
	}
	enc4, _ := os.ReadFile(file)
	if got, err := c.DecryptData(ctx, FormatYAML, enc4); err != nil || !strings.Contains(string(got), "hunter2") {
		t.Fatalf("DecryptData: %v\n%s", err, got)
	}

	isolateKeys(t)
	if _, err := c.Decrypt(ctx, file); !errors.Is(err, spec.ErrNoKey) {
		t.Fatalf("no key: err = %v, want ErrNoKey", err)
	}
}

func TestCLIEdit(t *testing.T) {
	needSops(t)
	ctx := context.Background()
	k := newKey(t)
	useKey(t, k)
	repo := t.TempDir()
	writeSopsConfig(t, repo, rule(`.*`, "", k.recipient))
	file := writeFile(t, filepath.Join(repo, "a.sops.yaml"), "secrets:\n  a: old\n")
	c := CLI{}
	if _, err := c.Encrypt(ctx, file, true); err != nil {
		t.Fatal(err)
	}

	t.Setenv("EDITOR", "true")
	if err := c.Edit(ctx, file); err != nil {
		t.Fatalf("unchanged edit: %v", err)
	}

	editor := writeFile(t, filepath.Join(t.TempDir(), "editor.sh"), "#!/bin/sh\nprintf 'secrets:\\n  a: new\\n' > \"$1\"\n")
	if err := os.Chmod(editor, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", editor)
	if err := c.Edit(ctx, file); err != nil {
		t.Fatal(err)
	}
	dec, err := c.Decrypt(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if got := parseYAML(t, dec).Lookup("secrets", "a"); got == nil || got.Value != "new" {
		t.Fatalf("edit not applied:\n%s", dec)
	}
}

func TestCLIEncryptedCommentsSurviveRestyle(t *testing.T) {
	needSops(t)
	k := newKey(t)
	useKey(t, k)
	repo := t.TempDir()
	writeSopsConfig(t, repo, rule(`\.sops\.yaml$`, "", k.recipient))
	plain := "kind: layer\n# about secrets\nsecrets:\n  password: hunter2  # inline note\n"
	file := writeFile(t, filepath.Join(repo, "s.sops.yaml"), plain)
	enc, err := (&CLI{}).Encrypt(context.Background(), file, false)
	if err != nil {
		t.Fatal(err)
	}
	styled, err := yamlout.Format(enc, yamlout.FmtOptions{StyleOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := NewDecryptor("").Decrypt(file, styled)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"# about secrets", "# inline note"} {
		if !strings.Contains(string(got), c) {
			t.Errorf("comment %q lost:\n%s", c, got)
		}
	}
	assertSameYAML(t, got, []byte(plain))
}

func TestWithoutBlankKeyCommands(t *testing.T) {
	got := withoutBlankKeyCommands([]string{"A=1", "SOPS_AGE_KEY_CMD=", "SOPS_AGE_SSH_PRIVATE_KEY_CMD= ", "SOPS_AGE_KEY_FILE=/k"})
	if !slices.Equal(got, []string{"A=1", "SOPS_AGE_KEY_FILE=/k"}) {
		t.Fatalf("env = %v", got)
	}
	if got := withoutBlankKeyCommands([]string{"SOPS_AGE_KEY_CMD=age-plugin x"}); len(got) != 1 {
		t.Fatalf("set command dropped: %v", got)
	}
}
