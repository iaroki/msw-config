package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/app"
	"msw/internal/facts"
	"msw/internal/runner"
	"msw/internal/testsys"
)

var debian = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Hostname: "debian", User: "tester", Home: "/home/tester", SystemPM: "apt", MachineID: "sha256:m", Systemd: true}

type env struct {
	t     *testing.T
	dir   string
	apt   *testsys.Apt
	fake  *runner.Fake
	facts facts.Facts
	// sudo counts privilege requests.
	sudo int
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, dir: t.TempDir(), apt: testsys.NewApt(), fake: &runner.Fake{}, facts: debian}
	e.apt.Wire(e.fake)
	t.Setenv("HOME", filepath.Join(e.dir, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(e.dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(e.dir, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(e.dir, "cache"))
	for _, k := range []string{"MSW_SPEC", "MSW_SKIP", "MSW_CONFIG", "MSW_INTERACTIVE", "MSW_OUTPUT_FORMAT", "MSW_OUTPUT_LEVEL"} {
		t.Setenv(k, "")
	}
	t.Setenv("MSW_AUTO", "1")
	return e
}

func (e *env) system() app.System {
	return app.System{
		Facts:  func(context.Context) facts.Facts { return e.facts },
		Runner: e.fake,
		Privilege: func(context.Context, string, time.Duration, bool) (func(), error) {
			e.sudo++
			return func() {}, nil
		},
	}
}

// interactive makes the next runs prompt, answering from stdin.
func (e *env) interactive() {
	e.t.Setenv("MSW_AUTO", "")
	e.t.Setenv("MSW_INTERACTIVE", "always")
}

func (e *env) spec(body string) string {
	e.t.Helper()
	p := filepath.Join(e.dir, "debian.yaml")
	if err := os.WriteFile(p, []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) run(args ...string) (string, int) {
	e.t.Helper()
	return e.runIn("", args...)
}

// runIn runs msw with stdin; the result is stdout followed by stderr.
func (e *env) runIn(stdin string, args ...string) (string, int) {
	e.t.Helper()
	var out, errb bytes.Buffer
	code := execute(context.Background(), e.system(), args, strings.NewReader(stdin), &out, &errb)
	return out.String() + errb.String(), code
}

func TestPlanApplyCycle(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"vim\"\n")
	out, code := e.run("plan", "-s", sp, "--detailed-exitcode")
	if code != 2 || !strings.Contains(out, "+ htop") || !strings.Contains(out, "Plan: 2 to create") {
		t.Fatalf("plan: code %d\n%s", code, out)
	}
	out, code = e.run("apply", "-s", sp)
	if code != 0 || !strings.Contains(out, "Apply complete: 2 applied") {
		t.Fatalf("apply: code %d\n%s", code, out)
	}
	if !e.apt.Has("htop") || !e.apt.Has("vim") {
		t.Fatal("packages not installed")
	}
	out, code = e.run("plan", "-s", sp, "--detailed-exitcode")
	if code != 0 || !strings.Contains(out, "No changes") {
		t.Fatalf("re-plan: code %d\n%s", code, out)
	}
	out, _ = e.run("state", "list", "-s", sp)
	if out != "packages.system:htop\npackages.system:vim\n" {
		t.Fatalf("state list:\n%s", out)
	}
	out, _ = e.run("state", "show", "-s", sp, "packages.system:htop")
	if !strings.Contains(out, "origin: \"created\"") {
		t.Fatalf("state show:\n%s", out)
	}
	e.apt.Uninstall("vim")
	out, code = e.run("check", "-s", sp)
	if code != 2 || !strings.Contains(out, "vim") {
		t.Fatalf("check: code %d\n%s", code, out)
	}
	out, code = e.run("plan", "-s", sp, "--output", "json")
	if code != 0 || !strings.Contains(out, `"address": "packages.system:vim"`) {
		t.Fatalf("json: code %d\n%s", code, out)
	}
}

func TestSavedPlan(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", pf); code != 0 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	data, _ := os.ReadFile(pf)
	if !strings.Contains(string(data), "kind: \"plan\"") || !strings.Contains(string(data), "packages.system:htop") {
		t.Fatalf("plan file:\n%s", data)
	}
	e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"jq\"\n")
	out, code := e.run("apply", pf)
	if code != 1 || !strings.Contains(out, "saved plan is stale: the spec changed") {
		t.Fatalf("stale: %d\n%s", code, out)
	}
	e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	out, code = e.run("apply", pf)
	if code != 0 || !e.apt.Has("htop") {
		t.Fatalf("apply plan: %d\n%s", code, out)
	}
	out, code = e.run("apply", pf)
	if code != 1 || !strings.Contains(out, "state moved") {
		t.Fatalf("reapply: %d\n%s", code, out)
	}
}

func TestStateEditing(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	e.run("apply", "-s", sp)
	if out, code := e.run("state", "mv", "-s", sp, "packages.system:htop", "packages.system:btop"); code != 0 {
		t.Fatalf("mv: %s", out)
	}
	out, _ := e.run("state", "list", "-s", sp)
	if out != "packages.system:btop\n" {
		t.Fatalf("after mv:\n%s", out)
	}
	if out, code := e.run("state", "rm", "-s", sp, "packages.system:btop"); code != 0 {
		t.Fatalf("rm: %s", out)
	}
	out, _ = e.run("state", "list", "-s", sp)
	if out != "" {
		t.Fatalf("after rm:\n%s", out)
	}
	if out, code := e.run("state", "import", "-s", sp, "packages.system:htop"); code != 0 || !strings.Contains(out, "Imported") {
		t.Fatalf("import: %d %s", code, out)
	}
	out, _ = e.run("state", "show", "-s", sp, "packages.system:htop")
	if !strings.Contains(out, "origin: \"adopted\"") {
		t.Fatalf("import origin:\n%s", out)
	}
}

func TestSkipAndTargets(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"vim\"\n")
	out, code := e.run("apply", "-s", sp, "packages.system:htop")
	if code != 0 || !e.apt.Has("htop") || e.apt.Has("vim") {
		t.Fatalf("targeted: %d\n%s", code, out)
	}
	out, _ = e.run("plan", "-s", sp, "-x", "packages.system")
	if !strings.Contains(out, "skip: packages.system (flag -x)") || !strings.Contains(out, "No changes") {
		t.Fatalf("skip:\n%s", out)
	}
}

