package system

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

var (
	debian = facts.Facts{OS: "linux", Distro: "debian", Arch: "amd64", Hostname: "debian", User: "tester", SystemPM: "apt", Systemd: true}
	fedora = facts.Facts{OS: "linux", Distro: "fedora", Arch: "amd64", Hostname: "fedora", User: "tester", SystemPM: "dnf5", Systemd: true}
)

type harness struct {
	t     *testing.T
	dir   string
	lin   *testsys.Linux
	fake  *runner.Fake
	store *state.Store
	facts facts.Facts
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	lin, err := testsys.NewLinux(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, dir: t.TempDir(), lin: lin, fake: &runner.Fake{}, facts: debian}
	lin.Wire(h.fake)
	h.store = &state.Store{Path: filepath.Join(h.dir, "host.state.yaml")}
	return h
}

func (h *harness) spec(body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "host.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) engine() *engine.Engine {
	h.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(h.dir, "host.yaml"), spec.Options{Facts: h.facts})
	if err != nil {
		h.t.Fatal(err)
	}
	cfg, err := config.Resolve(nil, func(string) string { return "" }, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	st, err := h.store.Load("host.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	m := New()
	m.Root = h.lin.Root
	rt := &modules.Runtime{Facts: h.facts, Spec: s, Config: &cfg.Config, Run: h.fake, State: st}
	return &engine.Engine{RT: rt, Modules: []modules.Module{m}, State: st}
}

func (h *harness) plan() (*engine.Engine, *engine.Plan, error) {
	h.t.Helper()
	e := h.engine()
	p, err := e.Plan(context.Background())
	return e, p, err
}

func (h *harness) apply() *engine.Plan {
	h.t.Helper()
	e, p, err := h.plan()
	if err != nil {
		h.t.Fatal(err)
	}
	h.fake.Reset()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := rep.Err(); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) state(id string) resource.Attrs {
	h.t.Helper()
	st, err := h.store.Load("host.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	a, _ := st.Get(addr(id))
	return a
}

func summary(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		parts = append(parts, string(c.Action)+" "+c.Addr.String()+" ("+c.Label+": "+c.Detail+")")
	}
	return strings.Join(parts, "; ")
}

func TestDebianSettings(t *testing.T) {
	h := newHarness(t)
	h.spec("system:\n  hostname: \"laptop\"\n  timezone: \"Europe/Kyiv\"\n  locale: \"en_US.UTF-8\"\n  keymap: \"us,ua\"\n")
	p := h.apply()
	want := "update system:hostname (set: debian -> laptop, /etc/hosts); " +
		"update system:keymap (set: us -> us,ua); " +
		"update system:locale (set: C.UTF-8 -> en_US.UTF-8, locale-gen); " +
		"update system:timezone (set: Etc/UTC -> Europe/Kyiv)"
	if got := summary(p); got != want {
		t.Fatalf("plan:\n got %s\nwant %s", got, want)
	}
	cmds := h.fake.Mutations()
	for _, c := range []string{
		"sudo hostnamectl set-hostname laptop",
		"sudo timedatectl set-timezone Europe/Kyiv",
		"sudo locale-gen",
		"sudo update-locale LANG=en_US.UTF-8",
		"sudo localectl set-x11-keymap us,ua",
	} {
		if !slices.Contains(cmds, c) {
			t.Fatalf("missing %q in %v", c, cmds)
		}
	}
	if !strings.Contains(h.lin.ReadFile("/etc/hosts"), "127.0.1.1\tlaptop\n") || strings.Contains(h.lin.ReadFile("/etc/hosts"), "debian") {
		t.Fatalf("hosts:\n%s", h.lin.ReadFile("/etc/hosts"))
	}
	gen := h.lin.ReadFile("/etc/locale.gen")
	if !strings.Contains(gen, "\nen_US.UTF-8 UTF-8\n") || !strings.Contains(gen, "# de_DE.UTF-8 UTF-8") {
		t.Fatalf("locale.gen:\n%s", gen)
	}
	if h.lin.Hostname != "laptop" || h.lin.Timezone != "Europe/Kyiv" || h.lin.Locale != "en_US.UTF-8" || h.lin.Keymap != "us,ua" {
		t.Fatalf("host: %+v", h.lin)
	}
	if a := h.state(Hostname); a.String("value") != "laptop" || a.String("previous") != "debian" {
		t.Fatalf("hostname state: %v", a)
	}
	if a := h.state(Locale); a.String("previous") != "C.UTF-8" {
		t.Fatalf("locale state: %v", a)
	}
	if _, p, err := h.plan(); err != nil || p.HasChanges() {
		t.Fatalf("re-plan: %v %s", err, summary(p))
	}
}

func TestAdoptAndForget(t *testing.T) {
	h := newHarness(t)
	h.spec("system:\n  hostname: \"debian\"\n  timezone: \"Etc/UTC\"\n")
	p := h.apply()
	if got := summary(p); got != "adopt system:hostname (adopt: already debian); adopt system:timezone (adopt: already Etc/UTC)" {
		t.Fatalf("plan: %s", got)
	}
	if len(h.fake.Mutations()) != 0 {
		t.Fatalf("adopt ran %v", h.fake.Mutations())
	}
	h.spec("system:\n  timezone: \"Europe/Berlin\"\n")
	p = h.apply()
	if got := summary(p); !strings.HasPrefix(got, "forget system:hostname") {
		t.Fatalf("plan: %s", got)
	}
	if a := h.state(Timezone); a.String("previous") != "Etc/UTC" || a.String("value") != "Europe/Berlin" {
		t.Fatalf("timezone state: %v", a)
	}
	h.spec("")
	h.apply()
	if h.lin.Timezone != "Europe/Berlin" || h.state(Timezone) != nil {
		t.Fatalf("forget changed the system or kept state: %s %v", h.lin.Timezone, h.state(Timezone))
	}
}

func TestHostsSyncOff(t *testing.T) {
	h := newHarness(t)
	h.spec("system:\n  hostname: \"laptop\"\n  hosts_sync: false\n")
	h.apply()
	if !strings.Contains(h.lin.ReadFile("/etc/hosts"), "127.0.1.1\tdebian") {
		t.Fatalf("hosts changed:\n%s", h.lin.ReadFile("/etc/hosts"))
	}
}

func TestDrift(t *testing.T) {
	h := newHarness(t)
	h.spec("system:\n  timezone: \"Europe/Kyiv\"\n")
	h.apply()
	h.lin.Timezone = "Etc/UTC"
	_, p, err := h.plan()
	if err != nil {
		t.Fatal(err)
	}
	c := p.ByAddr[addr(Timezone)]
	if c.Action != resource.Update || !c.Drift {
		t.Fatalf("drift: %+v", c)
	}
}

func TestInvalidValues(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"timezone: \"Mars/Olympus\"", `timezone "Mars/Olympus" is not in /usr/share/zoneinfo`},
		{"timezone: \"../../etc/passwd\"", "is not a timezone name"},
		{"hostname: \"bad_host\"", "is not a valid hostname"},
		{"locale: \"en US\"", "is not a locale name"},
	} {
		h := newHarness(t)
		h.spec("system:\n  " + tc.body + "\n")
		if _, _, err := h.plan(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.body, err)
		}
	}
}

