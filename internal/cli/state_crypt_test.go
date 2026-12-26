package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"msw/internal/secrets"
)

// newEncryptedEnv has an age key and a .sops.yaml rule that matches state files only.
func newEncryptedEnv(t *testing.T) *env {
	e := newEnv(t)
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY_CMD", "SOPS_AGE_SSH_PRIVATE_KEY_FILE"} {
		t.Setenv(k, "")
	}
	t.Setenv("SOPS_AGE_KEY", id.String())
	rules := "---\ncreation_rules:\n  - path_regex: \"\\\\.state\\\\.yaml$\"\n    age: \"" + id.Recipient().String() + "\"\n"
	if err := os.WriteFile(filepath.Join(e.dir, ".sops.yaml"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEncryptedSavedPlan(t *testing.T) {
	e := newEncryptedEnv(t)
	e.apt.Available["htop"] = []string{"3.3.0-1"}
	sp := e.spec("settings:\n  state:\n    encrypt: true\npackages:\n  system:\n    install:\n      - \"htop\"\n")
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", pf); code != 0 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	raw := readTestFile(t, pf)
	if !strings.Contains(raw, "sops:") || !strings.Contains(raw, "ENC[") {
		t.Fatalf("saved plan not encrypted:\n%s", raw)
	}
	if st, _ := os.Stat(pf); st.Mode().Perm() != 0o600 {
		t.Fatalf("saved plan mode %v", st.Mode().Perm())
	}
	if out, code := e.run("apply", pf); code != 0 || !e.apt.Has("htop") {
		t.Fatalf("apply encrypted plan: %d\n%s", code, out)
	}
}

func TestEncryptedState(t *testing.T) {
	e := newEncryptedEnv(t)
	e.apt.Available["htop"] = []string{"3.3.0-1"}
	sp := e.spec("settings:\n  state:\n    encrypt: true\npackages:\n  system:\n    install:\n      - \"htop\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %s", out)
	}
	raw, err := os.ReadFile(filepath.Join(e.dir, "debian.state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "sops:") || strings.Contains(s, "3.3.0-1") || strings.Contains(s, "\"created\"") {
		t.Fatalf("state not encrypted or leaks plaintext:\n%s", s)
	}
	if !strings.Contains(s, "kind: \"state\"") || !strings.Contains(s, "serial:") {
		t.Fatalf("header keys must stay plaintext:\n%s", s)
	}
	out, code := e.run("plan", "-s", sp, "--detailed-exitcode")
	if code != 0 {
		t.Fatalf("plan on encrypted state: %d\n%s", code, out)
	}
	raw2, _ := os.ReadFile(filepath.Join(e.dir, "debian.state.yaml"))
	if string(raw2) != s {
		t.Fatal("plan rewrote the encrypted state")
	}
	out, _ = e.run("state", "export", "-s", sp)
	if !strings.Contains(out, "version: \"3.3.0-1\"") {
		t.Fatalf("export:\n%s", out)
	}
	e.apt.Available["jq"] = []string{"1.7-1"}
	e.spec("settings:\n  state:\n    encrypt: true\npackages:\n  system:\n    install:\n      - \"htop\"\n      - \"jq\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply 2: %s", out)
	}
	if !secrets.StableReencryption {
		return
	}
	raw3, _ := os.ReadFile(filepath.Join(e.dir, "debian.state.yaml"))
	kept := 0
	for l := range strings.SplitSeq(s, "\n") {
		if strings.Contains(l, "ENC[") && strings.Contains(string(raw3), l) {
			kept++
		}
	}
	if kept == 0 {
		t.Fatal("re-encryption changed every ciphertext")
	}
}
