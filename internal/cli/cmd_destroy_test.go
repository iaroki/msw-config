package cli

import (
	"strings"
	"testing"

	"msw/internal/ui"
)

func TestDestroyAutoModeNeedsConfirm(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"vim\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	for _, c := range []struct {
		args []string
		msg  string
	}{
		{nil, "needs both -y and --confirm debian"},
		{[]string{"-y"}, "needs both -y and --confirm debian"},
		{[]string{"--confirm", "debian"}, "needs both -y and --confirm debian"},
		{[]string{"-y", "--confirm", "laptop"}, "does not match this machine's hostname"},
	} {
		out, code := e.run(append([]string{"destroy", "-s", sp}, c.args...)...)
		if code != 1 || !strings.Contains(out, c.msg) {
			t.Fatalf("destroy %v: %d\n%s", c.args, code, out)
		}
		if !e.apt.Has("htop") || !e.apt.Has("vim") {
			t.Fatalf("destroy %v removed packages without confirmation", c.args)
		}
	}
	out, code := e.run("destroy", "-s", sp, "-y", "--confirm", "debian", "packages.system:vim")
	if code != 0 || !strings.Contains(out, "- vim") || strings.Contains(out, "- htop") {
		t.Fatalf("targeted destroy: %d\n%s", code, out)
	}
	if e.apt.Has("vim") || !e.apt.Has("htop") {
		t.Fatal("targeted destroy touched the wrong packages")
	}
	out, code = e.run("destroy", "-s", sp, "-y", "--confirm", "debian")
	if code != 0 || !strings.Contains(out, "Destroy complete") || e.apt.Has("htop") {
		t.Fatalf("destroy: %d\n%s", code, out)
	}
	if out, _ := e.run("state", "list", "-s", sp); out != "" {
		t.Fatalf("state after destroy:\n%s", out)
	}
	if out, code := e.run("destroy", "-s", sp, "-y", "--confirm", "debian"); code != 0 || !strings.Contains(out, "Nothing to destroy.") {
		t.Fatalf("second destroy: %d\n%s", code, out)
	}
	if out, code := e.run("plan", "-s", sp, "--detailed-exitcode"); code != 2 || !strings.Contains(out, "+ htop") {
		t.Fatalf("spec unchanged after destroy: %d\n%s", code, out)
	}
}

func TestConfirmDestroyPrompts(t *testing.T) {
	for _, c := range []struct {
		in, confirm string
		ok, err     bool
	}{
		{"y\ndebian\n", "", true, false},
		{"yes\n", "debian", true, false},
		{"n\n", "", false, false},
		{"\n", "debian", false, false},
		{"y\nlaptop\n", "", false, true},
	} {
		var errb strings.Builder
		ok, err := confirmDestroy(&ui.Prompter{In: strings.NewReader(c.in), Out: &errb}, 2, "debian", c.confirm)
		if ok != c.ok || (err != nil) != c.err {
			t.Fatalf("input %q: ok=%v err=%v", c.in, ok, err)
		}
		if !strings.HasPrefix(errb.String(), "Destroy 2 resources on debian? [y/N] ") {
			t.Fatalf("prompt: %q", errb.String())
		}
	}
}
