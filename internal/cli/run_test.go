package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/testsys"
)

// runSplit runs msw and returns stdout and stderr separately.
func (e *env) runSplit(args ...string) (stdout, stderr string, code int) {
	e.t.Helper()
	var out, errb bytes.Buffer
	code = execute(context.Background(), e.system(), args, strings.NewReader(""), &out, &errb)
	return out.String(), errb.String(), code
}

const twoPkgs = "packages:\n  system:\n    install:\n      - \"htop\"\n      - \"vim\"\n"

func TestExcludeAliasCombinesWithSkip(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	out, code := e.run("plan", "-s", sp, "-x", "packages.system:htop", "--exclude", "packages.system:vim")
	if code != 0 || !strings.Contains(out, "skip: packages.system:htop (flag -x)") || !strings.Contains(out, "skip: packages.system:vim (flag -x)") || !strings.Contains(out, "No changes") {
		t.Fatalf("skips: %d\n%s", code, out)
	}
}

func TestSelectorArgsRejectFiles(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	layer := filepath.Join(e.dir, "base.yaml")
	writeTestFile(t, layer, "---\nkind: \"layer\"\nversion: 1\n")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"plan", sp}, "is a spec, not a selector; pass it with -s"},
		{[]string{"apply", "-s", sp, layer}, "layers cannot be applied"},
		{[]string{"check", "-s", sp, "packages", sp}, "is a spec, not a selector"},
	} {
		out, code := e.run(c.args...)
		if code != 1 || !strings.Contains(out, c.want) {
			t.Errorf("%v: %d\n%s", c.args, code, out)
		}
	}
}

func TestInteractiveApprove(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	e.interactive()
	out, code := e.runIn("n\n", "apply", "-s", sp)
	if code != 0 || !strings.Contains(out, "Apply 2 changes? [y/N/s]") || !strings.Contains(out, "Apply cancelled.") || e.apt.Has("htop") {
		t.Fatalf("declined: %d\n%s", code, out)
	}
	out, code = e.runIn("s\n2\n", "apply", "-s", sp)
	if code != 0 || !strings.Contains(out, " 2) + packages.system:vim") || e.apt.Has("htop") || !e.apt.Has("vim") {
		t.Fatalf("select: %d\n%s", code, out)
	}
	out, code = e.runIn("s\n\n", "apply", "-s", sp)
	if code != 0 || !strings.Contains(out, "Apply 1 change? [y/N/s]") || !strings.Contains(out, "Nothing selected.") || e.apt.Has("htop") {
		t.Fatalf("select none: %d\n%s", code, out)
	}
	out, code = e.runIn("y\n", "apply", "-s", sp)
	if code != 0 || !e.apt.Has("htop") {
		t.Fatalf("approve: %d\n%s", code, out)
	}
}

func TestAutoApproveOverridesInteractiveSetting(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	e.interactive()
	out, code := e.run("apply", "-s", sp, "-y")
	if code != 0 || strings.Contains(out, "[y/N/s]") || !e.apt.Has("htop") {
		t.Fatalf("-y with interactive: always: %d\n%s", code, out)
	}
}

func TestUnmatchedTargetWarns(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	out, code := e.run("plan", "-s", sp, "packages.system:nope")
	if code != 0 || !strings.Contains(out, "target packages.system:nope matches nothing in the spec or state") {
		t.Fatalf("plan: %d\n%s", code, out)
	}
	out, _ = e.run("plan", "-s", sp, "packages.system:htop")
	if strings.Contains(out, "matches nothing") {
		t.Fatalf("matching target warned:\n%s", out)
	}
}

func TestJSONOutputKeepsStdoutParseable(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	stdout, stderr, code := e.runSplit("apply", "-s", sp, "--output", "json")
	if code != 0 || !json.Valid([]byte(stdout)) {
		t.Fatalf("apply json: %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "Apply complete: 2 applied") {
		t.Fatalf("summary not on stderr:\n%s", stderr)
	}
}

func TestPrivilegeOnlyForSystemChanges(t *testing.T) {
	dry := newEnv(t)
	sp := dry.spec(twoPkgs)
	if out, code := dry.run("apply", "-s", sp, "--dry-run"); code != 0 || dry.sudo != 0 {
		t.Fatalf("dry-run: %d sudo=%d\n%s", code, dry.sudo, out)
	}
	if _, err := os.Stat(filepath.Join(dry.dir, "debian.state.yaml")); err == nil {
		t.Fatal("dry-run wrote state")
	}
	e := newEnv(t)
	sp = e.spec(twoPkgs)
	if out, code := e.run("apply", "-s", sp); code != 0 || e.sudo != 1 {
		t.Fatalf("apply: %d sudo=%d\n%s", code, e.sudo, out)
	}
	if out, code := e.run("apply", "-s", sp); code != 0 || e.sudo != 1 {
		t.Fatalf("no-op apply asked for privilege: %d sudo=%d\n%s", code, e.sudo, out)
	}
}

func TestApplyUpdateSetting(t *testing.T) {
	e := newEnv(t)
	e.apt.Available["htop"] = []string{"3.3.0-1"}
	sp := e.spec("settings:\n  apply:\n    update: true\npackages:\n  system:\n    install:\n      - \"htop\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %s", out)
	}
	e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
	out, code := e.run("apply", "-s", sp)
	if code != 0 || !strings.Contains(out, "packages.system:htop  3.3.0-1 -> 3.4.0-1") {
		t.Fatalf("apply with apply.update: %d\n%s", code, out)
	}
}

