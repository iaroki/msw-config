package state

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/resource"
)

func TestRoundTripAndChurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "debian.state.yaml")
	st := New("debian.yaml")
	st.Host = Host{Hostname: "debian", Machine: "sha256:abc", OS: "linux", Distro: "debian 13"}
	st.Set(resource.Addr("packages.system", "vim"), resource.Attrs{"origin": "adopted", "version": "2:9.1"})
	st.Set(resource.Addr("services", "keyd"), resource.Attrs{"enabled": true, "previous": map[string]any{"enabled": false, "running": false}})
	st.Set(resource.Addr("files", "~/.zshrc"), resource.Attrs{"mode": "0644", "sha256": "9f"})
	s := &Store{Path: path, BackupDir: filepath.Join(dir, "backups"), Backups: 2}
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	if err := s.Save(st, now); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	want := `---
# Managed by msw. Change it with "msw state ...", not by hand.
kind: "state"
version: 1
lineage: "` + st.Lineage + `"
serial: 1
spec: "debian.yaml"
host:
  hostname: "debian"
  machine: "sha256:abc"
  os: "linux"
  distro: "debian 13"
last_apply: "2026-12-26T12:00:00Z"
resources:
  files:
    "~/.zshrc":
      mode: "0644"
      sha256: "9f"
  packages.system:
    vim:
      origin: "adopted"
      version: "2:9.1"
  services:
    keyd:
      enabled: true
      previous:
        enabled: false
        running: false
`
	if string(data) != want {
		t.Fatalf("got:\n%s", data)
	}
	if bin, err := exec.LookPath("yamllint"); err == nil {
		cfg, _ := filepath.Abs("../../.yamllint")
		if out, err := exec.Command(bin, "-c", cfg, path).CombinedOutput(); err != nil {
			t.Fatalf("yamllint: %s", out)
		}
	}
	s2 := &Store{Path: path}
	st2, err := s2.Load("debian.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Save(st2, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(path); string(again) != want {
		t.Fatal("unchanged state was rewritten")
	}
	st2.Set(resource.Addr("packages.system", "htop"), resource.Attrs{"origin": "created"})
	if err := s2.Save(st2, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	st3, _ := (&Store{Path: path}).Load("debian.yaml")
	if st3.Serial != 2 || !strings.HasPrefix(st3.LastApply, "2026-12-26T13") {
		t.Fatalf("serial/last_apply: %d %s", st3.Serial, st3.LastApply)
	}
	if st3.Resources["services"]["keyd"].Map("previous").Bool("running") {
		t.Fatal("nested attrs")
	}
}

func TestGuards(t *testing.T) {
	st := New("x.yaml")
	st.Host.Machine = "sha256:a"
	if err := st.CheckHost("sha256:b", "laptop"); err == nil || !strings.Contains(err.Error(), "laptop.yaml") {
		t.Fatalf("machine guard: %v", err)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "x.state.yaml")
	_ = os.WriteFile(p, []byte("---\nkind: \"state\"\nversion: 9\nresources: {}\n"), 0o644)
	if _, err := (&Store{Path: p}).Load("x.yaml"); err == nil || !strings.Contains(err.Error(), "no migration") && !strings.Contains(err.Error(), "newer") {
		t.Fatalf("version guard: %v", err)
	}
	if PathFor("dir/debian.sops.yaml") != "dir/debian.state.yaml" || PathFor("debian.yaml") != "debian.state.yaml" {
		t.Fatal("PathFor")
	}
}
