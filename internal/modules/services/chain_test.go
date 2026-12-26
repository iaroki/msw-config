package services_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/modules/pkgsystem"
	"msw/internal/modules/services"
	"msw/internal/modules/system"
	"msw/internal/modules/users"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

var debian = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Hostname: "debian", User: "tester", Home: "/home/tester", SystemPM: "apt", MachineID: "sha256:m", Systemd: true}

type harness struct {
	t     *testing.T
	dir   string
	apt   *testsys.Apt
	lin   *testsys.Linux
	fake  *runner.Fake
	store *state.Store
	opts  engine.Options
	mopts modules.Options
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	lin, err := testsys.NewLinux(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, dir: t.TempDir(), apt: testsys.NewApt(), lin: lin, fake: &runner.Fake{}}
	h.apt.Wire(h.fake)
	lin.Wire(h.fake)
	lin.Installed = h.apt.Has
	lin.Provides["keyd"] = testsys.Provides{Groups: []string{"keyd"}, Units: []string{"keyd"}}
	lin.Provides["libvirt-daemon-system"] = testsys.Provides{Groups: []string{"libvirt"}, Units: []string{"libvirtd"}}
	lin.Provides["zsh"] = testsys.Provides{Shells: []string{"/usr/bin/zsh"}}
	h.store = &state.Store{Path: filepath.Join(h.dir, "debian.state.yaml")}
	return h
}

