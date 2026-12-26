package flatpak_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/modules/flatpak"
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
	facts facts.Facts
	apt   *testsys.Apt
	fp    *testsys.Flatpak
	fake  *runner.Fake
	store *state.Store
	mod   *flatpak.Mod
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, dir: t.TempDir(), facts: debian, apt: testsys.NewApt(), fp: testsys.NewFlatpak(), fake: &runner.Fake{}}
	h.apt.Wire(h.fake)
	h.fp.Wire(h.fake)
	h.store = &state.Store{Path: filepath.Join(h.dir, "spec.state.yaml")}
	return h
}

func (h *harness) binary(name string) (string, error) {
	if name == "flatpak" && h.apt.Has("flatpak") {
		return "/usr/bin/flatpak", nil
	}
	return h.fp.Binary(name)
}

func (h *harness) spec(body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "spec.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) engine() *engine.Engine {
	h.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(h.dir, "spec.yaml"), spec.Options{Facts: h.facts})
	if err != nil {
		h.t.Fatal(err)
	}
	cfg, err := config.Resolve([]config.Source{{Scope: config.ScopeSpec, Name: "spec", Tree: s.Settings}}, func(string) string { return "" }, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	st, err := h.store.Load("spec.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	rt := &modules.Runtime{Facts: h.facts, Spec: s, Config: &cfg.Config, Run: h.fake, State: st, Binary: h.binary}
	h.mod = flatpak.New()
	return &engine.Engine{RT: rt, Modules: []modules.Module{pkgsystem.New(), h.mod}, State: st}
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

func (h *harness) state(a resource.Address) (resource.Attrs, bool) {
	h.t.Helper()
	st, err := h.store.Load("spec.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	return st.Get(a)
}

func summary(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		parts = append(parts, string(c.Action)+" "+c.Addr.String())
	}
	return strings.Join(parts, "; ")
}

func wave(p *engine.Plan, a resource.Address) int {
	for i, w := range p.Waves {
		if slices.Contains(w, a) {
			return i
		}
	}
	return -1
}

func (h *harness) flatpakCalls(mutating bool) []string {
	var out []string
	for _, c := range h.fake.Calls {
		if c.Argv[0] == "flatpak" && c.Mutates == mutating {
			out = append(out, c.String())
		}
	}
	return out
}

func app(id string) resource.Address   { return resource.Addr(flatpak.Module, id) }
func remote(n string) resource.Address { return resource.Addr(flatpak.RemoteModule, n) }
func sysPkg(n string) resource.Address { return resource.Addr("packages.system", n) }
func eq(got, want []string) bool       { return slices.Equal(got, want) }
func show(ss []string) string          { return fmt.Sprintf("\n  %s", strings.Join(ss, "\n  ")) }
func hasEdge(p *engine.Plan, from, to resource.Address) bool {
	for _, ed := range p.Graph.Deps(from) {
		if ed.To == to && ed.Kind == graph.Hard {
			return true
		}
	}
	return false
}

func TestInitInjectsFlatpakAndInstalls(t *testing.T) {
	h := newHarness(t)
	h.fp.Present = false
	h.spec("packages:\n  flatpak:\n    init: true\n    install:\n      - \"org.mozilla.firefox\"\n      - \"com.spotify.Client\"\n")
	_, p := h.plan()
	want := "create packages.system:flatpak; create packages.flatpak:com.spotify.Client; create packages.flatpak:org.mozilla.firefox; create packages.flatpak.remote:flathub"
	if got := summary(p); got != want {
		t.Fatalf("plan:\n got %s\nwant %s", got, want)
	}
	if !hasEdge(p, remote("flathub"), sysPkg("flatpak")) || !hasEdge(p, app("org.mozilla.firefox"), remote("flathub")) {
		t.Fatal("missing remote or flatpak edges")
	}
	if !(wave(p, sysPkg("flatpak")) < wave(p, remote("flathub")) && wave(p, remote("flathub")) < wave(p, app("org.mozilla.firefox"))) {
		t.Fatalf("waves: %v", p.Waves)
	}

	h.apply()
	got := h.flatpakCalls(true)
	exp := []string{
		"sudo flatpak remote-add --if-not-exists --system flathub " + flatpak.FlathubURL,
		"sudo flatpak install -y --noninteractive --system flathub com.spotify.Client org.mozilla.firefox",
	}
	if !eq(got, exp) {
		t.Fatalf("mutations:%s", show(got))
	}
	if _, ok := h.fp.App("org.mozilla.firefox", "system"); !ok {
		t.Fatal("firefox not installed")
	}
	if st, _ := h.state(remote("flathub")); st.String("origin") != "implicit" || st.String("scope") != "system" {
		t.Fatalf("remote state: %v", st)
	}
	if st, _ := h.state(app("com.spotify.Client")); st.String("origin") != "created" || st.String("remote") != "flathub" || st.String("commit") == "" {
		t.Fatalf("app state: %v", st)
	}
	if st, _ := h.state(sysPkg("flatpak")); st.String("origin") != "implicit" {
		t.Fatalf("flatpak package state: %v", st)
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p2))
	}
}