func TestStateExportTo(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	dst := filepath.Join(e.dir, "copy.yaml")
	if out, code := e.run("state", "export", "-s", sp, "--to", dst); code != 1 || !strings.Contains(out, "no state file") {
		t.Fatalf("export without state: %d\n%s", code, out)
	}
	e.run("apply", "-s", sp)
	if out, code := e.run("state", "export", "-s", sp, "--to", dst); code != 0 {
		t.Fatalf("export --to: %d\n%s", code, out)
	}
	src, _ := os.ReadFile(filepath.Join(e.dir, "debian.state.yaml"))
	if got := readTestFile(t, dst); got != string(src) {
		t.Fatalf("copy differs:\n%s", got)
	}
}

func TestSavedPlanRejectsSpecAndUpdate(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", pf); code != 0 {
		t.Fatalf("plan --out: %s", out)
	}
	if out, code := e.run("apply", "-s", sp, pf); code != 1 || !strings.Contains(out, "a saved plan records --spec; drop it") {
		t.Fatalf("-s with saved plan: %d\n%s", code, out)
	}
	if out, code := e.run("apply", "--update", pf); code != 1 || !strings.Contains(out, "--update cannot be combined") {
		t.Fatalf("--update with saved plan: %d\n%s", code, out)
	}
	if out, code := e.run("plan", pf); code != 1 || !strings.Contains(out, "is a saved plan") {
		t.Fatalf("plan <file>: %d\n%s", code, out)
	}
}

func TestSavedPlanKeepsTargets(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", pf, "packages.system:htop"); code != 0 {
		t.Fatalf("plan --out: %s", out)
	}
	if out, code := e.run("apply", pf); code != 0 || !e.apt.Has("htop") || e.apt.Has("vim") {
		t.Fatalf("apply targeted plan: %d\n%s", code, out)
	}
}

func TestSavedPlanReplaysRunOptions(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("vars:\n  tool: \"htop\"\npackages:\n  system:\n    install:\n      - \"vim\"\n      - name: \"${tool}\"\n        requires:\n          - \"packages.system:vim\"\n")
	e.apt.Installed["vim"] = &testsys.AptPkg{Version: "1"}
	st := filepath.Join(e.dir, "elsewhere", "debian.state.yaml")
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--state", st, "--var", "tool=tree", "--no-deps", "--out", pf, "packages.system:tree"); code != 0 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	if out, code := e.run("apply", pf); code != 1 || !strings.Contains(out, "made with --var for tool") {
		t.Fatalf("apply without --var: %d\n%s", code, out)
	}
	if out, code := e.run("apply", "--no-deps", pf); code != 1 || !strings.Contains(out, "a saved plan records --no-deps; drop it") {
		t.Fatalf("apply with --no-deps: %d\n%s", code, out)
	}
	if out, code := e.run("apply", "--var", "tool=tree", pf); code != 0 || !e.apt.Has("tree") {
		t.Fatalf("apply saved plan: %d\n%s", code, out)
	}
	if _, err := os.Stat(st); err != nil {
		t.Fatalf("state not written to --state: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "debian.state.yaml")); !os.IsNotExist(err) {
		t.Fatalf("state written next to the spec: %v", err)
	}
}

func TestDestroyInteractive(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	e.run("apply", "-s", sp)
	e.interactive()
	out, code := e.runIn("y\nwrong\n", "destroy", "-s", sp)
	if code != 1 || !strings.Contains(out, "hostname does not match") || !e.apt.Has("htop") {
		t.Fatalf("wrong hostname: %d\n%s", code, out)
	}
	out, code = e.runIn("n\n", "destroy", "-s", sp)
	if code != 0 || !strings.Contains(out, "Destroy cancelled.") || !e.apt.Has("htop") {
		t.Fatalf("declined: %d\n%s", code, out)
	}
	out, code = e.runIn("y\ndebian\n", "destroy", "-s", sp)
	if code != 0 || !strings.Contains(out, "mode: destroy") || e.apt.Has("htop") || e.apt.Has("vim") {
		t.Fatalf("destroy: %d\n%s", code, out)
	}
}

func TestInterruptedRun(t *testing.T) {
	e := newEnv(t)
	sp := e.spec(twoPkgs)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errb bytes.Buffer
	code := execute(ctx, e.system(), []string{"apply", "-s", sp}, strings.NewReader(""), &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "Error: interrupted") || e.apt.Has("htop") {
		t.Fatalf("cancelled: %d\n%s%s", code, out.String(), errb.String())
	}
}

func TestCollateralRemoval(t *testing.T) {
	e := newEnv(t)
	e.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", Priority: "optional", RDeps: []string{"foo"}}
	e.apt.Installed["foo"] = &testsys.AptPkg{Version: "1.0", Priority: "optional"}
	sp := e.spec("packages:\n  system:\n    remove:\n      - \"libfoo\"\n")
	if out, code := e.run("apply", "-s", sp); code != 3 || !e.apt.Has("libfoo") {
		t.Fatalf("auto mode: %d\n%s", code, out)
	}
	e.interactive()
	out, code := e.runIn("y\nn\n", "apply", "-s", sp)
	if code != 0 || !strings.Contains(out, "The packages.system removals also remove foo. Continue? [y/N]") || !strings.Contains(out, "Cancelled.") || !e.apt.Has("libfoo") {
		t.Fatalf("declined: %d\n%s", code, out)
	}
	out, code = e.runIn("y\ny\n", "apply", "-s", sp)
	if code != 0 || e.apt.Has("libfoo") || e.apt.Has("foo") {
		t.Fatalf("confirmed: %d\n%s", code, out)
	}
}
