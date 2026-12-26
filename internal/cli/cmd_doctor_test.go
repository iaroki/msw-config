package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctor(t *testing.T) {
	e := newEnv(t)
	isolateAge(t, e)
	t.Setenv("MSW_BIN_APT_GET", "/usr/bin/true")
	t.Setenv("MSW_BIN_SUDO", "/usr/bin/true")
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	out, code := e.run("doctor", "-s", sp)
	if code != 0 {
		t.Fatalf("doctor: %d\n%s", code, out)
	}
	for _, want := range []string{
		"ok    facts: linux debian 13 (trixie), amd64, host debian, user tester, systemd",
		"ok    spec: debian.yaml (1 file(s))",
		"ok    apt-get: /usr/bin/true (env MSW_BIN_APT_GET)",
		"ok    sudo -n true: works without a password",
		"warn  session bus: none",
		"warn  age key: none found",
		"ok    state: " + filepath.Join(e.dir, "debian.state.yaml") + " (not created yet)",
		"ok    lock: ",
		"ok    user config: ",
		"config show --origin:\n---\n",
		"level: \"info\"  # default",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "fail  ") {
		t.Fatalf("unexpected failure:\n%s", out)
	}
	e.fake.Fail("sudo -n true", 1, "sudo: a password is required")
	t.Setenv("MSW_BIN_APT_GET", filepath.Join(e.dir, "missing-apt-get"))
	out, code = e.run("doctor", "-s", sp)
	if code != 1 || !strings.Contains(out, "fail  apt-get: ") || !strings.Contains(out, "(needed for packages.system)") || !strings.Contains(out, "warn  sudo -n true: ") {
		t.Fatalf("doctor with a missing binary: %d\n%s", code, out)
	}
}
