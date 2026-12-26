//go:build integration

package integration

import (
	"strings"
	"testing"
)

func TestDnfRepoAndHold(t *testing.T) {
	if distro != "fedora" {
		t.Skip("fedora scenario")
	}
	b := newBox(t)
	b.spec(`repos:
  dnf:
    docker:
      baseurl: "https://download.docker.com/linux/fedora/$releasever/$basearch/stable"
      gpgkey: "https://download.docker.com/linux/fedora/gpg"
      key_fingerprint: "060A61C51B558A7F742B77AAC52FEB6B621E9F35"
packages:
  system:
    install:
      - name: "docker-compose-plugin"
        repo: "docker"
        hold: true
`)
	b.mustApply()
	if !b.installed("docker-compose-plugin") {
		t.Fatal("docker-compose-plugin not installed")
	}
	if locks := b.sh("dnf versionlock list 2>/dev/null"); !strings.Contains(locks, "docker-compose-plugin") {
		t.Fatalf("not held:\n%s", locks)
	}
	b.spec("")
	b.mustApply()
	if b.installed("docker-compose-plugin") {
		t.Fatal("package still installed")
	}
	if out := b.sh("ls /etc/yum.repos.d/msw-docker.repo 2>/dev/null || true"); out != "" {
		t.Fatalf("repo file left: %s", out)
	}
}

func TestCopr(t *testing.T) {
	if distro != "fedora" {
		t.Skip("fedora scenario")
	}
	b := newBox(t)
	b.spec("repos:\n  copr:\n    - \"atim/starship\"\n" + pkgs("starship"))
	b.mustApply()
	if !b.installed("starship") {
		t.Fatal("starship not installed")
	}
	b.spec("")
	b.mustApply()
	if b.installed("starship") {
		t.Fatal("starship still installed")
	}
	if out := b.sh("dnf copr list 2>/dev/null || true"); strings.Contains(out, "atim/starship") {
		t.Fatalf("copr still enabled:\n%s", out)
	}
}
