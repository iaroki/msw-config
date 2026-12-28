package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/facts"
	"msw/internal/testsys"
)

var fedora45 = facts.Facts{OS: "linux", Distro: "fedora", Version: "45", Arch: "x86_64", Hostname: "debian", User: "tester", Home: "/home/tester", SystemPM: "dnf5", MachineID: "sha256:m", Systemd: true}

const swapSpec = `repos:
  release:
    rpmfusion-free:
      package: "rpmfusion-free-release"
      url: "https://mirrors.rpmfusion.org/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm"
      key_fingerprint: "E9A4 91A3 DE24 7814 E7E0 67EA E06F 8ECD D651 FF2E"
packages:
  system:
    install:
      - name: "ffmpeg"
        replaces:
          - "lib*-free"
          - "ffmpeg-free"
      - name: "@multimedia"
        weak_deps: false
        exclude_packages:
          - "PackageKit-gstreamer-plugin"
        requires:
          - "packages.system:ffmpeg"
`

// fedoraEnv is a Fedora 45 box where RPM Fusion is already enabled by hand.
func fedoraEnv(t *testing.T) (*env, *testsys.Fedora) {
	e := newEnv(t)
	e.facts = fedora45
	sys := testsys.NewFedora(filepath.Join(e.dir, "root"))
	e.fake = sys.Wire(e.fake)
	for _, n := range []string{"ffmpeg-free", "libavcodec-free", "obs-studio", "rpmfusion-free-release"} {
		sys.Installed[n] = "1.0-1.fc45"
		sys.User[n] = true
	}
	sys.Repos["fedora"], sys.Repos["rpmfusion-free"] = true, true
	for _, n := range []string{"ffmpeg", "@multimedia", "htop", "gstreamer1-plugin-libav"} {
		sys.Offer[n] = ""
	}
	sys.Conflicts["ffmpeg"] = []string{"ffmpeg-free", "libavcodec-free"}
	return e, sys
}

func TestSwapPlanAndApply(t *testing.T) {
	e, sys := fedoraEnv(t)
	sp := e.spec(swapSpec)
	if out, code := e.run("validate", "-s", sp); code != 0 {
		t.Fatalf("validate: %d\n%s", code, out)
	}
	out, code := e.run("plan", "-s", sp, "--detailed-exitcode")
	if code != 2 || !has(out, "~ ffmpeg", "swap", "replaces ffmpeg-free", "erases: ffmpeg-free, libavcodec-free", "+ @multimedia") {
		t.Fatalf("plan: %d\n%s", code, out)
	}
	planFile := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", planFile); code != 0 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	if out, code := e.run("apply", planFile); code != 0 {
		t.Fatalf("apply saved plan: %d\n%s", code, out)
	}
	if _, ok := sys.Installed["ffmpeg-free"]; ok || !sys.Groups["multimedia"] {
		t.Fatalf("installed %v groups %v", sys.Installed, sys.Groups)
	}
	if out, code := e.run("plan", "-s", sp, "--detailed-exitcode"); code != 0 {
		t.Fatalf("second plan: %d\n%s", code, out)
	}
	if out, _ := e.run("state", "show", "-s", sp, "packages.system:ffmpeg"); !has(out, `replaced: "ffmpeg-free"`) {
		t.Fatalf("state:\n%s", out)
	}
}

func TestSwapCollateralAsksOrBlocks(t *testing.T) {
	e, sys := fedoraEnv(t)
	sys.Conflicts["ffmpeg"] = append(sys.Conflicts["ffmpeg"], "obs-studio")
	sp := e.spec(swapSpec)
	if out, code := e.run("apply", "-s", sp); code != 3 || !has(out, "replacing also takes other packages; use --allow-collateral") {
		t.Fatalf("auto mode: %d\n%s", code, out)
	}
	e.interactive()
	out, code := e.runIn("y\nn\n", "apply", "-s", sp)
	if code != 0 || !has(out, "swap packages.system:ffmpeg also removes obs-studio. Continue? [y/N]", "Cancelled.") {
		t.Fatalf("interactive: %d\n%s", code, out)
	}
	if _, ok := sys.Installed["obs-studio"]; !ok {
		t.Fatal("declined swap still ran")
	}
}

// The packages of the screenshot: a misspelled name is caught by plan, not by apply.
func TestUnavailablePackageFailsThePlan(t *testing.T) {
	e, sys := fedoraEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"gstreamer1-plugins-libav\"\n      - \"htop\"\n")
	out, code := e.run("plan", "-s", sp)
	if !has(out, "x gstreamer1-plugins-libav", "blocked: no package gstreamer1-plugins-libav in the enabled repos") {
		t.Fatalf("plan: %d\n%s", code, out)
	}
	if out, code := e.run("apply", "-s", sp); code != 3 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if _, ok := sys.Installed["htop"]; ok {
		t.Fatal("apply ran with a blocked change")
	}
}

func TestDnfOptionsAuthoring(t *testing.T) {
	e, _ := fedoraEnv(t)
	sp := e.spec(swapSpec)
	if out, code := e.run("fmt", "-s", sp); code != 0 {
		t.Fatalf("fmt: %d\n%s", code, out)
	}
	data, err := os.ReadFile(sp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "- \"lib*-free\"\n          - \"ffmpeg-free\"") {
		t.Fatalf("fmt reordered replaces, which names the primary package first:\n%s", data)
	}
	if out, code := e.run("render", "-s", sp, "--explain"); code != 0 || !has(out, "replaces:", "exclude_packages:", "weak_deps: false", "rpmfusion-free-release-45.noarch.rpm") {
		t.Fatalf("render --explain: %d\n%s", code, out)
	}
	if out, code := e.run("graph", "-s", sp); code != 0 || !has(out, "packages.system:@multimedia", "packages.system:ffmpeg", "repos.release:rpmfusion-free") {
		t.Fatalf("graph: %d\n%s", code, out)
	}
	if out, code := e.run("plan", "-s", sp, "repos.release"); code != 0 || !has(out, "rpmfusion-free", "already installed") {
		t.Fatalf("selector: %d\n%s", code, out)
	}
	e.facts = debian
	if out, code := e.run("validate", "-s", sp); code != 1 || !has(out, "ffmpeg: replaces is dnf-only") {
		t.Fatalf("validate on apt: %d\n%s", code, out)
	}
}