func TestFedoraLocale(t *testing.T) {
	h := newHarness(t)
	h.facts = fedora
	h.spec("system:\n  locale: \"en_US.UTF-8\"\n")
	e := h.engine()
	ds, err := New().Desired(e.RT)
	if err != nil {
		t.Fatal(err)
	}
	want := modules.Injection{Addr: resource.Addr("packages.system", "glibc-langpack-en"), From: addr(Locale), Reason: "locale en_US.UTF-8 needs its langpack"}
	if len(ds.Injections) != 1 || ds.Injections[0] != want {
		t.Fatalf("injections: %+v", ds.Injections)
	}
	m := New()
	m.Root = h.lin.Root
	ctx := context.Background()
	obs, err := m.Observe(ctx, e.RT, &modules.Query{Addrs: []resource.Address{addr(Locale)}})
	if err != nil {
		t.Fatal(err)
	}
	it := &modules.PlanItem{Addr: addr(Locale), Desired: ds.Resources[0], Live: obs.Live[addr(Locale)]}
	c, err := m.Plan(ctx, e.RT, it)
	if err != nil || c.Action != resource.Update || c.Detail != "C.UTF-8 -> en_US.UTF-8" {
		t.Fatalf("plan: %+v %v", c, err)
	}
	res := m.Apply(ctx, e.RT, []*resource.Change{c})
	if res[0].Err != nil || !slices.Contains(h.fake.Mutations(), "sudo localectl set-locale LANG=en_US.UTF-8") {
		t.Fatalf("apply: %v %v", res[0].Err, h.fake.Mutations())
	}
	if res[0].State.String("previous") != "C.UTF-8" {
		t.Fatalf("state: %v", res[0].State)
	}
	if slices.ContainsFunc(h.fake.Commands(), func(s string) bool { return strings.Contains(s, "locale-gen") }) {
		t.Fatal("locale-gen ran on fedora")
	}
	rt := &modules.Runtime{Facts: fedora, Spec: &spec.Spec{System: &spec.System{Locale: "C.UTF-8"}}}
	if ds, _ := New().Desired(rt); len(ds.Injections) != 0 {
		t.Fatalf("C.UTF-8 injects %+v", ds.Injections)
	}
}