func (h *harness) spec(body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "debian.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) engine() *engine.Engine {
	h.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(h.dir, "debian.yaml"), spec.Options{Facts: debian})
	if err != nil {
		h.t.Fatal(err)
	}
	cfg, err := config.Resolve(nil, func(string) string { return "" }, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	st, err := h.store.Load("debian.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	sys, usr := system.New(), users.New()
	sys.Root, usr.Root = h.lin.Root, h.lin.Root
	rt := &modules.Runtime{Facts: debian, Spec: s, Config: &cfg.Config, Run: h.lin.Runner(h.fake), State: st, Opts: h.mopts}
	svc := services.New()
	svc.Settle = 0
	mods := []modules.Module{sys, pkgsystem.New(), usr, svc}
	return &engine.Engine{RT: rt, Modules: mods, State: st, Opts: h.opts}
}

func (h *harness) plan() (*engine.Engine, *engine.Plan) {
	h.t.Helper()
	e := h.engine()
	p, err := e.Plan(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return e, p
}

func (h *harness) planErr() error {
	h.t.Helper()
	_, err := h.engine().Plan(context.Background())
	if err == nil {
		h.t.Fatal("plan succeeded")
	}
	return err
}

func (h *harness) apply() (*engine.Plan, *engine.Report) {
	h.t.Helper()
	e, p := h.plan()
	h.fake.Reset()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := rep.Err(); err != nil {
		h.t.Fatal(err)
	}
	return p, rep
}

func (h *harness) state() *state.State {
	h.t.Helper()
	st, err := h.store.Load("debian.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func summary(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		s := string(c.Action) + " " + c.Addr.String()
		if c.Blocked != "" {
			s += " [blocked]"
		}
		if len(c.Deferred) > 0 {
			s += " [deferred]"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

func indexOf(cmds []string, prefix string) int {
	return slices.IndexFunc(cmds, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

const keydSpec = `packages:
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
    running: true
`

func TestKeydChainOneRun(t *testing.T) {
	h := newHarness(t)
	h.spec(keydSpec)
	p, rep := h.apply()
	want := "create packages.system:keyd; create users:tester/group/keyd [deferred]; create services:keyd [deferred]"
	if got := summary(p); got != want {
		t.Fatalf("plan:\n got %s\nwant %s", got, want)
	}
	if len(p.Waves) != 2 || p.Waves[0][0] != resource.Addr("packages.system", "keyd") {
		t.Fatalf("waves: %v", p.Waves)
	}
	muts := h.fake.Mutations()
	install := indexOf(muts, "sudo apt-get install")
	usermod := indexOf(muts, "sudo usermod -aG keyd tester")
	enable := indexOf(muts, "sudo systemctl enable --now keyd")
	if install < 0 || usermod < install || enable < usermod {
		t.Fatalf("order: %v", muts)
	}
	if !h.lin.MemberOf("tester", "keyd") {
		t.Fatal("tester not in keyd")
	}
	if u, ok := h.lin.Unit("keyd"); !ok || u.Enabled != "enabled" || !u.Active {
		t.Fatalf("keyd unit: %+v %v", u, ok)
	}
	if !slices.Contains(rep.Notices, "group membership changed for tester; log out and back in for it to take effect") {
		t.Fatalf("notices: %v", rep.Notices)
	}
	st := h.state()
	svc, _ := st.Get(resource.Addr("services", "keyd"))
	prev := svc.Map("previous")
	if !svc.Bool("enabled") || !svc.Bool("running") || prev == nil || prev.Bool("enabled") || prev.Bool("running") || svc.String("package") != "keyd" {
		t.Fatalf("service state: %v", svc)
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("re-plan: %s", summary(p2))
	}
}

func TestTargetPullsInPackage(t *testing.T) {
	h := newHarness(t)
	h.spec(keydSpec)
	h.opts.Targets = resource.Selectors{resource.MustSelector("services:keyd")}
	p, _ := h.apply()
	if got := summary(p); got != "create packages.system:keyd; create services:keyd [deferred]" {
		t.Fatalf("plan: %s", got)
	}
	if !p.ByAddr[resource.Addr("packages.system", "keyd")].Dependency {
		t.Fatal("package not marked as a dependency")
	}
	if u, ok := h.lin.Unit("keyd"); !ok || !u.Active {
		t.Fatal("keyd not running")
	}
	if h.lin.MemberOf("tester", "keyd") {
		t.Fatal("unselected group membership changed")
	}
}

func TestGroupWithoutProvider(t *testing.T) {
	h := newHarness(t)
	h.spec("users:\n  - name: \"tester\"\n    groups:\n      - \"libvirt\"\n")
	err := h.planErr()
	for _, want := range []string{
		`users:tester/group/libvirt: group "libvirt" does not exist and nothing in the spec provides it.`,
		`Add requires: "packages.system:libvirt-daemon-system".`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
	h.spec(`packages:
  system:
    install:
      - "libvirt-daemon-system"
users:
  - name: "tester"
    groups:
      - name: "libvirt"
        requires:
          - "packages.system:libvirt-daemon-system"
services:
  libvirtd:
    enabled: true
    package: "libvirt-daemon-system"
`)
	p, _ := h.apply()
	if got := summary(p); got != "create packages.system:libvirt-daemon-system; create users:tester/group/libvirt [deferred]; create services:libvirtd [deferred]" {
		t.Fatalf("plan: %s", got)
	}
	if !h.lin.MemberOf("tester", "libvirt") {
		t.Fatal("tester not in libvirt")
	}
	if u, _ := h.lin.Unit("libvirtd"); u.Enabled != "enabled" || u.Active {
		t.Fatalf("libvirtd: %+v", u)
	}
}

func TestUnitWithoutProvider(t *testing.T) {
	h := newHarness(t)
	h.spec("services:\n  foo:\n    enabled: true\n")
	err := h.planErr()
	if !strings.Contains(err.Error(), `services:foo: unit "foo" does not exist and nothing in the spec provides it.`) {
		t.Fatalf("error: %v", err)
	}
}

func TestSkippedUnsatisfiedDependency(t *testing.T) {
	h := newHarness(t)
	h.spec(keydSpec)
	h.opts.Skips = resource.Selectors{resource.MustSelector("packages.system")}
	err := h.planErr()
	var perr *engine.PlanError
	if !errors.As(err, &perr) || !strings.Contains(err.Error(), "services:keyd requires packages.system:keyd, which is skipped and not installed") {
		t.Fatalf("error: %v", err)
	}
}

func TestRemovalRestoresPreviousState(t *testing.T) {
	h := newHarness(t)
	h.spec(keydSpec)
	h.apply()
	h.spec("packages:\n  system:\n    install:\n      - \"keyd\"\n")
	p, _ := h.apply()
	if got := summary(p); got != "forget users:tester/group/keyd; delete services:keyd" {
		t.Fatalf("plan: %s", got)
	}
	if c := p.ByAddr[resource.Addr("services", "keyd")]; c.Label != "disable+stop" {
		t.Fatalf("label: %s", c.Label)
	}
	if u, _ := h.lin.Unit("keyd"); u.Enabled != "disabled" || u.Active {
		t.Fatalf("keyd not restored: %+v", u)
	}
	if !h.lin.MemberOf("tester", "keyd") {
		t.Fatal("dropped group membership was removed")
	}
	st := h.state()
	for _, a := range []resource.Address{resource.Addr("services", "keyd"), resource.Addr("users", "tester/group/keyd")} {
		if _, ok := st.Get(a); ok {
			t.Fatalf("%s still in state", a)
		}
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("re-plan: %s", summary(p2))
	}
}

func TestPackageRemovalBlockedByService(t *testing.T) {
	h := newHarness(t)
	h.spec(keydSpec)
	h.apply()
	h.spec("services:\n  keyd:\n    enabled: true\n    running: true\n")
	h.mopts.AllowCollateral = true
	_, p := h.plan()
	c := p.ByAddr[resource.Addr("packages.system", "keyd")]
	if c == nil || c.Blocked != "required by services:keyd, which stays" {
		t.Fatalf("plan: %s", summary(p))
	}
}

func TestServiceAndPackageRemovedInOrder(t *testing.T) {
	h := newHarness(t)
	h.spec(keydSpec)
	h.apply()
	h.spec("users:\n  - name: \"tester\"\n    groups:\n      - \"keyd\"\n")
	if _, p := h.plan(); !strings.Contains(summary(p), "packages.system:keyd [blocked]") {
		t.Fatalf("removing the package of a kept group: %s", summary(p))
	}
	h.spec("users:\n  - name: \"tester\"\n")
	h.mopts.AllowCollateral = true
	p, _ := h.apply()
	if got := summary(p); got != "delete packages.system:keyd; forget users:tester/group/keyd; delete services:keyd" {
		t.Fatalf("plan: %s", got)
	}
	muts := h.fake.Mutations()
	stop := indexOf(muts, "sudo systemctl disable --now keyd")
	remove := indexOf(muts, "sudo apt-get remove")
	if stop < 0 || remove < stop {
		t.Fatalf("order: %v", muts)
	}
	if h.apt.Has("keyd") {
		t.Fatal("keyd still installed")
	}
}

func TestShellFromPackage(t *testing.T) {
	h := newHarness(t)
	h.spec("packages:\n  system:\n    install:\n      - \"zsh\"\nusers:\n  - name: \"tester\"\n    shell: \"/usr/bin/zsh\"\n")
	p, _ := h.apply()
	if got := summary(p); got != "create packages.system:zsh; update users:tester/shell [deferred]" {
		t.Fatalf("plan: %s", got)
	}
	if h.lin.Shell("tester") != "/usr/bin/zsh" {
		t.Fatalf("shell: %s", h.lin.Shell("tester"))
	}
	if a, _ := h.state().Get(resource.Addr("users", "tester/shell")); a.String("previous") != "/bin/bash" || a.String("value") != "/usr/bin/zsh" {
		t.Fatalf("shell state: %v", a)
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("re-plan: %s", summary(p2))
	}
	h.spec("users:\n  - name: \"tester\"\n")
	h.mopts.AllowCollateral = true
	p, _ = h.apply()
	if got := summary(p); got != "delete packages.system:zsh; delete users:tester/shell" {
		t.Fatalf("removal plan: %s", got)
	}
	muts := h.fake.Mutations()
	if restore, remove := indexOf(muts, "sudo usermod -s /bin/bash tester"), indexOf(muts, "sudo apt-get remove"); restore < 0 || remove < restore {
		t.Fatalf("order: %v", muts)
	}
	if h.lin.Shell("tester") != "/bin/bash" {
		t.Fatalf("shell not restored: %s", h.lin.Shell("tester"))
	}
}

func TestStartedUnitThatExitsFails(t *testing.T) {
	for _, tc := range []struct {
		name, body, cmd, want string
		unit                  testsys.Unit
	}{
		{"start", "running: true", "start", "crashy did not stay running: failed; see journalctl -u crashy", testsys.Unit{Enabled: "enabled", Crash: true}},
		{"enable now", "enabled: true\n    running: true", "enable --now", "crashy did not stay running: failed; see journalctl -u crashy", testsys.Unit{Enabled: "disabled", Crash: true}},
		{"restart loop", "running: true", "start", "crashy did not stay running: activating (auto-restart)", testsys.Unit{Enabled: "enabled", Crash: true, Restart: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			u := tc.unit
			h.lin.Units["crashy.service"] = &u
			h.spec("services:\n  crashy:\n    " + tc.body + "\n")
			e, p := h.plan()
			h.fake.Reset()
			rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := rep.Err(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("apply error: %v", err)
			}
			if muts := h.fake.Mutations(); len(muts) != 1 || muts[0] != "sudo systemctl "+tc.cmd+" crashy" {
				t.Fatalf("mutations: %v", muts)
			}
			a, ok := h.state().Get(resource.Addr("services", "crashy"))
			if !ok || a.Map("previous").Bool("running") || a.Map("previous").Bool("enabled") != (tc.unit.Enabled == "enabled") {
				t.Fatalf("failed unit state: %v %v", a, ok)
			}
			if _, known := a["running"]; known {
				t.Fatalf("failed unit recorded as running: %v", a)
			}
		})
	}
}

func TestFailedEnableIsRestoredOnRemoval(t *testing.T) {
	h := newHarness(t)
	h.lin.Units["crashy.service"] = &testsys.Unit{Enabled: "disabled", Crash: true}
	h.spec("services:\n  crashy:\n    enabled: true\n    running: true\n")
	e, p := h.plan()
	if rep, err := e.Apply(context.Background(), p, h.store, nil, nil); err != nil || rep.Failed != 1 {
		t.Fatalf("apply: %v %+v", err, rep)
	}
	if u, _ := h.lin.Unit("crashy"); u.Enabled != "enabled" {
		t.Fatalf("unit: %+v", u)
	}
	_, p = h.plan()
	if c := p.ByAddr[resource.Addr("services", "crashy")]; c.Action != resource.Update || c.Label != "start" || c.Drift {
		t.Fatalf("retry: %+v", c)
	}
	h.spec("")
	p, _ = h.apply()
	if c := p.ByAddr[resource.Addr("services", "crashy")]; c.Action != resource.Delete || c.Label != "disable" {
		t.Fatalf("removal: %+v", c)
	}
	if u, _ := h.lin.Unit("crashy"); u.Enabled != "disabled" {
		t.Fatalf("unit not restored: %+v", u)
	}
	if _, ok := h.state().Get(resource.Addr("services", "crashy")); ok {
		t.Fatal("restored unit still in state")
	}
}

func TestUserBusErrorIsNotAMissingUnit(t *testing.T) {
	h := newHarness(t)
	h.fake.Fail("systemctl --user", 1, "Failed to connect to bus: No medium found\n")
	h.spec("services:\n  syncthing:\n    scope: \"user\"\n    running: true\n")
	if err := h.planErr(); !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Fatalf("error: %v", err)
	}
}