func TestValidateAndRender(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n    remove:\n      - \"htop\"\n")
	out, code := e.run("validate", "-s", sp)
	if code != 1 || !strings.Contains(out, "htop") {
		t.Fatalf("validate: %d\n%s", code, out)
	}
	sp = e.spec("vars:\n  editor: \"vim\"\npackages:\n  system:\n    install:\n      - \"${editor}\"\n")
	out, code = e.run("render", "-s", sp, "--explain")
	if code != 0 || !strings.Contains(out, "- \"vim\"  # debian.yaml:") {
		t.Fatalf("render: %d\n%s", code, out)
	}
}

func TestUpdateAndImport(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - name: \"terraform\"\n        version: \"1.9.*\"\n")
	e.apt.Available["htop"] = []string{"3.3.0-1"}
	e.apt.Available["terraform"] = []string{"1.10.0-1", "1.9.8-1"}
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %s", out)
	}
	e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
	out, code := e.run("update", "-s", sp)
	if code != 0 || !strings.Contains(out, "packages.system:htop  3.3.0-1 -> 3.4.0-1") {
		t.Fatalf("update: %d\n%s", code, out)
	}
	if v := e.apt.Installed["terraform"].Version; v != "1.9.8-1" {
		t.Fatalf("pinned terraform upgraded to %s", v)
	}
	out, _ = e.run("state", "show", "-s", sp, "packages.system:htop")
	if !strings.Contains(out, "3.4.0-1") {
		t.Fatalf("state not refreshed:\n%s", out)
	}
	e.apt.Installed["libncursesw6"] = &testsys.AptPkg{Version: "6.5-1", Priority: "optional", RDeps: []string{"htop"}}
	e.apt.Installed["base-files"] = &testsys.AptPkg{Version: "13.5", Priority: "required"}
	e.apt.Installed["libncursesw6"].Auto = false
	out, code = e.run("import", "-s", sp, "--modules", "packages.system")
	if code != 0 || !strings.Contains(out, "kind: \"layer\"") || !strings.Contains(out, "- \"htop\"") {
		t.Fatalf("import: %d\n%s", code, out)
	}
	if strings.Contains(out, "libncursesw6") || strings.Contains(out, "base-files") {
		t.Fatalf("import lists dependencies or base packages:\n%s", out)
	}
}

