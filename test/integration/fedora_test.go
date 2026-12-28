//go:build integration

package integration

import (
	"runtime"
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

// rpmFusionSpec is the RPM Fusion setup from the user guide; the Intel driver is x86-only.
func rpmFusionSpec() string {
	s := `repos:
  release:
    rpmfusion-free:
      package: "rpmfusion-free-release"
      url: "https://mirrors.rpmfusion.org/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm"
      key_fingerprint: "E9A491A3DE247814E7E067EAE06F8ECDD651FF2E"
    rpmfusion-nonfree:
      package: "rpmfusion-nonfree-release"
      url: "https://mirrors.rpmfusion.org/nonfree/fedora/rpmfusion-nonfree-release-${facts.version}.noarch.rpm"
      key_fingerprint: "79BDB88F9BBF73910FD4095B6A2AF96194843C65"
packages:
  system:
    install:
      - name: "ffmpeg"
        replaces:
          - "ffmpeg-free"
          - "lib*-free"
        requires:
          - "repos.release:rpmfusion-free"
      - name: "@multimedia"
        weak_deps: false
        exclude_packages:
          - "PackageKit-gstreamer-plugin"
          - "libva-intel-media-driver"
        requires:
          - "packages.system:ffmpeg"
`
	if runtime.GOARCH == "amd64" {
		s += `          - "packages.system:intel-media-driver"
      - name: "intel-media-driver"
        replaces:
          - "libva-intel-media-driver"
        requires:
          - "repos.release:rpmfusion-nonfree"
`
	}
	return s
}

func TestRPMFusionSwap(t *testing.T) {
	if distro != "fedora" {
		t.Skip("fedora scenario")
	}
	b := newBox(t)
	stock := "ffmpeg-free"
	if runtime.GOARCH == "amd64" {
		stock += " libva-intel-media-driver"
	}
	b.sh("sudo dnf install -y -q " + stock)
	b.spec(rpmFusionSpec())
	out, code := b.msw("plan")
	if code != 0 || !strings.Contains(out, "replaces ffmpeg-free") || !strings.Contains(out, "resolved after repo setup") {
		t.Fatalf("plan: exit %d\n%s", code, out)
	}
	b.mustApply()
	for _, p := range []string{"ffmpeg", "rpmfusion-free-release", "rpmfusion-nonfree-release"} {
		if _, code := b.exec("tester", "rpm", "-q", p); code != 0 {
			t.Fatalf("%s not installed", p)
		}
	}
	if _, code := b.exec("tester", "rpm", "-q", "ffmpeg-free"); code == 0 {
		t.Fatal("ffmpeg-free still installed")
	}
	if _, code := b.exec("tester", "rpm", "-q", "PackageKit-gstreamer-plugin"); code == 0 {
		t.Fatal("excluded group package installed")
	}

	b.sh("sudo dnf swap -y -q --allowerasing ffmpeg ffmpeg-free")
	out, code = b.msw("plan", "--detailed-exitcode")
	if code != 2 || !strings.Contains(out, "swap         replaces ffmpeg-free") || strings.Count(out, "~ ") != 1 {
		t.Fatalf("plan after ffmpeg-free returned: exit %d\n%s", code, out)
	}
	b.mustApply()

	b.sh("sudo dnf config-manager setopt rpmfusion-free.enabled=0")
	out, code = b.msw("plan", "--detailed-exitcode")
	if code != 2 || !strings.Contains(out, "repair: enable rpmfusion-free") {
		t.Fatalf("plan after disabling the repo: exit %d\n%s", code, out)
	}
	b.mustApply()

	b.spec("")
	// The swap back also erases RPM Fusion's ffmpeg libraries, which replaces does not name.
	if out, code := b.msw("plan"); code != 3 || !strings.Contains(out, "swap back") || !strings.Contains(out, "use --allow-collateral") {
		t.Fatalf("plan after dropping everything: exit %d\n%s", code, out)
	}
	b.mustApply("--allow-collateral")
	if _, code := b.exec("tester", "rpm", "-q", "ffmpeg-free"); code != 0 {
		t.Fatal("ffmpeg-free not restored")
	}
	if _, code := b.exec("tester", "rpm", "-q", "rpmfusion-free-release"); code == 0 {
		t.Fatal("release package left installed")
	}
}