func TestScopesAndSudo(t *testing.T) {
	h := newHarness(t)
	h.spec(`packages:
  flatpak:
    scope: "user"
    remotes:
      flathub-beta:
        url: "https://flathub.org/beta-repo/flathub-beta.flatpakrepo"
        scope: "system"
    install:
      - "org.gnome.Builder"
      - name: "org.gnome.Epiphany"
        remote: "flathub-beta"
        branch: "beta"
`)
	h.apply()
	got := h.flatpakCalls(true)
	exp := []string{
		"flatpak remote-add --if-not-exists --user flathub " + flatpak.FlathubURL,
		"sudo flatpak remote-add --if-not-exists --system flathub-beta https://flathub.org/beta-repo/flathub-beta.flatpakrepo",
		"sudo flatpak install -y --noninteractive --system flathub-beta org.gnome.Epiphany//beta",
		"flatpak install -y --noninteractive --user flathub org.gnome.Builder",
	}
	if !eq(got, exp) {
		t.Fatalf("mutations:%s", show(got))
	}
	for _, c := range h.flatpakCalls(false) {
		if strings.HasPrefix(c, "sudo") {
			t.Fatalf("read-only command through sudo: %s", c)
		}
	}
	if a, ok := h.fp.App("org.gnome.Epiphany", "system"); !ok || a.Branch != "beta" || a.Origin != "flathub-beta" {
		t.Fatalf("epiphany: %+v", a)
	}
	if _, ok := h.fp.App("org.gnome.Builder", "user"); !ok {
		t.Fatal("builder not in the user installation")
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}

	h.fake.Reset()
	e := h.engine()
	if err := h.mod.Upgrade(context.Background(), e.RT, nil); err != nil {
		t.Fatal(err)
	}
	if got := h.flatpakCalls(true); !eq(got, []string{"sudo flatpak update -y --noninteractive --system", "flatpak update -y --noninteractive --user"}) {
		t.Fatalf("upgrade:%s", show(got))
	}
}

func TestMaskAndCommit(t *testing.T) {
	h := newHarness(t)
	h.fp.Remotes["system"]["flathub"] = flatpak.FlathubURL
	h.fp.Apps = append(h.fp.Apps, &testsys.FlatpakApp{ID: "org.user.Masked", Scope: "system", Origin: "flathub", Branch: "stable", Commit: "c1"})
	h.fp.Masks["system"] = []string{"org.user.Masked"}
	h.spec(`packages:
  flatpak:
    install:
      - name: "org.example.App"
        hold: true
        commit: "abc123def456"
      - "org.user.Masked"
`)
	p := h.apply()
	if got := summary(p); got != "create packages.flatpak:org.example.App; adopt packages.flatpak:org.user.Masked; adopt packages.flatpak.remote:flathub" {
		t.Fatalf("plan: %s", got)
	}
	exp := []string{
		"sudo flatpak install -y --noninteractive --system flathub org.example.App",
		"sudo flatpak update -y --noninteractive --system --commit=abc123def456 org.example.App",
		"sudo flatpak mask --system org.example.App",
	}
	if got := h.flatpakCalls(true); !eq(got, exp) {
		t.Fatalf("mutations:%s", show(got))
	}
	if a, _ := h.fp.App("org.example.App", "system"); a.Commit != "abc123def456" || !h.fp.Masked("system", "org.example.App") {
		t.Fatalf("app: %+v", a)
	}
	if st, _ := h.state(app("org.example.App")); !st.Bool("held") || st.String("commit") != "abc123def456" {
		t.Fatalf("state: %v", st)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}

	h.fake.Reset()
	h.spec("packages:\n  flatpak:\n    install:\n      - \"org.example.App\"\n      - \"org.user.Masked\"\n")
	p = h.apply()
	if got := summary(p); got != "update packages.flatpak:org.example.App" || p.ByAddr[app("org.example.App")].Label != "unmask" {
		t.Fatalf("unmask plan: %s", got)
	}
	if got := h.flatpakCalls(true); !eq(got, []string{"sudo flatpak mask --remove --system org.example.App"}) {
		t.Fatalf("unmask mutations:%s", show(got))
	}
	if h.fp.Masked("system", "org.example.App") || !h.fp.Masked("system", "org.user.Masked") {
		t.Fatal("masks wrong after unmask")
	}
}

