//go:build integration

package integration

import (
	"strings"
	"testing"
)

func pkgs(names ...string) string {
	var b strings.Builder
	b.WriteString("packages:\n  system:\n    install:\n")
	for _, n := range names {
		b.WriteString("      - \"" + n + "\"\n")
	}
	return b.String()
}

func TestAddReapplyRemove(t *testing.T) {
	b := newBox(t)
	b.spec(pkgs("vim", "htop"))
	b.mustApply()
	if !b.installed("vim") || !b.installed("htop") {
		t.Fatal("packages not installed")
	}
	out := b.mustApply()
	if !strings.Contains(out, "No changes") {
		t.Fatalf("re-apply made changes:\n%s", out)
	}
	b.spec(pkgs("htop"))
	b.mustApply()
	if b.installed("vim") {
		t.Fatal("vim still installed")
	}
}

func TestDriftRepair(t *testing.T) {
	b := newBox(t)
	b.spec(pkgs("htop"))
	b.mustApply()
	remove := "sudo apt-get remove -y -q htop"
	if distro == "fedora" {
		remove = "sudo dnf remove -y -q htop"
	}
	b.sh(remove)
	out, code := b.msw("check")
	if code != 2 || !strings.Contains(out, "htop") {
		t.Fatalf("check: exit %d\n%s", code, out)
	}
	b.mustApply()
	if !b.installed("htop") {
		t.Fatal("drift not repaired")
	}
}

func TestTargetedApply(t *testing.T) {
	b := newBox(t)
	b.spec(pkgs("htop", "tree"))
	out, code := b.msw("apply", "-y", "packages.system:htop")
	if code != 0 {
		t.Fatalf("targeted apply: %d\n%s", code, out)
	}
	if !b.installed("htop") || b.installed("tree") {
		t.Fatal("targeted apply touched more than htop")
	}
	b.mustApply()
}

func TestCollateralBlock(t *testing.T) {
	b := newBox(t)
	b.spec("packages:\n  system:\n    remove:\n      - \"sudo\"\n")
	out, code := b.msw("apply", "-y")
	if code != 3 {
		t.Fatalf("removing sudo was not blocked (exit %d)\n%s", code, out)
	}
	if !b.installed("sudo") {
		t.Fatal("sudo removed")
	}
}

func TestRepoAndPinnedPackage(t *testing.T) {
	if distro != "debian" {
		t.Skip("debian scenario")
	}
	b := newBox(t)
	b.spec(`repos:
  apt:
    hashicorp:
      uris: "https://apt.releases.hashicorp.com"
      suites: "trixie"
      components: "main"
      key_url: "https://apt.releases.hashicorp.com/gpg"
      key_fingerprint: "D55C0D1AC78A8D8126CB631CFC9CA96ACA026560"
packages:
  system:
    install:
      - name: "terraform"
        version: "1.9.*"
        hold: true
        repo: "hashicorp"
`)
	b.mustApply()
	out := b.sh("dpkg-query -W -f '${Version}' terraform")
	if !strings.HasPrefix(out, "1.9.") {
		t.Fatalf("terraform version %q", out)
	}
	if held := b.sh("apt-mark showhold"); !strings.Contains(held, "terraform") {
		t.Fatal("terraform not held")
	}
}

func TestKeydChain(t *testing.T) {
	if distro != "debian" {
		t.Skip("debian scenario")
	}
	b := newBox(t)
	// keyd exits without /dev/uinput, so the container only checks enabled.
	b.spec(`packages:
  system:
    install:
      - "keyd"
users:
  - name: "tester"
    groups:
      - "keyd"
services:
  keyd:
    enabled: true
`)
	b.mustApply()
	if g := b.sh("id -nG tester"); !strings.Contains(g, "keyd") {
		t.Fatalf("tester not in keyd: %s", g)
	}
	if e, _ := b.root("systemctl", "is-enabled", "keyd"); !strings.Contains(e, "enabled") {
		t.Fatalf("keyd not enabled: %s", e)
	}
}

func TestFileConflict(t *testing.T) {
	b := newBox(t)
	b.write("files/zshrc", "export EDITOR=vim\n")
	b.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
	b.mustApply()
	b.write("files/zshrc", "export EDITOR=nvim\n")
	b.sh("echo 'alias ll=ls' >> ~/.zshrc")
	out, code := b.msw("apply", "-y")
	if code == 0 {
		t.Fatalf("conflict did not fail in auto mode:\n%s", out)
	}
	out, code = b.msw("apply", "-y", "--on-conflict", "overwrite")
	if code != 0 {
		t.Fatalf("overwrite: %d\n%s", code, out)
	}
	if got := b.sh("cat ~/.zshrc"); got != "export EDITOR=nvim\n" {
		t.Fatalf("zshrc = %q", got)
	}
	b.idempotent()
}

func TestTakeoverRestore(t *testing.T) {
	b := newBox(t)
	b.sh("printf 'original\\n' > ~/.bashrc")
	b.write("files/bashrc", "managed\n")
	b.spec("files:\n  user:\n    files/bashrc: \"~/.bashrc\"\n")
	b.mustApply()
	if got := b.sh("cat ~/.bashrc ~/.bashrc.msw-orig"); got != "managed\noriginal\n" {
		t.Fatalf("after takeover: %q", got)
	}
	b.spec("")
	b.mustApply()
	if got := b.sh("cat ~/.bashrc; ls ~/.bashrc.msw-orig 2>/dev/null || true"); got != "original\n" {
		t.Fatalf("after removal: %q", got)
	}
}
