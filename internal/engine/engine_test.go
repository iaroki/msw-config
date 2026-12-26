package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/modules/pkgsystem"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

var debian = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Hostname: "debian", User: "tester", Home: "/home/tester", SystemPM: "apt", MachineID: "sha256:m"}

type harness struct {
	t     *testing.T
	dir   string
	apt   *testsys.Apt
	fake  *runner.Fake
	store *state.Store
	opts  engine.Options
	mopts modules.Options
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, dir: t.TempDir(), apt: testsys.NewApt(), fake: &runner.Fake{}}
	h.apt.Wire(h.fake)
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
	rt := &modules.Runtime{Facts: debian, Spec: s, Config: &cfg.Config, Run: h.fake, State: st, Opts: h.mopts}
	return &engine.Engine{RT: rt, Modules: []modules.Module{pkgsystem.New()}, State: st, Opts: h.opts}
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

func (h *harness) apply() *engine.Plan {
	h.t.Helper()
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := rep.Err(); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func summary(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		s := string(c.Action) + " " + c.Addr.String()
		if c.Blocked != "" {
			s += " [blocked]"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

func TestVimAddReapplyRemove(t *testing.T) {
	h := newHarness(t)
	h.apt.Installed["curl"] = &testsys.AptPkg{Version: "8.0", Auto: true}
	h.spec("packages:\n  system:\n    install:\n      - \"vim\"\n      - \"curl\"\n")
	p := h.apply()
	if got := summary(p); got != "adopt packages.system:curl; create packages.system:vim" {
		t.Fatalf("first plan: %s", got)
	}
	if !h.apt.Has("vim") || h.apt.Get("curl").Auto {
		t.Fatal("vim not installed or curl still auto")
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p2))
	}
	h.spec("packages:\n  system:\n    install:\n      - \"curl\"\n")
	h.mopts.AllowCollateral = true
	p = h.apply()
	if got := summary(p); got != "delete packages.system:vim" {
		t.Fatalf("remove plan: %s", got)
	}
	if h.apt.Has("vim") {
		t.Fatal("vim still installed")
	}
	st, _ := h.store.Load("debian.yaml")
	if _, ok := st.Get(resource.Addr("packages.system", "vim")); ok {
		t.Fatal("vim still in state")
	}
	if a, _ := st.Get(resource.Addr("packages.system", "curl")); a.String("origin") != "adopted" {
		t.Fatalf("curl origin: %v", a)
	}
}

func TestPinAndHold(t *testing.T) {
	h := newHarness(t)
	h.apt.Available["terraform"] = []string{"1.10.0-1", "1.9.8-1", "1.9.7-1"}
	h.spec("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.9.*\"\n        hold: true\n")
	h.apply()
	if p := h.apt.Get("terraform"); p.Version != "1.9.8-1" || !p.Held {
		t.Fatalf("terraform: %+v", p)
	}
	if !contains(h.fake.Commands(), "sudo apt-get install -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold terraform=1.9.8-1") {
		t.Fatalf("argv: %v", h.fake.Commands())
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
	// Live drift away from the pin converges back.
	h.apt.Installed["terraform"].Version = "1.10.0-1"
	h.apt.Installed["terraform"].Held = false
	h.mopts.AllowDowngrade = true
	h.apply()
	if p := h.apt.Get("terraform"); p.Version != "1.9.8-1" || !p.Held {
		t.Fatalf("terraform after drift: %+v", p)
	}
}

func TestTargetingAndSkip(t *testing.T) {
	h := newHarness(t)
	h.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"vim\"\n")
	h.opts.Targets = resource.Selectors{resource.MustSelector("packages.system:htop")}
	h.apply()
	if !h.apt.Has("htop") || h.apt.Has("vim") {
		t.Fatal("targeted apply touched more than htop")
	}
	h.opts = engine.Options{Skips: resource.Selectors{resource.MustSelector("packages.system")}}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("skip still plans: %s", summary(p))
	}
	h.spec("packages:\n  system:\n    install: []\n")
	h.apply()
	if !h.apt.Has("htop") {
		t.Fatal("skip uninstalled a package")
	}
	st, _ := h.store.Load("debian.yaml")
	if _, ok := st.Get(resource.Addr("packages.system", "htop")); !ok {
		t.Fatal("skip changed state")
	}
}

func TestProtectedCollateralBlocked(t *testing.T) {
	h := newHarness(t)
	h.apt.Installed["evolution"] = &testsys.AptPkg{Version: "1", RDeps: []string{"gnome-core"}}
	h.apt.Installed["gnome-core"] = &testsys.AptPkg{Version: "1"}
	h.spec("settings:\n  removal:\n    protected:\n      - \"gnome-core\"\npackages:\n  system:\n    remove:\n      - \"evolution\"\n")
	e := h.engine()
	cfg, _ := config.Resolve([]config.Source{{Scope: config.ScopeSpec, Name: "spec", Tree: e.RT.Spec.Settings}}, func(string) string { return "" }, nil, nil)
	e.RT.Config = &cfg.Config
	e.RT.Opts.AllowCollateral = true
	p, err := e.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := summary(p); got != "remove packages.system:evolution [blocked]" {
		t.Fatalf("plan: %s", got)
	}
	if _, err := e.Apply(context.Background(), p, h.store, nil, nil); err == nil || !strings.Contains(err.Error(), "gnome-core is protected") {
		t.Fatalf("apply: %v", err)
	}
	if !h.apt.Has("evolution") {
		t.Fatal("blocked removal ran")
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