func TestSupported(t *testing.T) {
	m := New()
	if ok, _ := m.Supported(&modules.Runtime{Facts: debian}); !ok {
		t.Fatal("debian with systemd unsupported")
	}
	noSystemd := debian
	noSystemd.Systemd = false
	if ok, reason := m.Supported(&modules.Runtime{Facts: noSystemd}); ok || reason != "needs systemd" {
		t.Fatalf("no systemd: %v %s", ok, reason)
	}
	if ok, _ := m.Supported(&modules.Runtime{Facts: facts.Facts{OS: "darwin"}}); ok {
		t.Fatal("darwin supported")
	}
}

func TestRewriteHosts(t *testing.T) {
	for _, tc := range []struct{ in, host, want string }{
		{"127.0.0.1\tlocalhost\n127.0.1.1\told\n", "new", "127.0.0.1\tlocalhost\n127.0.1.1\tnew\n"},
		{"127.0.0.1\tlocalhost\n::1\tlocalhost\n", "new", "127.0.0.1\tlocalhost\n127.0.1.1\tnew\n::1\tlocalhost\n"},
		{"", "box.example.com", "127.0.1.1\tbox.example.com box\n"},
		{"127.0.1.1 same\n", "same", "127.0.1.1 same\n"},
	} {
		if got := rewriteHosts(tc.in, tc.host); got != tc.want {
			t.Fatalf("rewriteHosts(%q, %q) = %q, want %q", tc.in, tc.host, got, tc.want)
		}
	}
}

func TestEnableLocaleGen(t *testing.T) {
	got, err := enableLocaleGen("# en_US.UTF-8 UTF-8\n", "en_US.UTF-8")
	if err != nil || got != "en_US.UTF-8 UTF-8\n" {
		t.Fatalf("uncomment: %q %v", got, err)
	}
	got, err = enableLocaleGen("# en_US.UTF-8 UTF-8\n", "uk_UA.utf8")
	if err != nil || got != "# en_US.UTF-8 UTF-8\nuk_UA.utf8 UTF-8\n" {
		t.Fatalf("append: %q %v", got, err)
	}
	if _, err := enableLocaleGen("", "de_DE"); err == nil {
		t.Fatal("locale without codeset accepted")
	}
}

func TestParseLocaleStatus(t *testing.T) {
	st := parseLocaleStatus("   System Locale: LANG=en_US.UTF-8\n                  LC_TIME=en_GB.UTF-8\n       VC Keymap: us\n      X11 Layout: us,ua\n")
	if st.Lang != "en_US.UTF-8" || st.X11Layout != "us,ua" {
		t.Fatalf("%+v", st)
	}
	st = parseLocaleStatus("   System Locale: LC_TIME=en_GB.UTF-8\n                  LANG=de_DE.UTF-8\n      X11 Layout: (unset)\n")
	if st.Lang != "de_DE.UTF-8" || st.X11Layout != "" {
		t.Fatalf("%+v", st)
	}
	if got := normLocale("en_US.UTF-8"); got != "en_US.utf8" {
		t.Fatal(got)
	}
}

