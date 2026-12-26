package dconf_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/modules/dconf"
	"msw/internal/modules/pkgsystem"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

const bus = "unix:path=/run/user/1000/bus"

var gnome = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Desktop: "gnome", Hostname: "debian", User: "tester", UID: 1000, Home: "/home/tester", SystemPM: "apt", SessionBus: bus, MachineID: "sha256:m"}

type harness struct {
	t      *testing.T
	dir    string
	extDir string
	apt    *testsys.Apt
	dconf  *testsys.Dconf
	fake   *runner.Fake
	store  *state.Store
	mopts  modules.Options
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, dir: t.TempDir(), apt: testsys.NewApt(), dconf: testsys.NewDconf(), fake: &runner.Fake{Strict: true}}
	h.extDir = filepath.Join(h.dir, "ext-schemas")
	h.apt.Wire(h.fake)
	h.dconf.Wire(h.fake)
	h.dconf.Env = "DBUS_SESSION_BUS_ADDRESS=" + bus
	h.fake.OnFunc("apt-get install", h.aptInstall)
	h.store = &state.Store{Path: filepath.Join(h.dir, "debian.state.yaml")}
	return h
}

// aptInstall installs packages; an extension package brings its GSettings schema, as the real package does.
func (h *harness) aptInstall(c runner.Cmd) (runner.Output, error) {
	for _, a := range c.Argv[2:] {
		if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "Dpkg::") {
			continue
		}
		name, _, _ := strings.Cut(a, "=")
		h.apt.Installed[name] = &testsys.AptPkg{Version: "1.0-1"}
		ext, ok := strings.CutPrefix(name, "gnome-shell-extension-")
		if !ok {
			continue
		}
		file := "org.gnome.shell.extensions." + ext + ".gschema.xml"
		data, err := os.ReadFile(filepath.Join("testdata", "ext", file))
		if err != nil {
			continue
		}
		if err := os.MkdirAll(h.extDir, 0o755); err != nil {
			return runner.Output{}, err
		}
		if err := os.WriteFile(filepath.Join(h.extDir, file), data, 0o644); err != nil {
			return runner.Output{}, err
		}
	}
	return runner.Output{}, nil
}

func (h *harness) spec(body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "debian.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) engine() *engine.Engine {
	h.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(h.dir, "debian.yaml"), spec.Options{Facts: gnome})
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
	dm := dconf.New()
	dm.SchemaDirs = func(string) []string { return []string{filepath.Join("testdata", "schemas"), h.extDir} }
	dm.LookPath = func(string) (string, error) { return "dconf", nil }
	dm.Getenv = func(string) string { return "" }
	rt := &modules.Runtime{Facts: gnome, Spec: s, Config: &cfg.Config, Run: h.fake, State: st, Opts: h.mopts}
	return &engine.Engine{RT: rt, Modules: []modules.Module{pkgsystem.New(), dm}, State: st}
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

func (h *harness) value(key string) string {
	h.t.Helper()
	v, ok := h.dconf.Get(key)
	if !ok {
		h.t.Fatalf("%s is not set", key)
	}
	return v
}

func (h *harness) stateOf(addr resource.Address) (resource.Attrs, bool) {
	h.t.Helper()
	st, err := h.store.Load("debian.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	return st.Get(addr)
}

func summary(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		parts = append(parts, c.Label+" "+c.Addr.String())
	}
	return strings.Join(parts, "; ")
}

func addr(id string) resource.Address { return resource.Addr("dconf", id) }