func TestFilesCommands(t *testing.T) {
	e := newEnv(t)
	home := filepath.Join(e.dir, "home")
	if err := os.MkdirAll(filepath.Join(e.dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, "files", "zshrc"), []byte("export EDITOR=vim\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.facts.Home = home
	sp := e.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".zshrc")); string(b) != "export EDITOR=vim\n" {
		t.Fatalf("zshrc = %q", b)
	}
	_ = os.WriteFile(filepath.Join(home, ".zshrc"), []byte("export EDITOR=nvim\n"), 0o644)
	out, code := e.run("files", "diff", "-s", sp, "~/.zshrc")
	if code != 0 || !strings.Contains(out, "-export EDITOR=nvim") || !strings.Contains(out, "+export EDITOR=vim") {
		t.Fatalf("diff: %d\n%s", code, out)
	}
	if out, code := e.run("files", "pull", "-s", sp, "~/.zshrc"); code != 0 {
		t.Fatalf("pull: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(e.dir, "files", "zshrc")); string(b) != "export EDITOR=nvim\n" {
		t.Fatalf("source after pull = %q", b)
	}
}

func TestProvidedName(t *testing.T) {
	e := newEnv(t)
	e.apt.Installed["vim-nox"] = &testsys.AptPkg{Version: "2:9.1-1", Priority: "optional", Provides: []string{"vim", "editor"}}
	sp := e.spec("packages:\n  system:\n    install:\n      - \"vim\"\n")
	out, code := e.run("apply", "-s", sp, "-y")
	if code != 0 || !strings.Contains(out, "adopt") {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if out, code = e.run("plan", "-s", sp, "--detailed-exitcode"); code != 0 {
		t.Fatalf("plan after adopt: %d\n%s", code, out)
	}
	sp = e.spec("packages:\n  system:\n    remove:\n      - \"vim\"\n")
	if out, code = e.run("apply", "-s", sp, "-y"); code != 0 || e.apt.Has("vim-nox") {
		t.Fatalf("remove provided name: %d\n%s", code, out)
	}
}

func TestPrivilegeToolRemovalBlocked(t *testing.T) {
	e := newEnv(t)
	e.apt.Installed["sudo"] = &testsys.AptPkg{Version: "1.9.16", Priority: "optional"}
	sp := e.spec("packages:\n  system:\n    remove:\n      - \"sudo\"\n")
	out, code := e.run("apply", "-s", sp, "-y")
	if code != 3 || !e.apt.Has("sudo") || !strings.Contains(out, "privilege tool") {
		t.Fatalf("sudo removal not blocked: %d\n%s", code, out)
	}
}

func TestRefreshForgetsResourcesGoneEverywhere(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	if out, code := e.run("apply", "-s", sp, "-y"); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	e.apt.Uninstall("htop")
	sp = e.spec("")
	out, code := e.run("refresh", "-s", sp)
	if code != 0 || !strings.Contains(out, "forgot 1") {
		t.Fatalf("refresh: %d\n%s", code, out)
	}
	if out, _ = e.run("state", "list", "-s", sp); strings.Contains(out, "htop") {
		t.Fatalf("htop still in state:\n%s", out)
	}
}