func TestRemoveGlobsAndAutoremove(t *testing.T) {
	h := newHarness(t)
	for _, a := range []*testsys.FlatpakApp{
		{ID: "app.devsuite.Ptyxis", Scope: "system", Origin: "fedora", Branch: "stable"},
		{ID: "org.gnome.Tour", Scope: "system", Origin: "fedora", Branch: "stable"},
		{ID: "org.gnome.Maps", Scope: "user", Origin: "flathub", Branch: "stable"},
		{ID: "org.keep.Me", Scope: "system", Origin: "flathub", Branch: "stable"},
	} {
		h.fp.Apps = append(h.fp.Apps, a)
	}
	h.spec("settings:\n  packages:\n    autoremove: true\npackages:\n  flatpak:\n    remove:\n      - \"app.devsuite.Ptyxis\"\n      - \"org.gnome.*\"\n")
	p := h.apply()
	if got := summary(p); got != "remove packages.flatpak:app.devsuite.Ptyxis; remove packages.flatpak:org.gnome.Maps; remove packages.flatpak:org.gnome.Tour" {
		t.Fatalf("plan: %s", got)
	}
	exp := []string{
		"sudo flatpak uninstall -y --noninteractive --system app.devsuite.Ptyxis org.gnome.Tour",
		"flatpak uninstall -y --noninteractive --user org.gnome.Maps",
		"sudo flatpak uninstall -y --noninteractive --system --unused",
		"flatpak uninstall -y --noninteractive --user --unused",
	}
	if got := h.flatpakCalls(true); !eq(got, exp) {
		t.Fatalf("mutations:%s", show(got))
	}
	if _, ok := h.fp.App("org.keep.Me", "system"); !ok {
		t.Fatal("unmatched app removed")
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
}

func TestDroppedRemoteIsForgotten(t *testing.T) {
	h := newHarness(t)
	h.spec("packages:\n  flatpak:\n    remotes:\n      fedora:\n        url: \"oci+https://registry.fedoraproject.org\"\n")
	h.apply()
	if _, ok := h.fp.Remote("system", "fedora"); !ok {
		t.Fatal("remote not added")
	}
	h.fake.Reset()
	h.spec("packages:\n  flatpak:\n    install: []\n")
	p := h.apply()
	if got := summary(p); got != "forget packages.flatpak.remote:fedora" {
		t.Fatalf("plan: %s", got)
	}
	if got := h.flatpakCalls(true); len(got) != 0 {
		t.Fatalf("forget touched the system:%s", show(got))
	}
	if _, ok := h.fp.Remote("system", "fedora"); !ok {
		t.Fatal("remote deleted")
	}
	if _, ok := h.state(remote("fedora")); ok {
		t.Fatal("remote still in state")
	}
}

func TestSupported(t *testing.T) {
	h := newHarness(t)
	h.fp.Present = false
	h.spec("packages:\n  flatpak:\n    install:\n      - \"org.mozilla.firefox\"\n")
	e := h.engine()
	if ok, reason := h.mod.Supported(e.RT); ok || !strings.Contains(reason, "init: true") {
		t.Fatalf("supported without flatpak: %v %q", ok, reason)
	}
	e.RT.Facts.OS = "darwin"
	if ok, reason := h.mod.Supported(e.RT); ok || !strings.Contains(reason, "Linux") {
		t.Fatalf("supported on darwin: %v %q", ok, reason)
	}
}

func TestParsers(t *testing.T) {
	apps := flatpak.ParseList([]byte("org.mozilla.firefox\tsystem\tflathub\tstable\t1a2b3c4d5e6f\norg.gnome.Maps\tuser\tflathub\tstable\t\n"))
	if len(apps) != 2 || apps[0].Installation != "system" || apps[0].Commit != "1a2b3c4d5e6f" || apps[1].Installation != "user" {
		t.Fatalf("list: %+v", apps)
	}
	rs := flatpak.ParseRemotes([]byte("flathub\tsystem\nfedora\tsystem,oci\nbeta\tuser,disabled\n"))
	if len(rs) != 3 || rs[1].Scope != "system" || rs[2].Scope != "user" || !rs[2].Disabled {
		t.Fatalf("remotes: %+v", rs)
	}
	if ms := flatpak.ParseMasks([]byte("Masked patterns:\n  org.gnome.Builder\n  org.gnome.*\n")); !eq(ms, []string{"org.gnome.Builder", "org.gnome.*"}) {
		t.Fatalf("masks: %v", ms)
	}
}

func TestUnavailableAppFailsAlone(t *testing.T) {
	h := newHarness(t)
	h.fp.Remotes["system"]["flathub"] = flatpak.FlathubURL
	h.fp.Unavailable["org.nosuch.App"] = true
	h.spec("packages:\n  flatpak:\n    install:\n      - \"org.mozilla.firefox\"\n      - \"org.nosuch.App\"\n      - \"org.gnome.Maps\"\n")
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || !strings.Contains(rep.Err().Error(), "packages.flatpak:org.nosuch.App") {
		t.Fatalf("report: %v", rep.Err())
	}
	for _, id := range []string{"org.mozilla.firefox", "org.gnome.Maps"} {
		if _, ok := h.fp.App(id, "system"); !ok {
			t.Fatalf("%s not installed", id)
		}
		if _, ok := h.state(app(id)); !ok {
			t.Fatalf("%s not recorded", id)
		}
	}
}

func TestImportKeepsOneInstallation(t *testing.T) {
	h := newHarness(t)
	for _, a := range []*testsys.FlatpakApp{
		{ID: "org.mozilla.firefox", Scope: "system", Origin: "flathub", Branch: "stable"},
		{ID: "org.gnome.Maps", Scope: "user", Origin: "flathub", Branch: "stable"},
		{ID: "org.gnome.Builder", Scope: "user", Origin: "flathub", Branch: "stable"},
	} {
		h.fp.Apps = append(h.fp.Apps, a)
	}
	h.spec("packages: {}\n")
	rt := h.engine().RT
	frag, err := h.mod.Import(context.Background(), rt)
	if err != nil {
		t.Fatal(err)
	}
	sec := frag.Get("packages").Get("flatpak")
	if s := sec.Get("scope"); s == nil || s.Value != "user" {
		t.Fatalf("scope: %v", s)
	}
	install := sec.Get("install")
	var ids []string
	for _, it := range install.Items {
		ids = append(ids, it.Value)
	}
	if !eq(ids, []string{"org.gnome.Builder", "org.gnome.Maps"}) {
		t.Fatalf("imported: %v", ids)
	}
	if len(install.HeadComment) != 1 || !strings.Contains(install.HeadComment[0], "org.mozilla.firefox (system)") {
		t.Fatalf("comment: %v", install.HeadComment)
	}
}

func TestDisabledRemoteIsEnabled(t *testing.T) {
	h := newHarness(t)
	h.fp.Remotes["system"]["flathub"] = flatpak.FlathubURL
	h.fp.Disabled["system/flathub"] = true
	h.spec("packages:\n  flatpak:\n    install:\n      - \"org.mozilla.firefox\"\n")
	p := h.apply()
	if c := p.ByAddr[remote("flathub")]; c.Action != resource.Update || c.Label != "enable" {
		t.Fatalf("remote change: %s %s", c.Action, c.Label)
	}
	exp := []string{
		"sudo flatpak remote-modify --enable --system flathub",
		"sudo flatpak install -y --noninteractive --system flathub org.mozilla.firefox",
	}
	if got := h.flatpakCalls(true); !eq(got, exp) {
		t.Fatalf("mutations:%s", show(got))
	}
	if st, _ := h.state(remote("flathub")); st.String("origin") != "implicit" {
		t.Fatalf("remote state: %v", st)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
}

func TestUpgradeNamed(t *testing.T) {
	h := newHarness(t)
	h.fp.Remotes["system"]["flathub"] = flatpak.FlathubURL
	for _, a := range []*testsys.FlatpakApp{
		{ID: "org.a.A", Scope: "system", Origin: "flathub", Branch: "stable"},
		{ID: "org.b.B", Scope: "system", Origin: "flathub", Branch: "stable"},
		{ID: "org.c.C", Scope: "user", Origin: "flathub", Branch: "beta"},
	} {
		h.fp.Apps = append(h.fp.Apps, a)
	}
	h.fp.Masks["system"] = []string{"org.b.B"}
	h.spec("packages:\n  flatpak:\n    install: []\n")
	e := h.engine()
	if err := h.mod.Upgrade(context.Background(), e.RT, []string{"org.a.A", "org.b.B", "org.c.C", "org.missing.M"}); err != nil {
		t.Fatal(err)
	}
	if got := h.flatpakCalls(true); !eq(got, []string{"sudo flatpak update -y --noninteractive --system org.a.A//stable", "flatpak update -y --noninteractive --user org.c.C//beta"}) {
		t.Fatalf("upgrade:%s", show(got))
	}
}