func countPrefix(cmds []string, prefix string) int {
	n := 0
	for _, c := range cmds {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func TestEncodeWithSchemaTypes(t *testing.T) {
	h := newHarness(t)
	h.spec(`dconf:
  /org/gnome/desktop/session:
    idle-delay: 300
  /org/gnome/desktop/interface:
    text-scaling-factor: 1
    enable-animations: false
  /org/gnome/desktop/wm/preferences:
    num-workspaces: 9
    workspace-names:
      - "1"
      - "2"
  /org/example/custom:
    count: 5
`)
	h.apply()
	want := map[string]string{
		"/org/gnome/desktop/session/idle-delay":             "uint32 300",
		"/org/gnome/desktop/interface/text-scaling-factor":  "1.0",
		"/org/gnome/desktop/interface/enable-animations":    "false",
		"/org/gnome/desktop/wm/preferences/num-workspaces":  "9",
		"/org/gnome/desktop/wm/preferences/workspace-names": "['1', '2']",
		"/org/example/custom/count":                         "5",
	}
	for k, v := range want {
		if got := h.value(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if n := countPrefix(h.fake.Commands(), "dconf dump"); n != 4 {
		t.Errorf("dconf dump ran %d times, want one per dir (4)", n)
	}
	for _, c := range h.fake.Calls {
		if c.Argv[0] == "dconf" && c.Sudo {
			t.Errorf("dconf ran through sudo: %s", c)
		}
	}
	h.fake.Reset()
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
	if n := countPrefix(h.fake.Commands(), "dconf write"); n != 0 {
		t.Fatalf("re-plan wrote: %v", h.fake.Commands())
	}
}

func TestSchemaErrors(t *testing.T) {
	cases := []struct{ body, want string }{
		{
			"  /org/gnome/desktop/input-sources/sources:\n    per-window: true\n",
			`/org/gnome/desktop/input-sources/sources is not a dconf dir: "sources" is a key in /org/gnome/desktop/input-sources` +
				"\n    hint: did you mean dconf:/org/gnome/desktop/input-sources/per-window?",
		},
		{
			"  /org/gnome/desktop/interface:\n    enable-animation: false\n",
			"hint: did you mean dconf:/org/gnome/desktop/interface/enable-animations?",
		},
		{
			"  /org/gnome/desktop/interface:\n    clock-show-wekday: true\n",
			"hint: did you mean dconf:/org/gnome/desktop/interface/clock-show-weekday?",
		},
		{
			"  /org/gnome/desktop/interface:\n    no-such-thing: true\n",
			`unknown key "no-such-thing": the GSettings schema for /org/gnome/desktop/interface/ does not declare it`,
		},
		{
			"  /org/gnome/desktop/wm/preferences:\n    num-workspaces: \"9\"\n",
			`expected int`,
		},
		{
			"  /org/gnome/desktop/session:\n    idle-delay: -1\n",
			`out of range`,
		},
	}
	for _, c := range cases {
		h := newHarness(t)
		h.spec("dconf:\n" + c.body)
		_, err := h.engine().Plan(context.Background())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("spec %q: got %v, want error containing %q", c.body, err, c.want)
		}
	}
}

func TestNormalizedCompareIsIdempotent(t *testing.T) {
	h := newHarness(t)
	h.dconf.Set("/org/gnome/desktop/wm/keybindings/close", "[ '<Alt>q' ]")
	h.dconf.Set("/org/gnome/desktop/wm/keybindings/switch-applications", "@as []")
	h.dconf.Set("/org/gnome/desktop/input-sources/sources", `[ ( 'xkb' ,"us" ) ]`)
	h.dconf.Set("/org/gnome/desktop/session/idle-delay", "uint32 300")
	h.spec(`dconf:
  /org/gnome/desktop/wm/keybindings:
    close:
      - "<Alt>q"
    switch-applications: []
    minimize: []
  /org/gnome/desktop/input-sources:
    sources: { gvariant: "[('xkb', 'us')]" }
    mru-sources: { gvariant: "[ ('xkb','ru') ]" }
  /org/gnome/desktop/session:
    idle-delay: 300
    session-name: "it's mine"
`)
	p := h.apply()
	want := "set dconf:/org/gnome/desktop/input-sources/mru-sources; adopt dconf:/org/gnome/desktop/input-sources/sources; " +
		"adopt dconf:/org/gnome/desktop/session/idle-delay; set dconf:/org/gnome/desktop/session/session-name; " +
		"adopt dconf:/org/gnome/desktop/wm/keybindings/close; set dconf:/org/gnome/desktop/wm/keybindings/minimize; " +
		"adopt dconf:/org/gnome/desktop/wm/keybindings/switch-applications"
	if got := summary(p); got != want {
		t.Fatalf("first plan:\n got %s\nwant %s", got, want)
	}
	if h.dconf.Writes != 3 {
		t.Fatalf("writes = %d, want 3: %v", h.dconf.Writes, h.fake.Mutations())
	}
	for k, v := range map[string]string{
		"/org/gnome/desktop/session/session-name":      `"it's mine"`,
		"/org/gnome/desktop/wm/keybindings/minimize":   "@as []",
		"/org/gnome/desktop/input-sources/mru-sources": "[('xkb', 'ru')]",
		"/org/gnome/desktop/wm/keybindings/close":      "[ '<Alt>q' ]",
	} {
		if got := h.value(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}

	h.dconf.Set("/org/gnome/desktop/wm/keybindings/close", "['<Super>q']")
	_, p = h.plan()
	c := p.ByAddr[addr("/org/gnome/desktop/wm/keybindings/close")]
	if c.Action != resource.Update || !c.Drift || c.Detail != "['<Super>q'] -> ['<Alt>q']" {
		t.Fatalf("drift: %+v", c)
	}
}

func TestRemovalRestoresPreviousOrResets(t *testing.T) {
	h := newHarness(t)
	h.dconf.Set("/org/gnome/desktop/interface/gtk-theme", "'Adwaita'")
	h.dconf.Set("/org/gnome/desktop/interface/text-scaling-factor", "1.25")
	h.spec(`dconf:
  /org/gnome/desktop/interface:
    gtk-theme: "Yaru"
    text-scaling-factor: 1.5
    enable-animations: false
`)
	h.apply()
	if got := h.value("/org/gnome/desktop/interface/gtk-theme"); got != "'Yaru'" {
		t.Fatalf("gtk-theme = %s", got)
	}
	st, _ := h.stateOf(addr("/org/gnome/desktop/interface/gtk-theme"))
	if st.String("value") != "'Yaru'" || st.String("previous") != "'Adwaita'" {
		t.Fatalf("gtk-theme state: %v", st)
	}
	st, _ = h.stateOf(addr("/org/gnome/desktop/interface/enable-animations"))
	if _, ok := st["previous"]; ok || st.String("value") != "false" {
		t.Fatalf("enable-animations state: %v", st)
	}

	h.spec("dconf: {}\n")
	p := h.apply()
	want := "reset dconf:/org/gnome/desktop/interface/enable-animations; restore dconf:/org/gnome/desktop/interface/gtk-theme; " +
		"restore dconf:/org/gnome/desktop/interface/text-scaling-factor"
	if got := summary(p); got != want {
		t.Fatalf("removal plan:\n got %s\nwant %s", got, want)
	}
	if c := p.ByAddr[addr("/org/gnome/desktop/interface/gtk-theme")]; c.Detail != "'Yaru' -> 'Adwaita'" {
		t.Fatalf("restore detail: %q", c.Detail)
	}
	if got := h.value("/org/gnome/desktop/interface/gtk-theme"); got != "'Adwaita'" {
		t.Errorf("gtk-theme = %s, want 'Adwaita'", got)
	}
	if got := h.value("/org/gnome/desktop/interface/text-scaling-factor"); got != "1.25" {
		t.Errorf("text-scaling-factor = %s, want 1.25", got)
	}
	if _, ok := h.dconf.Get("/org/gnome/desktop/interface/enable-animations"); ok {
		t.Error("enable-animations was not reset")
	}
	if !contains(h.fake.Mutations(), "dconf reset /org/gnome/desktop/interface/enable-animations") {
		t.Errorf("mutations: %v", h.fake.Mutations())
	}
	for _, id := range []string{"gtk-theme", "text-scaling-factor", "enable-animations"} {
		if _, ok := h.stateOf(addr("/org/gnome/desktop/interface/" + id)); ok {
			t.Errorf("%s still in state", id)
		}
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("after removal: %s", summary(p))
	}
}

func TestDeferredExtensionKeys(t *testing.T) {
	h := newHarness(t)
	h.spec(`packages:
  system:
    install:
      - "gnome-shell-extension-demo"
dconf:
  /org/gnome/shell/extensions/demo:
    panel-size: 5
    show-clock: true
  /org/gnome/shell/extensions/other:
    size: 5
`)
	_, p := h.plan()
	panel := addr("/org/gnome/shell/extensions/demo/panel-size")
	pkg := resource.Addr("packages.system", "gnome-shell-extension-demo")
	c := p.ByAddr[panel]
	if c == nil || c.Action != resource.Create || len(c.Deferred) == 0 {
		t.Fatalf("panel-size not deferred: %+v", c)
	}
	if c := p.ByAddr[addr("/org/gnome/shell/extensions/other/size")]; len(c.Deferred) != 0 {
		t.Fatalf("extension without a package deferred: %+v", c)
	}
	var inferred bool
	for _, ed := range p.Graph.Deps(panel) {
		if ed.To == pkg && ed.Kind == graph.Hard && ed.Reason == "inferred: extension package" {
			inferred = true
		}
	}
	if !inferred {
		t.Fatalf("no inferred edge: %v", p.Graph.Deps(panel))
	}
	if deps := p.Graph.Deps(addr("/org/gnome/shell/extensions/other/size")); len(deps) != 0 {
		t.Fatalf("edge without a package in the spec: %v", deps)
	}

	h.apply()
	if got := h.value("/org/gnome/shell/extensions/demo/panel-size"); got != "uint32 5" {
		t.Fatalf("panel-size = %q, want the schema type applied at apply time", got)
	}
	if got := h.value("/org/gnome/shell/extensions/other/size"); got != "5" {
		t.Fatalf("other/size = %q", got)
	}
	writes := h.fake.Mutations()
	if i, j := index(writes, "sudo apt-get install"), index(writes, "dconf write /org/gnome/shell/extensions/demo/panel-size"); i < 0 || j < i {
		t.Fatalf("order: %v", writes)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
}

func TestDeferredExtensionTypoFailsAtApply(t *testing.T) {
	h := newHarness(t)
	h.spec(`packages:
  system:
    install:
      - "gnome-shell-extension-demo"
dconf:
  /org/gnome/shell/extensions/demo:
    panel-sise: 5
    show-clock: true
`)
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = rep.Err()
	if err == nil || !strings.Contains(err.Error(), "hint: did you mean dconf:/org/gnome/shell/extensions/demo/panel-size?") {
		t.Fatalf("apply: %v", err)
	}
	if rep.Failed != 1 || !h.apt.Has("gnome-shell-extension-demo") {
		t.Fatalf("failed = %d, package installed = %v", rep.Failed, h.apt.Has("gnome-shell-extension-demo"))
	}
	if got := h.value("/org/gnome/shell/extensions/demo/show-clock"); got != "true" {
		t.Fatalf("show-clock = %q", got)
	}
	if _, ok := h.dconf.Get("/org/gnome/shell/extensions/demo/panel-sise"); ok {
		t.Fatal("typo key was written")
	}
	if _, err := h.engine().Plan(context.Background()); err == nil || !strings.Contains(err.Error(), "panel-size?") {
		t.Fatalf("re-plan once the schema is installed: %v", err)
	}
}

func TestGnomeLayerReplansEmpty(t *testing.T) {
	layer, err := filepath.Abs(filepath.Join("..", "..", "..", "examples", "workstation", "layers", "gnome.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.spec(`include:
  - "` + layer + `"
vars:
  terminal: "alacritty"
packages:
  system:
    install:
      - "gnome-shell-extension-just-perfection"
`)
	e, p := h.plan()
	anim := addr("/org/gnome/shell/extensions/just-perfection/animation")
	if c := p.ByAddr[anim]; c == nil || len(c.Deferred) == 0 {
		t.Fatalf("just-perfection keys not deferred: %+v", c)
	}
	keys := 0
	for _, kv := range e.RT.Spec.Dconf {
		keys += len(kv)
	}
	n := 0
	for _, c := range p.Pending() {
		if c.Addr.Module == "dconf" {
			n++
		}
	}
	if keys < 70 || n != keys {
		t.Fatalf("%d dconf changes planned for %d keys", n, keys)
	}

	h.apply()
	for k, v := range map[string]string{
		"/org/gnome/shell/extensions/just-perfection/animation":                            "0",
		"/org/gnome/settings-daemon/plugins/media-keys/custom-keybindings/custom0/command": "'alacritty'",
		"/org/gnome/settings-daemon/plugins/power/sleep-inactive-battery-timeout":          "1800",
		"/org/gnome/settings-daemon/plugins/power/sleep-inactive-ac-type":                  "'nothing'",
		"/org/gnome/desktop/wm/keybindings/switch-applications":                            "@as []",
		"/org/gnome/desktop/input-sources/sources":                                         "[('xkb', 'us'), ('xkb', 'ru'), ('xkb', 'ua+winkeys')]",
	} {
		if got := h.value(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	h.fake.Reset()
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("re-plan: %s", summary(p))
	}
	if muts := h.fake.Mutations(); len(muts) != 0 {
		t.Fatalf("re-plan mutated: %v", muts)
	}
}

func contains(ss []string, s string) bool { return index(ss, s) >= 0 }

func index(ss []string, prefix string) int {
	for i, x := range ss {
		if strings.HasPrefix(x, prefix) {
			return i
		}
	}
	return -1
}

// A value written with the wrong type is ignored by GSettings, so msw rewrites it with the schema type.
func TestWrongLiveTypeIsRepaired(t *testing.T) {
	h := newHarness(t)
	h.dconf.Set("/org/gnome/desktop/session/idle-delay", "300")
	h.spec("dconf:\n  /org/gnome/desktop/session:\n    idle-delay: 300\n")
	h.apply()
	if got := h.value("/org/gnome/desktop/session/idle-delay"); got != "uint32 300" {
		t.Fatalf("idle-delay = %q, want uint32 300", got)
	}
	st, _ := h.stateOf(addr("/org/gnome/desktop/session/idle-delay"))
	if st.String("previous") != "300" {
		t.Fatalf("state: %v", st)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
	h.spec("dconf: {}\n")
	h.apply()
	if got := h.value("/org/gnome/desktop/session/idle-delay"); got != "300" {
		t.Fatalf("restore = %q, want the previous int32 300", got)
	}
}