func (h *harness) writeHostFile(p, data string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.lin.Root, p), []byte(data), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func TestDebianLocaleWithoutLocaleGen(t *testing.T) {
	for _, tc := range []struct{ name, locale, gen string }{
		{"built in", "C.UTF-8", "# en_US.UTF-8 UTF-8\n"},
		{"already generated", "en_US.UTF-8", "en_US.UTF-8 UTF-8\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.lin.Generated["en_US.utf8"] = true
			h.writeHostFile("/etc/locale.gen", tc.gen)
			h.writeHostFile("/etc/default/locale", "LANG=\"de_DE.UTF-8\"\n")
			h.spec("system:\n  locale: \"" + tc.locale + "\"\n")
			p := h.apply()
			if got := summary(p); got != "update system:locale (set: de_DE.UTF-8 -> "+tc.locale+")" {
				t.Fatalf("plan: %s", got)
			}
			if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo update-locale LANG=" + tc.locale}) {
				t.Fatalf("mutations: %v", muts)
			}
			if got := h.lin.ReadFile("/etc/locale.gen"); got != tc.gen {
				t.Fatalf("locale.gen changed:\n%s", got)
			}
			if a := h.state(Locale); a.String("previous") != "de_DE.UTF-8" {
				t.Fatalf("state: %v", a)
			}
			if _, p, err := h.plan(); err != nil || p.HasChanges() {
				t.Fatalf("re-plan: %v %s", err, summary(p))
			}
		})
	}
}

func TestHostsDriftWithoutHostnameChange(t *testing.T) {
	h := newHarness(t)
	h.spec("system:\n  hostname: \"box.example.com\"\n")
	h.apply()
	if !strings.Contains(h.lin.ReadFile("/etc/hosts"), "127.0.1.1\tbox.example.com box\n") {
		t.Fatalf("hosts:\n%s", h.lin.ReadFile("/etc/hosts"))
	}
	h.writeHostFile("/etc/hosts", "127.0.0.1\tlocalhost\n")
	p := h.apply()
	c := p.ByAddr[addr(Hostname)]
	if c.Action != resource.Update || c.Detail != "/etc/hosts" {
		t.Fatalf("plan: %s", summary(p))
	}
	muts := h.fake.Mutations()
	if len(muts) != 1 || !strings.HasPrefix(muts[0], "sudo install -m 0644 ") || !strings.HasSuffix(muts[0], " /etc/hosts") {
		t.Fatalf("mutations: %v", muts)
	}
	if got := h.lin.ReadFile("/etc/hosts"); got != "127.0.0.1\tlocalhost\n127.0.1.1\tbox.example.com box\n" {
		t.Fatalf("hosts:\n%s", got)
	}
}

func TestHostnameFallsBackToHostnameCommand(t *testing.T) {
	h := newHarness(t)
	h.fake.Fail("hostnamectl hostname", 1, "Unknown command verb hostname.\n")
	h.spec("system:\n  hostname: \"debian\"\n  hosts_sync: false\n")
	if got := summary(h.apply()); got != "adopt system:hostname (adopt: already debian)" {
		t.Fatalf("plan: %s", got)
	}
}

func TestKeymapFromLocalectl(t *testing.T) {
	h := newHarness(t)
	h.lin.Keymap = "us,ua"
	h.spec("system:\n  keymap: \"us,ua\"\n")
	if got := summary(h.apply()); got != "adopt system:keymap (adopt: already us,ua)" {
		t.Fatalf("plan: %s", got)
	}
	h.spec("system:\n  keymap: \"de\"\n")
	h.apply()
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo localectl set-x11-keymap de"}) {
		t.Fatalf("mutations: %v", muts)
	}
	if a := h.state(Keymap); a.String("value") != "de" || a.String("previous") != "us,ua" {
		t.Fatalf("state: %v", a)
	}
}

func TestPartialHostnameChangeKeepsPrevious(t *testing.T) {
	h := newHarness(t)
	h.spec("system:\n  hostname: \"box\"\n")
	h.fake.Fail("install", 1, "install: cannot create /etc/hosts\n")
	e, p, err := h.plan()
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := e.Apply(context.Background(), p, h.store, nil, nil); err != nil || rep.Failed != 1 {
		t.Fatalf("apply: %v %+v", err, rep)
	}
	if h.lin.Hostname != "box" {
		t.Fatalf("hostname: %s", h.lin.Hostname)
	}
	if a := h.state(Hostname); a.String("previous") != "debian" || a["value"] != nil {
		t.Fatalf("state: %v", a)
	}
	h.lin.Wire(h.fake)
	if p := h.apply(); p.ByAddr[addr(Hostname)].Drift || p.ByAddr[addr(Hostname)].Detail != "/etc/hosts" {
		t.Fatalf("retry: %s", summary(p))
	}
	if a := h.state(Hostname); a.String("previous") != "debian" || a.String("value") != "box" {
		t.Fatalf("state: %v", a)
	}
}
