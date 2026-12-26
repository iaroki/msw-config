package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"msw/internal/testsys"
)

type acc struct {
	*env
	lin  *testsys.Linux
	fp   *testsys.Flatpak
	home string
}

func newAcc(t *testing.T) *acc {
	e := newEnv(t)
	lin, err := testsys.NewLinux(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lin.Wire(e.fake)
	lin.Installed = e.apt.Has
	lin.Provides["keyd"] = testsys.Provides{Groups: []string{"keyd"}, Units: []string{"keyd"}}
	fp := testsys.NewFlatpak()
	fp.Wire(e.fake)
	stub := filepath.Join(e.dir, "bin", "flatpak")
	if err := os.MkdirAll(filepath.Dir(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MSW_BIN_FLATPAK", stub)
	e.facts.Home = filepath.Join(e.dir, "home")
	if err := os.MkdirAll(e.facts.Home, 0o755); err != nil {
		t.Fatal(err)
	}
	return &acc{env: e, lin: lin, fp: fp, home: e.facts.Home}
}

func (a *acc) run(args ...string) (string, int) {
	a.t.Helper()
	sys := a.system()
	sys.Runner = a.lin.Runner(a.fake)
	var out, errb bytes.Buffer
	code := execute(context.Background(), sys, args, strings.NewReader(""), &out, &errb)
	return out.String() + errb.String(), code
}

func (a *acc) write(rel, body string) string {
	a.t.Helper()
	p := filepath.Join(a.dir, rel)
	if strings.HasPrefix(rel, "~/") {
		p = filepath.Join(a.home, rel[2:])
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		a.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		a.t.Fatal(err)
	}
	return p
}

func (a *acc) read(rel string) string {
	a.t.Helper()
	p := filepath.Join(a.dir, rel)
	if strings.HasPrefix(rel, "~/") {
		p = filepath.Join(a.home, rel[2:])
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

// converged fails unless a plan shows no changes.
func (a *acc) converged(sp string) {
	a.t.Helper()
	if out, code := a.run("plan", "-s", sp, "--detailed-exitcode"); code != 0 {
		a.t.Fatalf("not idempotent: plan exit %d\n%s", code, out)
	}
}

func (a *acc) mustApply(sp string, args ...string) string {
	a.t.Helper()
	out, code := a.run(append([]string{"apply", "-s", sp}, args...)...)
	if code != 0 {
		a.t.Fatalf("apply %v: exit %d\n%s", args, code, out)
	}
	return out
}

func has(out string, subs ...string) bool {
	for _, s := range subs {
		if !strings.Contains(out, s) {
			return false
		}
	}
	return true
}

func pkgs(names ...string) string {
	b := "packages:\n  system:\n    install:\n"
	for _, n := range names {
		b += "      - \"" + n + "\"\n"
	}
	return b
}

const keydChain = "packages:\n  system:\n    install:\n      - \"keyd\"\n      - \"htop\"\nservices:\n  keyd:\n    enabled: true\n    running: true\n"

func TestAccImportThenPlanAdoptsOnly(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	e.apt.Installed["git"] = &testsys.AptPkg{Version: "1:2.47-1"}
	e.apt.Installed["libpcre2"] = &testsys.AptPkg{Version: "10.42-4", Auto: true, RDeps: []string{"git"}}
	e.apt.Installed["base-files"] = &testsys.AptPkg{Version: "13.5", Priority: "required", Essential: true}
	sp := e.spec("")
	if out, code := e.run("import", "-s", sp, "--modules", "packages.system", "--out", filepath.Join(e.dir, "imported.yaml")); code != 0 {
		t.Fatalf("import: %d\n%s", code, out)
	}
	sp = e.spec("include:\n  - \"imported.yaml\"\n")
	out, code := e.run("plan", "-s", sp, "--detailed-exitcode")
	if code != 2 || !has(out, "= git", "= htop", "2 to adopt") || has(out, "to create", "libpcre2", "base-files") {
		t.Fatalf("plan after import: %d\n%s", code, out)
	}
	e.fake.Reset()
	e.mustApply(sp)
	if m := e.fake.Mutations(); len(m) != 0 {
		t.Fatalf("adopt-only apply changed the system: %v", m)
	}
	e.converged(sp)
}

func TestAccEmptySpecLeavesUnmanagedPackagesAlone(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	e.apt.Installed["libpcre2"] = &testsys.AptPkg{Version: "10.42-4", Auto: true}
	sp := e.spec("")
	if out, code := e.run("plan", "-s", sp, "--detailed-exitcode"); code != 0 || !has(out, "No changes") {
		t.Fatalf("empty spec plan: %d\n%s", code, out)
	}
}

func TestAccDropFromSpecUninstallsCreatedAndAdoptedKeepsImplicit(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["vim"] = &testsys.AptPkg{Version: "2:9.1-1"}
	sp := e.spec(pkgs("htop", "vim") + "  flatpak:\n    init: true\n    install:\n      - \"org.gnome.Calculator\"\n")
	e.mustApply(sp)
	if !e.apt.Has("flatpak") || !e.apt.Has("htop") || len(e.fp.Apps) != 1 {
		t.Fatalf("first apply: flatpak=%v htop=%v apps=%d", e.apt.Has("flatpak"), e.apt.Has("htop"), len(e.fp.Apps))
	}
	e.converged(sp)
	for addr, origin := range map[string]string{"packages.system:htop": "created", "packages.system:vim": "adopted", "packages.system:flatpak": "implicit"} {
		if out, _ := e.run("state", "show", "-s", sp, addr); !has(out, "origin: \""+origin+"\"") {
			t.Errorf("%s origin, want %s:\n%s", addr, origin, out)
		}
	}
	sp = e.spec("")
	out, code := e.run("plan", "-s", sp)
	if code != 0 || !has(out, "- htop", "- vim", "org.gnome.Calculator") {
		t.Fatalf("plan after drop: %d\n%s", code, out)
	}
	e.mustApply(sp)
	if e.apt.Has("htop") || e.apt.Has("vim") || len(e.fp.Apps) != 0 {
		t.Fatalf("dropped packages still installed: htop=%v vim=%v apps=%d", e.apt.Has("htop"), e.apt.Has("vim"), len(e.fp.Apps))
	}
	if !e.apt.Has("flatpak") {
		t.Fatal("implicit flatpak package was uninstalled")
	}
	if out, _ := e.run("state", "list", "-s", sp); out != "" {
		t.Fatalf("state after drop:\n%s", out)
	}
	e.converged(sp)
}

func TestAccSelectorMatchesStateForRemovals(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop", "vim"))
	e.mustApply(sp)
	sp = e.spec(pkgs("htop"))
	e.mustApply(sp, "packages")
	if e.apt.Has("vim") || !e.apt.Has("htop") {
		t.Fatal("apply packages did not uninstall the package dropped from the spec")
	}
	sp = e.spec(pkgs("htop", "jq", "tmux"))
	e.fake.Reset()
	e.mustApply(sp, "packages.system:jq")
	if m := strings.Join(e.fake.Mutations(), "\n"); !e.apt.Has("jq") || e.apt.Has("tmux") || has(m, "htop", "tmux") {
		t.Fatalf("targeted apply touched more than jq:\n%s", m)
	}
}

func TestAccTargetPullsDependenciesNoDepsDoesNot(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(keydChain)
	out, code := e.run("apply", "-s", sp, "--no-deps", "services:keyd")
	if code == 0 || e.apt.Has("keyd") {
		t.Fatalf("--no-deps with an unsatisfied dependency: %d\n%s", code, out)
	}
	out, code = e.run("plan", "-s", sp, "services:keyd")
	if code != 0 || !has(out, "+ keyd", "(dependency of selection)") || has(out, "htop") {
		t.Fatalf("targeted plan: %d\n%s", code, out)
	}
	e.mustApply(sp, "services:keyd")
	u, ok := e.lin.Unit("keyd")
	if !e.apt.Has("keyd") || e.apt.Has("htop") || !ok || u.Enabled != "enabled" || !u.Active {
		t.Fatalf("targeted apply: keyd=%v htop=%v unit=%+v", e.apt.Has("keyd"), e.apt.Has("htop"), u)
	}
	out, code = e.run("plan", "-s", sp, "--no-deps", "services:keyd", "--detailed-exitcode")
	if code != 0 {
		t.Fatalf("--no-deps with a satisfied dependency: %d\n%s", code, out)
	}
}

func TestAccSkipNeverUninstalls(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop", "vim"))
	e.mustApply(sp)
	before := e.read("debian.state.yaml")
	sp = e.spec(pkgs("htop"))
	for _, args := range [][]string{{"-x", "packages.system:vim"}, {"-x", "packages.system"}, {"--skip", "packages"}} {
		out := e.mustApply(sp, args...)
		if !e.apt.Has("vim") || has(out, "- vim") {
			t.Fatalf("skip %v uninstalled vim:\n%s", args, out)
		}
	}
	t.Setenv("MSW_SKIP", "dconf,packages.system")
	if out := e.mustApply(sp); !e.apt.Has("vim") || !has(out, "skip: packages.system (env MSW_SKIP)") {
		t.Fatalf("MSW_SKIP:\n%s", out)
	}
	if after := e.read("debian.state.yaml"); after != before {
		t.Fatalf("skipped run changed the state:\n%s\n---\n%s", before, after)
	}
	t.Setenv("MSW_SKIP", "")
	e.mustApply(sp)
	if e.apt.Has("vim") {
		t.Fatal("vim not removed once the skip is gone")
	}
}

func TestAccSkippedUnsatisfiedDependencyFailsAtPlan(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(keydChain)
	out, code := e.run("plan", "-s", sp, "-x", "packages.system")
	if code != 1 || !has(out, "services:keyd requires packages.system:keyd, which is skipped and not installed") {
		t.Fatalf("plan: %d\n%s", code, out)
	}
	e.apt.Installed["keyd"] = &testsys.AptPkg{Version: "2.5.0-1"}
	e.mustApply(sp, "-x", "packages.system")
	if u, _ := e.lin.Unit("keyd"); !u.Active || e.apt.Has("htop") {
		t.Fatalf("service with a satisfied skipped dependency: %+v htop=%v", u, e.apt.Has("htop"))
	}
}

func TestAccRemoveGlobs(t *testing.T) {
	e := newAcc(t)
	for _, n := range []string{"libreoffice-core", "libreoffice-writer", "fcitx5-mozc", "mozc-data", "vim"} {
		e.apt.Installed[n] = &testsys.AptPkg{Version: "1.0-1"}
	}
	sp := e.spec("packages:\n  system:\n    remove:\n      - \"libreoffice*\"\n      - \"*mozc*\"\n")
	out, code := e.run("plan", "-s", sp)
	if code != 0 || !has(out, "libreoffice-core", "libreoffice-writer", "fcitx5-mozc", "mozc-data") || has(out, " vim") {
		t.Fatalf("plan: %d\n%s", code, out)
	}
	e.mustApply(sp)
	for _, n := range []string{"libreoffice-core", "libreoffice-writer", "fcitx5-mozc", "mozc-data"} {
		if e.apt.Has(n) {
			t.Errorf("%s not removed", n)
		}
	}
	if !e.apt.Has("vim") {
		t.Fatal("vim removed")
	}
	if out, _ := e.run("state", "list", "-s", sp); out != "" {
		t.Fatalf("removals are tracked in state:\n%s", out)
	}
	e.converged(sp)
}

func TestAccPinHoldAndDowngrade(t *testing.T) {
	e := newAcc(t)
	e.apt.Available["terraform"] = []string{"1.10.0-1", "1.9.8-1"}
	e.apt.Installed["terraform"] = &testsys.AptPkg{Version: "1.10.0-1"}
	pinned := "packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.9.*\"\n        hold: true\n"
	sp := e.spec(pinned)
	out, code := e.run("plan", "-s", sp)
	if code != 3 || !has(out, "downgrade", "1.9.8-1") {
		t.Fatalf("plan: %d\n%s", code, out)
	}
	out, code = e.run("apply", "-s", sp)
	if code != 3 || e.apt.Get("terraform").Version != "1.10.0-1" {
		t.Fatalf("auto-mode downgrade without --allow-downgrade: %d\n%s", code, out)
	}
	e.mustApply(sp, "--allow-downgrade")
	if p := e.apt.Get("terraform"); p.Version != "1.9.8-1" || !p.Held {
		t.Fatalf("after downgrade: %+v", p)
	}
	if out, _ := e.run("state", "show", "-s", sp, "packages.system:terraform"); !has(out, "pin: \"1.9.*\"", "held: true", "version: \"1.9.8-1\"") {
		t.Fatalf("state:\n%s", out)
	}
	e.converged(sp)
	sp = e.spec(strings.Replace(pinned, "        hold: true\n", "", 1))
	e.mustApply(sp)
	if e.apt.Get("terraform").Held {
		t.Fatal("hold kept after hold: true was dropped")
	}
	e.converged(sp)
}

func TestAccCollateral(t *testing.T) {
	setup := func(t *testing.T, settings string) (*acc, string) {
		e := newAcc(t)
		e.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", RDeps: []string{"foo"}}
		e.apt.Installed["foo"] = &testsys.AptPkg{Version: "1.0"}
		return e, e.spec(settings + "packages:\n  system:\n    remove:\n      - \"libfoo\"\n")
	}
	t.Run("allowed", func(t *testing.T) {
		e, sp := setup(t, "")
		out, code := e.run("plan", "-s", sp)
		if code != 3 || !has(out, "also removes: foo") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
		e.mustApply(sp, "--allow-collateral")
		if e.apt.Has("libfoo") || e.apt.Has("foo") {
			t.Fatal("--allow-collateral did not remove")
		}
	})
	t.Run("protected", func(t *testing.T) {
		e, sp := setup(t, "settings:\n  removal:\n    protected:\n      - \"fo*\"\n")
		if out, code := e.run("apply", "-s", sp, "--allow-collateral"); code != 3 || !e.apt.Has("foo") {
			t.Fatalf("protected collateral: %d\n%s", code, out)
		}
	})
	t.Run("max_collateral", func(t *testing.T) {
		e, sp := setup(t, "settings:\n  removal:\n    max_collateral: 0\n")
		e.interactive()
		if out, code := e.run("apply", "-s", sp); code != 3 || !e.apt.Has("foo") || has(out, "Continue?") {
			t.Fatalf("over max_collateral: %d\n%s", code, out)
		}
		e.mustApply(sp, "--allow-collateral", "-y")
		if e.apt.Has("foo") {
			t.Fatal("--allow-collateral did not lift max_collateral")
		}
	})
	t.Run("essential", func(t *testing.T) {
		e, sp := setup(t, "")
		e.apt.Installed["foo"].Essential = true
		if out, code := e.run("apply", "-s", sp, "--allow-collateral"); code != 3 || !e.apt.Has("foo") {
			t.Fatalf("essential collateral: %d\n%s", code, out)
		}
	})
}

func TestAccSavedPlanStaleWhenSystemMoved(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop"))
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", pf); code != 0 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	out, code := e.run("apply", pf)
	if code != 1 || !has(out, "stale") {
		t.Fatalf("saved plan after the system moved: %d\n%s", code, out)
	}
}

func TestAccLineageGuard(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop"))
	e.mustApply(sp)
	sp = e.spec(pkgs("htop", "vim"))
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", pf); code != 0 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	st := e.read("debian.state.yaml")
	re := regexp.MustCompile(`lineage: "[^"]+"`)
	if !re.MatchString(st) {
		t.Fatalf("no lineage in state:\n%s", st)
	}
	e.write("debian.state.yaml", re.ReplaceAllString(st, `lineage: "00000000-0000-4000-8000-000000000000"`))
	out, code := e.run("apply", pf)
	if code != 1 || !has(out, "lineage") || e.apt.Has("vim") {
		t.Fatalf("apply after lineage change: %d\n%s", code, out)
	}
}

func TestAccStateGuards(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop"))
	e.mustApply(sp)
	st := e.read("debian.state.yaml")
	e.facts.MachineID = "sha256:another"
	out, code := e.run("plan", "-s", sp)
	if code != 1 || !has(out, "machine") || !has(out, "layer") {
		t.Fatalf("machine-id guard: %d\n%s", code, out)
	}
	if out, code := e.run("apply", "-s", sp); code != 1 || e.read("debian.state.yaml") != st {
		t.Fatalf("apply on another machine: %d\n%s", code, out)
	}
	e.facts.MachineID = debian.MachineID
	e.write("debian.state.yaml", strings.Replace(st, "version: 1\n", "version: 99\n", 1))
	if out, code := e.run("plan", "-s", sp); code != 1 || !has(out, "99") {
		t.Fatalf("newer state version: %d\n%s", code, out)
	}
}

func TestAccStateFileIsNotASpec(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop"))
	e.mustApply(sp)
	if out, code := e.run("plan", "-s", filepath.Join(e.dir, "debian.state.yaml")); code != 1 || !has(out, "state") {
		t.Fatalf("state file as spec: %d\n%s", code, out)
	}
}

func TestAccNoopRunsKeepStateBytes(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop", "vim"))
	e.mustApply(sp)
	st := e.read("debian.state.yaml")
	e.mustApply(sp)
	e.run("plan", "-s", sp)
	e.run("check", "-s", sp)
	e.run("refresh", "-s", sp)
	if after := e.read("debian.state.yaml"); after != st {
		t.Fatalf("no-op runs rewrote the state:\n%s\n---\n%s", st, after)
	}
}

func TestAccRefreshChangesNothingOnTheSystem(t *testing.T) {
	e := newAcc(t)
	e.apt.Available["htop"] = []string{"3.3.0-1"}
	sp := e.spec(pkgs("htop"))
	e.mustApply(sp)
	if out, code := e.run("check", "-s", sp); code != 0 {
		t.Fatalf("check without drift: %d\n%s", code, out)
	}
	e.apt.Installed["htop"].Version = "3.4.0-1"
	e.apt.Installed["jq"] = &testsys.AptPkg{Version: "1.7-1"}
	sp = e.spec(pkgs("htop", "vim", "jq"))
	e.fake.Reset()
	out, code := e.run("refresh", "-s", sp)
	if code != 0 {
		t.Fatalf("refresh: %d\n%s", code, out)
	}
	if m := e.fake.Mutations(); len(m) != 0 || e.apt.Has("vim") {
		t.Fatalf("refresh changed the system: %v\n%s", m, out)
	}
	if out, _ := e.run("state", "show", "-s", sp, "packages.system:htop"); !has(out, "3.4.0-1") {
		t.Fatalf("refresh did not record the live version:\n%s", out)
	}
	if out, _ := e.run("state", "list", "-s", sp); has(out, "vim") {
		t.Fatalf("refresh recorded a resource that is not installed:\n%s", out)
	}
	e.apt.Uninstall("htop")
	if out, code := e.run("check", "-s", sp); code != 2 || !has(out, "htop") {
		t.Fatalf("check with drift: %d\n%s", code, out)
	}
}

func TestAccFailedDependencySkipsDependents(t *testing.T) {
	e := newAcc(t)
	e.apt.Unavailable["keyd"] = true
	sp := e.spec(keydChain)
	out, code := e.run("apply", "-s", sp)
	if code != 1 || !e.apt.Has("htop") || !has(out, "services:keyd skipped: dependency failed (packages.system:keyd)") {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if u, ok := e.lin.Unit("keyd"); ok && u.Active {
		t.Fatal("dependent service started")
	}
}

func TestAccInferredServiceAndGroupDependencies(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(keydChain + "users:\n  - name: \"tester\"\n    groups:\n      - \"keyd\"\n")
	out, code := e.run("graph", "-s", sp)
	if code != 0 || !regexp.MustCompile(`services:keyd\n(.*\n)*?.*packages.system:keyd .*infer`).MatchString(out) || !regexp.MustCompile(`users:tester/group/keyd\n.*packages.system:keyd .*infer`).MatchString(out) {
		t.Fatalf("graph: %d\n%s", code, out)
	}
	e.mustApply(sp)
	u, _ := e.lin.Unit("keyd")
	if !e.lin.MemberOf("tester", "keyd") || !u.Active || u.Enabled != "enabled" {
		t.Fatalf("keyd chain: member=%v unit=%+v", e.lin.MemberOf("tester", "keyd"), u)
	}
	e.converged(sp)
	sp = e.spec("users:\n  - name: \"tester\"\n    groups:\n      - \"libvirt\"\n")
	out, code = e.run("plan", "-s", sp)
	if code != 1 || !has(out, `group "libvirt" does not exist and nothing in the spec provides it`) {
		t.Fatalf("plan group without provider: %d\n%s", code, out)
	}
}

func TestAccRemovalThatBreaksKeptResourceIsBlocked(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(keydChain)
	e.mustApply(sp)
	sp = e.spec(pkgs("htop") + "services:\n  keyd:\n    enabled: true\n    running: true\n")
	if out, code := e.run("apply", "-s", sp); code == 0 || !e.apt.Has("keyd") {
		t.Fatalf("dropping keyd while services:keyd stays: %d\n%s", code, out)
	}
	sp = e.spec(pkgs("htop"))
	out, code := e.run("apply", "-s", sp, "packages.system:keyd")
	if code == 0 || !e.apt.Has("keyd") || !has(out, "services:keyd") {
		t.Fatalf("targeted removal with an unselected dependent: %d\n%s", code, out)
	}
	e.mustApply(sp, "packages.system:keyd", "services:keyd")
	if e.apt.Has("keyd") {
		t.Fatal("keyd not removed with its service selected")
	}
	e.converged(sp)
}

func TestAccFilesTakeoverAndRestore(t *testing.T) {
	e := newAcc(t)
	e.write("files/zshrc", "managed\n")
	e.write("~/.zshrc", "original\n")
	sp := e.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
	e.mustApply(sp)
	if e.read("~/.zshrc") != "managed\n" || e.read("~/.zshrc.msw-orig") != "original\n" {
		t.Fatalf("takeover: %q backup %q", e.read("~/.zshrc"), e.read("~/.zshrc.msw-orig"))
	}
	if out, _ := e.run("state", "show", "-s", sp, "files:~/.zshrc"); !has(out, "backup:", ".zshrc.msw-orig") {
		t.Fatalf("state:\n%s", out)
	}
	e.converged(sp)
	sp = e.spec("")
	e.mustApply(sp)
	if e.read("~/.zshrc") != "original\n" || e.read("~/.zshrc.msw-orig") != "<missing>" {
		t.Fatalf("restore: %q backup %q", e.read("~/.zshrc"), e.read("~/.zshrc.msw-orig"))
	}
}

func TestAccFilesConflict(t *testing.T) {
	setup := func(t *testing.T) (*acc, string) {
		e := newAcc(t)
		e.write("files/zshrc", "v1\n")
		sp := e.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
		e.mustApply(sp)
		e.write("~/.zshrc", "live edit\n")
		e.write("files/zshrc", "v2\n")
		return e, sp
	}
	t.Run("fail", func(t *testing.T) {
		e, sp := setup(t)
		out, code := e.run("plan", "-s", sp)
		if !has(out, "conflict") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
		out, code = e.run("apply", "-s", sp)
		if code == 0 || e.read("~/.zshrc") != "live edit\n" {
			t.Fatalf("default --on-conflict: %d\n%s", code, out)
		}
	})
	t.Run("keep", func(t *testing.T) {
		e, sp := setup(t)
		e.mustApply(sp, "--on-conflict", "keep")
		if e.read("~/.zshrc") != "live edit\n" || e.read("files/zshrc") != "v2\n" {
			t.Fatalf("keep: live %q source %q", e.read("~/.zshrc"), e.read("files/zshrc"))
		}
	})
	t.Run("overwrite", func(t *testing.T) {
		e, sp := setup(t)
		e.mustApply(sp, "--on-conflict", "overwrite")
		if e.read("~/.zshrc") != "v2\n" {
			t.Fatalf("overwrite: %q", e.read("~/.zshrc"))
		}
		e.converged(sp)
	})
	t.Run("invalid", func(t *testing.T) {
		e, sp := setup(t)
		if out, code := e.run("apply", "-s", sp, "--on-conflict", "merge"); code != 1 || e.read("~/.zshrc") != "live edit\n" {
			t.Fatalf("invalid --on-conflict: %d\n%s", code, out)
		}
	})
}

func TestAccSkipSourcesAndGlobTargets(t *testing.T) {
	e := newAcc(t)
	e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\nskip:\n  debian:\n    - \"services\"\n  laptop:\n    - \"packages\"\n")
	sp := e.spec("settings:\n  skip:\n    - \"dconf\"\n" + pkgs("htop", "hx", "keyd") + "services:\n  keyd:\n    enabled: true\n")
	out, code := e.run("plan", "-s", sp, "packages.system:h*")
	if code != 0 || !has(out, "skip: dconf (settings.skip", "skip: services (user config skip.debian", "+ htop", "+ hx") || has(out, "packages (user config", "+ keyd") {
		t.Fatalf("plan: %d\n%s", code, out)
	}
	e.mustApply(sp, "-x", "packages.system:hx", "packages.system:h*")
	if !e.apt.Has("htop") || e.apt.Has("hx") || e.apt.Has("keyd") {
		t.Fatalf("glob target with glob skip: htop=%v hx=%v keyd=%v", e.apt.Has("htop"), e.apt.Has("hx"), e.apt.Has("keyd"))
	}
}

func TestAccHoldWithoutVersion(t *testing.T) {
	e := newAcc(t)
	e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
	e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	sp := e.spec("packages:\n  system:\n    install:\n      - name: \"htop\"\n        hold: true\n")
	e.mustApply(sp)
	if p := e.apt.Get("htop"); !p.Held || p.Version != "3.3.0-1" {
		t.Fatalf("hold without version: %+v", p)
	}
	e.converged(sp)
	if out, code := e.run("update", "-s", sp); code != 0 || e.apt.Get("htop").Version != "3.3.0-1" {
		t.Fatalf("update moved a held package: %d\n%s", code, out)
	}
}

func TestAccRemovalOrderServiceBeforePackage(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(keydChain)
	e.mustApply(sp)
	e.fake.Reset()
	sp = e.spec(pkgs("htop"))
	e.mustApply(sp)
	cmds := strings.Join(e.fake.Mutations(), "\n")
	stop, rm := strings.Index(cmds, "systemctl"), strings.Index(cmds, "apt-get remove")
	if stop < 0 || rm < 0 || stop > rm || e.apt.Has("keyd") {
		t.Fatalf("removal order:\n%s", cmds)
	}
	e.converged(sp)
}

func secretsEnv(t *testing.T) (*acc, func(string)) {
	e := newAcc(t)
	isolateAge(t, e.env)
	id := newAgeKey(t)
	t.Setenv("SOPS_AGE_KEY", id.String())
	e.write(".sops.yaml", sopsRules(id.Recipient().String()))
	return e, func(v string) {
		encryptLayer(t, filepath.Join(e.dir, "layers", "secrets.sops.yaml"), "---\nkind: \"layer\"\nversion: 1\nsecrets:\n  token: \""+v+"\"\n")
	}
}

const netrcSpec = "include:\n  - \"layers/secrets.sops.yaml\"\nfiles:\n  user:\n    files/netrc.tmpl:\n      dest: \"~/.netrc\"\n      method: \"template\"\n"

func TestAccSensitiveValuesStayHidden(t *testing.T) {
	const s1, s2, s3 = "s3cret-one-4f1c", "s3cret-two-9b2d", "s3cret-live-77aa"
	e, setSecret := secretsEnv(t)
	setSecret(s1)
	e.write("files/netrc.tmpl", "password {{ secret \"token\" }}\n")
	sp := e.spec(netrcSpec)
	var outs []string
	collect := func(args ...string) string {
		t.Helper()
		out, code := e.run(args...)
		if code == 1 {
			t.Fatalf("%v: exit %d\n%s", args, code, out)
		}
		outs = append(outs, out)
		return out
	}
	collect("apply", "-s", sp, "-vv")
	if e.read("~/.netrc") != "password "+s1+"\n" {
		t.Fatalf("netrc = %q", e.read("~/.netrc"))
	}
	setSecret(s2)
	if out := collect("plan", "-s", sp); !has(out, "sensitive") {
		t.Fatalf("plan for a changed secret:\n%s", out)
	}
	e.write("~/.netrc", "password "+s3+"\n")
	collect("plan", "-s", sp, "--output", "json")
	collect("plan", "-s", sp, "--out", filepath.Join(e.dir, "saved.yaml"))
	collect("check", "-s", sp)
	collect("files", "diff", "-s", sp, "~/.netrc")
	collect("state", "show", "-s", sp, "files:~/.netrc")
	collect("state", "export", "-s", sp)
	collect("graph", "-s", sp)
	collect("render", "-s", sp, "--explain")
	collect("apply", "-s", sp, "-vv", "--on-conflict", "overwrite", "--output", "json")
	for i, o := range outs {
		for _, s := range []string{s1, s2, s3} {
			if strings.Contains(o, s) {
				t.Errorf("output %d leaks %s:\n%s", i, s, o)
			}
		}
	}
	err := filepath.WalkDir(e.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == filepath.Join(e.home, ".netrc") {
			return err
		}
		b, _ := os.ReadFile(p)
		for _, s := range []string{s1, s2, s3} {
			if strings.Contains(string(b), s) {
				t.Errorf("%s contains %s", p, s)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := e.run("files", "diff", "-s", sp, "~/.netrc", "--show-sensitive"); !has(out, s2) {
		e.write("~/.netrc", "password other\n")
		out, _ = e.run("files", "diff", "-s", sp, "~/.netrc", "--show-sensitive")
		if !has(out, s2) {
			t.Fatalf("--show-sensitive hides the value:\n%s", out)
		}
	}
}

func TestAccSecretInForbiddenField(t *testing.T) {
	const s = "s3cret-argv-1c2d"
	e, setSecret := secretsEnv(t)
	setSecret(s)
	for _, body := range []string{
		pkgs("${secret.token}"),
		"system:\n  hostname: \"${secret.token}\"\n",
		"services:\n  keyd:\n    enabled: true\n    package: \"${secret.token}\"\n",
	} {
		sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\n" + body)
		out, code := e.run("validate", "-s", sp)
		if code != 1 || !has(out, "sensitive") || has(out, s) {
			t.Errorf("validate %q: %d\n%s", body, code, out)
		}
	}
}

func TestAccMissingKeyAndSkipSensitive(t *testing.T) {
	e, setSecret := secretsEnv(t)
	setSecret("s3cret-nokey-5e6f")
	e.write("files/netrc.tmpl", "password {{ secret \"token\" }}\n")
	sp := e.spec(netrcSpec + pkgs("htop"))
	t.Setenv("SOPS_AGE_KEY", "")
	out, code := e.run("apply", "-s", sp)
	if code == 0 || e.read("~/.netrc") != "<missing>" {
		t.Fatalf("apply without a key: %d\n%s", code, out)
	}
	out = e.mustApply(sp, "--skip-sensitive")
	if !e.apt.Has("htop") || e.read("~/.netrc") != "<missing>" {
		t.Fatalf("--skip-sensitive: htop=%v netrc=%q\n%s", e.apt.Has("htop"), e.read("~/.netrc"), out)
	}
}

func TestAccDowngradePromptsInteractively(t *testing.T) {
	e := newAcc(t)
	e.apt.Available["terraform"] = []string{"1.10.0-1", "1.9.8-1"}
	e.apt.Installed["terraform"] = &testsys.AptPkg{Version: "1.10.0-1"}
	sp := e.spec("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.9.*\"\n")
	e.interactive()
	out, code := e.runIn("y\nn\n", "apply", "-s", sp)
	if code != 0 || !has(out, "Downgrade packages.system:terraform") || e.apt.Get("terraform").Version != "1.10.0-1" {
		t.Fatalf("declined downgrade: %d\n%s", code, out)
	}
	out, code = e.runIn("y\ny\n", "apply", "-s", sp)
	if code != 0 || e.apt.Get("terraform").Version != "1.9.8-1" {
		t.Fatalf("confirmed downgrade: %d\n%s", code, out)
	}
}

func TestAccSavedPlanWithCollateral(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", RDeps: []string{"foo"}}
	e.apt.Installed["foo"] = &testsys.AptPkg{Version: "1.0"}
	sp := e.spec("packages:\n  system:\n    remove:\n      - \"libfoo\"\n")
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--out", pf); code != 3 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	if out, code := e.run("apply", pf); code != 3 || !e.apt.Has("libfoo") {
		t.Fatalf("apply saved plan with collateral: %d\n%s", code, out)
	}
	if out, code := e.run("apply", pf, "--allow-collateral"); code != 0 || e.apt.Has("foo") {
		t.Fatalf("apply saved plan --allow-collateral: %d\n%s", code, out)
	}
}

func TestAccDestroyRestoresBackups(t *testing.T) {
	e := newAcc(t)
	e.write("files/zshrc", "managed\n")
	e.write("~/.zshrc", "original\n")
	e.apt.Installed["vim"] = &testsys.AptPkg{Version: "2:9.1-1"}
	sp := e.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n" + pkgs("htop", "vim"))
	e.mustApply(sp)
	out, code := e.run("destroy", "-s", sp, "-y", "--confirm", "debian")
	if code != 0 || e.read("~/.zshrc") != "original\n" || e.apt.Has("htop") || e.apt.Has("vim") {
		t.Fatalf("destroy: %d zshrc=%q\n%s", code, e.read("~/.zshrc"), out)
	}
}

func TestAccStateBackupsRoll(t *testing.T) {
	e := newAcc(t)
	names := []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8"}
	for i := range names {
		e.mustApply(e.spec(pkgs(names[:i+1]...)))
	}
	backups, _ := filepath.Glob(filepath.Join(e.dir, "state", "msw", "backups", "*"))
	if len(backups) != 5 {
		t.Fatalf("backups: %v", backups)
	}
}

func TestAccValidateRejects(t *testing.T) {
	e := newAcc(t)
	for _, c := range []struct{ body, want string }{
		{"packages:\n  system:\n    install:\n      - name: \"htop\"\n        hold: yes\n", "true or false"},
		{"packages:\n  brew:\n    install:\n      - name: \"postgresql\"\n        version: \"16.1\"\n", "postgresql@"},
		{"packages:\n  flatpak:\n    install:\n      - name: \"org.gnome.Calculator\"\n        version: \"46\"\n", "branch"},
		{"packages:\n  system:\n    install:\n      - name: \"terraform\"\n        repo: \"hashicorp\"\n", "hashicorp"},
		{"packagez:\n  system: {}\n", "packagez"},
		{"match:\n  os: \"darwin\"\n", "match"},
	} {
		out, code := e.run("validate", "-s", e.spec(c.body))
		if code != 1 || !has(out, c.want) {
			t.Errorf("validate %q: %d\n%s", c.body, code, out)
		}
	}
}

func TestAccVarFlagWins(t *testing.T) {
	e := newAcc(t)
	sp := e.spec("vars:\n  editor: \"vim\"\n" + pkgs("${editor}"))
	if out, code := e.run("plan", "-s", sp, "--var", "editor=nano"); code != 0 || !has(out, "+ nano") || has(out, "vim") {
		t.Fatalf("--var: %d\n%s", code, out)
	}
}

func TestAccExclusiveRemovesOnlyUnlistedTopLevelPackages(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	e.apt.Installed["vim"] = &testsys.AptPkg{Version: "2:9.1-1"}
	e.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", Auto: true}
	e.apt.Installed["libbar"] = &testsys.AptPkg{Version: "1.0", Auto: true, RDeps: []string{"htop"}}
	e.apt.Installed["base-files"] = &testsys.AptPkg{Version: "13.5", Priority: "required", Essential: true}
	sp := e.spec("packages:\n  system:\n    exclusive: true\n    install:\n      - \"htop\"\n")
	out, code := e.run("apply", "-s", sp, "--allow-collateral")
	if code != 0 || e.apt.Has("vim") {
		t.Fatalf("exclusive did not remove the unlisted top-level package: %d\n%s", code, out)
	}
	for _, n := range []string{"htop", "libfoo", "libbar", "base-files"} {
		if !e.apt.Has(n) {
			t.Errorf("exclusive removed %s", n)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
}

func TestAccCollateralNeverTakesDesiredPackages(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	e.apt.Installed["libbar"] = &testsys.AptPkg{Version: "1.0", Auto: true, RDeps: []string{"htop"}}
	sp := e.spec(pkgs("htop") + "    remove:\n      - \"libbar\"\n")
	out, code := e.run("apply", "-s", sp, "--allow-collateral")
	if code != 3 || !e.apt.Has("htop") {
		t.Fatalf("removal took a package the spec installs: %d htop=%v\n%s", code, e.apt.Has("htop"), out)
	}
}

func TestAccRemoveGlobSparesProtectedAndEssential(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["gnome-core"] = &testsys.AptPkg{Version: "1"}
	e.apt.Installed["gnome-tour"] = &testsys.AptPkg{Version: "1"}
	e.apt.Installed["gnome-base"] = &testsys.AptPkg{Version: "1", Priority: "required", Essential: true}
	sp := e.spec("settings:\n  removal:\n    protected:\n      - \"gnome-core\"\npackages:\n  system:\n    remove:\n      - \"gnome-*\"\n")
	out, _ := e.run("apply", "-s", sp)
	if !e.apt.Has("gnome-core") || !e.apt.Has("gnome-base") {
		t.Fatalf("remove: glob removed protected or essential packages: gnome-core=%v gnome-base=%v\n%s", e.apt.Has("gnome-core"), e.apt.Has("gnome-base"), out)
	}
}

func TestAccStateFlagAndStateSelectors(t *testing.T) {
	e := newAcc(t)
	alt := filepath.Join(e.dir, "elsewhere", "box.state.yaml")
	sp := e.spec(keydChain)
	e.mustApply(sp, "--state", alt)
	if e.read("debian.state.yaml") != "<missing>" || e.read("elsewhere/box.state.yaml") == "<missing>" {
		t.Fatal("--state did not redirect the state file")
	}
	out, _ := e.run("state", "list", "-s", sp, "--state", alt, "services")
	if out != "services:keyd\n" {
		t.Fatalf("state list services:\n%s", out)
	}
	if out, code := e.run("plan", "-s", sp, "--state", alt, "--detailed-exitcode"); code != 0 {
		t.Fatalf("plan with --state: %d\n%s", code, out)
	}
}

func TestAccRenderDecryptWithoutKeyFails(t *testing.T) {
	e, setSecret := secretsEnv(t)
	setSecret("s3cret-render-8a9b")
	sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\n")
	t.Setenv("SOPS_AGE_KEY", "")
	out, code := e.run("render", "-s", sp, "--decrypt")
	if code != 1 || has(out, "ENC[") || !has(out, "hint: set SOPS_AGE_KEY_FILE") {
		t.Fatalf("render --decrypt without a key: %d\n%s", code, out)
	}
}
