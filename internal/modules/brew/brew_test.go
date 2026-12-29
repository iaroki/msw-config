package brew_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/modules/brew"
	"msw/internal/modules/pkgsystem"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

const (
	macBrew   = "/opt/homebrew/bin/brew"
	linuxBrew = "/home/linuxbrew/.linuxbrew/bin/brew"
)

var (
	macos  = facts.Facts{OS: "darwin", Distro: "macos", Arch: "arm64", Hostname: "mac", User: "tester", Home: "/Users/tester", MachineID: "sha256:m"}
	debian = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Hostname: "debian", User: "tester", Home: "/home/tester", SystemPM: "apt", MachineID: "sha256:m"}
	fedora = facts.Facts{OS: "linux", Distro: "fedora", Version: "43", Arch: "amd64", Hostname: "fedora", User: "tester", Home: "/home/tester", SystemPM: "dnf5", MachineID: "sha256:m"}
)

type harness struct {
	t            *testing.T
	dir          string
	facts        facts.Facts
	brew         *testsys.Brew
	apt          *testsys.Apt
	fake         *runner.Fake
	store        *state.Store
	mopts        modules.Options
	http         *http.Client
	installerURL string
	mod          *brew.Mod
}

func newHarness(t *testing.T, f facts.Facts) *harness {
	bin := macBrew
	if f.OS == "linux" {
		bin = linuxBrew
	}
	h := &harness{t: t, dir: t.TempDir(), facts: f, brew: testsys.NewBrew(bin), apt: testsys.NewApt(), fake: &runner.Fake{}}
	h.apt.Wire(h.fake)
	h.brew.Wire(h.fake)
	h.store = &state.Store{Path: filepath.Join(h.dir, "spec.state.yaml")}
	return h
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
	rt := &modules.Runtime{Facts: h.facts, Spec: s, Config: &cfg.Config, Run: h.fake, State: st, Opts: h.mopts, HTTP: h.http, Binary: h.brew.Binary}
	h.mod = brew.New()
	h.mod.InstallerURL = h.installerURL
	h.mod.PollInterval = time.Millisecond
	mods := []modules.Module{h.mod}
	if h.facts.OS == "linux" {
		mods = append([]modules.Module{pkgsystem.New()}, mods...)
	}
	return &engine.Engine{RT: rt, Modules: mods, State: st}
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

func (h *harness) apply() (*engine.Plan, *engine.Report) {
	h.t.Helper()
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := rep.Err(); err != nil {
		h.t.Fatal(err)
	}
	return p, rep
}

func (h *harness) state(a resource.Address) resource.Attrs {
	h.t.Helper()
	st, err := h.store.Load("spec.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	attrs, _ := st.Get(a)
	return attrs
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

func wave(p *engine.Plan, a resource.Address) int {
	for i, w := range p.Waves {
		if slices.Contains(w, a) {
			return i
		}
	}
	return -1
}

func index(cmds []string, s string) int {
	for i, c := range cmds {
		if c == s {
			return i
		}
	}
	return -1
}

func formula(n string) resource.Address { return resource.Addr(brew.Module, n) }
func tap(n string) resource.Address     { return resource.Addr(brew.TapModule, n) }

func TestInstallClassifyAdoptAndIdempotence(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.CatalogFormulae = map[string]string{"neovim": "0.11.5", "ripgrep": "14.1.1", "jq": "1.7.1"}
	h.brew.CatalogCasks = map[string]string{"firefox": "133.0", "font-fira-code-nerd-font": "3.3.0"}
	h.brew.Formulae["jq"] = &testsys.BrewFormula{Version: "1.7.1"}
	h.spec(`packages:
  brew:
    install:
      - "neovim"
      - "ripgrep"
      - "firefox"
      - name: "font-fira-code-nerd-font"
        kind: "cask"
      - "jq"
`)
	p, _ := h.apply()
	want := "create packages.brew:firefox; create packages.brew:font-fira-code-nerd-font; adopt packages.brew:jq; create packages.brew:neovim; create packages.brew:ripgrep"
	if got := summary(p); got != want {
		t.Fatalf("plan:\n got %s\nwant %s", got, want)
	}
	if d := p.ByAddr[formula("firefox")].Detail; d != "cask" {
		t.Fatalf("firefox detail: %q", d)
	}
	cmds := h.fake.Commands()
	for _, c := range []string{
		macBrew + " info --json=v2 firefox neovim ripgrep",
		macBrew + " install --formula neovim ripgrep",
		macBrew + " install --cask firefox font-fira-code-nerd-font",
	} {
		if index(cmds, c) < 0 {
			t.Fatalf("missing %q in %v", c, cmds)
		}
	}
	for _, c := range h.fake.Calls {
		if c.Sudo {
			t.Fatalf("brew ran through sudo: %s", c)
		}
		if c.Mutates && !slices.Contains(c.Env, "HOMEBREW_NO_AUTO_UPDATE=1") {
			t.Fatalf("missing HOMEBREW_NO_AUTO_UPDATE: %s", c)
		}
	}
	if !h.brew.HasCask("firefox") || !h.brew.HasCask("font-fira-code-nerd-font") || !h.brew.HasFormula("neovim") || !h.brew.HasFormula("ripgrep") {
		t.Fatal("packages not installed")
	}
	if st := h.state(formula("firefox")); st.String("kind") != "cask" || st.String("version") != "133.0" || st.String("origin") != "created" {
		t.Fatalf("firefox state: %v", st)
	}
	if st := h.state(formula("jq")); st.String("kind") != "formula" || st.String("origin") != "adopted" || st.String("version") != "1.7.1" {
		t.Fatalf("jq state: %v", st)
	}
	if !h.brew.Formula("jq").OnRequest || index(h.fake.Mutations(), macBrew+" tab --installed-on-request --formula jq") < 0 {
		t.Fatalf("adopted dependency jq not marked installed on request: %v", h.fake.Mutations())
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p2))
	}
}

func TestUnknownNameFailsAlone(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.CatalogFormulae = map[string]string{"neovim": "0.11.5"}
	h.spec("packages:\n  brew:\n    install:\n      - \"neovim\"\n      - \"nosuchthing\"\n")
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || !strings.Contains(rep.Err().Error(), "packages.brew:nosuchthing") {
		t.Fatalf("report: %v", rep.Err())
	}
	if !h.brew.HasFormula("neovim") {
		t.Fatal("neovim not installed")
	}
}

func TestUnknownNameInKnownKindFailsAlone(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.CatalogFormulae = map[string]string{"neovim": "0.11.5", "ripgrep": "14.1.1"}
	h.spec("packages:\n  brew:\n    install:\n      - name: \"neovim\"\n        kind: \"formula\"\n      - name: \"nosuchthing\"\n        kind: \"formula\"\n      - name: \"ripgrep\"\n        kind: \"formula\"\n")
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || !strings.Contains(rep.Err().Error(), "packages.brew:nosuchthing") {
		t.Fatalf("report: %v", rep.Err())
	}
	if !h.brew.HasFormula("neovim") || !h.brew.HasFormula("ripgrep") {
		t.Fatal("one unknown name blocked the others")
	}
	if st := h.state(formula("ripgrep")); st.String("version") != "14.1.1" {
		t.Fatalf("ripgrep state: %v", st)
	}
}

func TestTapOrderingAndUntap(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.CatalogFormulae = map[string]string{"hashicorp/tap/terraform": "1.10.0"}
	h.spec("packages:\n  brew:\n    install:\n      - \"hashicorp/tap/terraform\"\n")
	_, p := h.plan()
	if got := summary(p); got != "create packages.brew:hashicorp/tap/terraform; create packages.brew.tap:hashicorp/tap" {
		t.Fatalf("plan: %s", got)
	}
	if cmds := h.fake.Commands(); slices.ContainsFunc(cmds, func(c string) bool { return strings.Contains(c, "info --json=v2 hashicorp/tap/terraform") }) {
		t.Fatalf("plan looked up a formula of an untapped tap, which taps it: %v", cmds)
	}
	tf, tp := formula("hashicorp/tap/terraform"), tap("hashicorp/tap")
	if wave(p, tp) >= wave(p, tf) {
		t.Fatalf("tap must run before the formula: %v", p.Waves)
	}
	hard := false
	for _, ed := range p.Graph.Deps(tf) {
		if ed.To == tp && ed.Kind == graph.Hard {
			hard = true
		}
	}
	if !hard {
		t.Fatal("no hard edge from formula to tap")
	}
	h.apply()
	m := h.fake.Mutations()
	if i, j := index(m, macBrew+" tap hashicorp/tap"), index(m, macBrew+" install --formula hashicorp/tap/terraform"); i < 0 || j < 0 || i > j {
		t.Fatalf("mutations: %v", m)
	}
	if st := h.state(tp); st.String("origin") != "implicit" {
		t.Fatalf("tap state: %v", st)
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p2))
	}

	h.fake.Reset()
	h.spec("packages:\n  brew:\n    install: []\n")
	p, _ = h.apply()
	if got := summary(p); got != "delete packages.brew:hashicorp/tap/terraform; delete packages.brew.tap:hashicorp/tap" {
		t.Fatalf("removal plan: %s", got)
	}
	m = h.fake.Mutations()
	if i, j := index(m, macBrew+" uninstall --formula hashicorp/tap/terraform"), index(m, macBrew+" untap hashicorp/tap"); i < 0 || j < 0 || i > j {
		t.Fatalf("removal mutations: %v", m)
	}
	if h.brew.HasTap("hashicorp/tap") || h.brew.HasFormula("hashicorp/tap/terraform") {
		t.Fatal("tap or formula left behind")
	}
}

func TestTapStillUsedIsForgotten(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.Taps["owner/extra"] = true
	h.brew.Formulae["owner/extra/tool"] = &testsys.BrewFormula{Version: "2.0", OnRequest: true}
	h.spec("packages:\n  brew:\n    taps:\n      - \"owner/extra\"\n")
	p, _ := h.apply()
	if got := summary(p); got != "adopt packages.brew.tap:owner/extra" {
		t.Fatalf("plan: %s", got)
	}
	h.spec("packages:\n  brew:\n    taps: []\n")
	p, _ = h.apply()
	c := p.ByAddr[tap("owner/extra")]
	if c.Action != resource.Forget || !strings.Contains(c.Detail, "still used by: owner/extra/tool") {
		t.Fatalf("tap change: %s %q", c.Action, c.Detail)
	}
	if !h.brew.HasTap("owner/extra") {
		t.Fatal("used tap was removed")
	}
}

func TestUntrustedTapIsTrustedBeforeInstall(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.TrustGate = true
	h.brew.Taps["asmvik/formulae"] = true
	h.brew.CatalogFormulae = map[string]string{"asmvik/formulae/skhd": "0.3.9", "asmvik/formulae/yabai": "7.1.0", "owner/extra/tool": "1.0"}
	h.spec("packages:\n  brew:\n    taps:\n      - \"owner/extra\"\n    install:\n      - \"asmvik/formulae/skhd\"\n      - \"asmvik/formulae/yabai\"\n      - \"owner/extra/tool\"\n")
	_, p := h.plan()
	want := "create packages.brew:asmvik/formulae/skhd; create packages.brew:asmvik/formulae/yabai; create packages.brew:owner/extra/tool; update packages.brew.tap:asmvik/formulae; create packages.brew.tap:owner/extra"
	if got := summary(p); got != want {
		t.Fatalf("plan: %s", got)
	}
	if c := p.ByAddr[tap("asmvik/formulae")]; c.Label != "adopt+trust" {
		t.Fatalf("tap label: %q", c.Label)
	}
	if c := p.ByAddr[tap("owner/extra")]; c.Label != "tap+trust" {
		t.Fatalf("tap label: %q", c.Label)
	}
	h.apply()
	m := h.fake.Mutations()
	for _, tp := range []string{"asmvik/formulae", "owner/extra"} {
		if i, j := index(m, macBrew+" trust --tap "+tp), slices.IndexFunc(m, func(c string) bool { return strings.HasPrefix(c, macBrew+" install") }); i < 0 || j < 0 || i > j {
			t.Fatalf("%s must be trusted before the install: %v", tp, m)
		}
	}
	if !h.brew.HasFormula("asmvik/formulae/yabai") || !h.brew.HasFormula("owner/extra/tool") {
		t.Fatal("formulae of trusted taps not installed")
	}
	if st := h.state(tap("asmvik/formulae")); st.String("origin") != "implicit" {
		t.Fatalf("tap state: %v", st)
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p2))
	}

	h.fake.Reset()
	h.spec("packages:\n  brew:\n    install: []\n")
	h.apply()
	m = h.fake.Mutations()
	if i, j := index(m, macBrew+" untap owner/extra"), index(m, macBrew+" untrust --tap owner/extra"); i < 0 || j < 0 || i > j {
		t.Fatalf("removal mutations: %v", m)
	}
	if h.brew.TrustedTaps["owner/extra"] {
		t.Fatal("trust left behind for an untapped tap")
	}
}

func TestFormulaOfUntrustedTapIsAdopted(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.TrustGate = true
	h.brew.Taps["asmvik/formulae"] = true
	h.brew.CatalogFormulae = map[string]string{"asmvik/formulae/skhd": "0.3.9", "asmvik/formulae/yabai": "7.1.16"}
	h.brew.Formulae["asmvik/formulae/skhd"] = &testsys.BrewFormula{Version: "0.3.9", OnRequest: true}
	h.brew.Formulae["asmvik/formulae/yabai"] = &testsys.BrewFormula{Version: "7.1.16"}
	h.spec("packages:\n  brew:\n    install:\n      - \"asmvik/formulae/skhd\"\n      - \"asmvik/formulae/yabai\"\n")
	_, p := h.plan()
	want := "adopt packages.brew:asmvik/formulae/skhd; adopt packages.brew:asmvik/formulae/yabai; update packages.brew.tap:asmvik/formulae"
	if got := summary(p); got != want {
		t.Fatalf("plan: %s", got)
	}
	h.apply()
	m := h.fake.Mutations()
	if slices.ContainsFunc(m, func(c string) bool { return strings.HasPrefix(c, macBrew+" install") }) {
		t.Fatalf("installed formulae must not be installed again: %v", m)
	}
	if i, j := index(m, macBrew+" trust --tap asmvik/formulae"), index(m, macBrew+" tab --installed-on-request --formula asmvik/formulae/yabai"); i < 0 || j < 0 || i > j {
		t.Fatalf("the dependency must be marked after the trust: %v", m)
	}
	if st := h.state(formula("asmvik/formulae/skhd")); st.String("origin") != "adopted" || st.String("version") != "0.3.9" {
		t.Fatalf("skhd state: %v", st)
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p2))
	}
}

func TestTrustedFormulaKeepsTapUntrusted(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.TrustGate = true
	h.brew.Taps["d12frosted/emacs-plus"] = true
	h.brew.TrustedItems["d12frosted/emacs-plus/emacs-plus@30"] = true
	h.brew.CatalogFormulae = map[string]string{"d12frosted/emacs-plus/emacs-plus@30": "30.1"}
	h.spec("packages:\n  brew:\n    install:\n      - \"d12frosted/emacs-plus/emacs-plus@30\"\n")
	h.apply()
	if slices.ContainsFunc(h.fake.Mutations(), func(c string) bool { return strings.Contains(c, " trust ") }) {
		t.Fatalf("a formula trusted by name must not widen trust to its tap: %v", h.fake.Mutations())
	}
	if !h.brew.HasFormula("d12frosted/emacs-plus/emacs-plus@30") {
		t.Fatal("formula not installed")
	}
}

func TestPinAndUnpin(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.CatalogFormulae = map[string]string{"terraform-ls": "0.36.0", "go": "1.27.1"}
	h.brew.Formulae["go"] = &testsys.BrewFormula{Version: "1.27.1", OnRequest: true, Pinned: true}
	h.spec("packages:\n  brew:\n    install:\n      - name: \"terraform-ls\"\n        hold: true\n      - \"go\"\n")
	h.apply()
	m := h.fake.Mutations()
	if i, j := index(m, macBrew+" install --formula terraform-ls"), index(m, macBrew+" pin terraform-ls"); i < 0 || j < 0 || i > j {
		t.Fatalf("mutations: %v", m)
	}
	if !h.brew.Formula("terraform-ls").Pinned || !h.brew.Formula("go").Pinned {
		t.Fatal("pins wrong after first apply")
	}
	if !h.state(formula("terraform-ls")).Bool("pinned") {
		t.Fatal("pin not recorded")
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}

	h.fake.Reset()
	h.spec("packages:\n  brew:\n    install:\n      - \"terraform-ls\"\n      - \"go\"\n")
	p, _ := h.apply()
	if got := summary(p); got != "update packages.brew:terraform-ls" || p.ByAddr[formula("terraform-ls")].Label != "unpin" {
		t.Fatalf("unpin plan: %s", got)
	}
	if got := h.fake.Mutations(); !slices.Equal(got, []string{macBrew + " unpin terraform-ls"}) {
		t.Fatalf("unpin mutations: %v", got)
	}
	if h.brew.Formula("terraform-ls").Pinned || !h.brew.Formula("go").Pinned {
		t.Fatal("unpin touched the wrong formula")
	}
}

func TestCaskCannotBePinned(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.CatalogCasks = map[string]string{"firefox": "133.0"}
	for _, body := range []string{
		"packages:\n  brew:\n    install:\n      - name: \"firefox\"\n        kind: \"cask\"\n        hold: true\n",
		"packages:\n  brew:\n    install:\n      - name: \"firefox\"\n        hold: true\n",
	} {
		h.spec(body)
		_, err := h.engine().Plan(context.Background())
		if err == nil || !strings.Contains(err.Error(), "casks cannot be pinned") {
			t.Fatalf("plan error: %v", err)
		}
	}
}

func TestRemovalBlockedByUses(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.Formulae["wget"] = &testsys.BrewFormula{Version: "1.25", OnRequest: true, Deps: []string{"openssl@3"}}
	h.brew.Formulae["openssl@3"] = &testsys.BrewFormula{Version: "3.4.0"}
	h.brew.Formulae["htop"] = &testsys.BrewFormula{Version: "3.3.0", OnRequest: true}
	h.spec("settings:\n  packages:\n    autoremove: true\npackages:\n  brew:\n    remove:\n      - \"openssl@3\"\n      - \"htop\"\n")
	e, p := h.plan()
	if got := summary(p); got != "remove packages.brew:htop; remove packages.brew:openssl@3 [blocked]" {
		t.Fatalf("plan: %s", got)
	}
	if b := p.ByAddr[formula("openssl@3")].Blocked; b != "still needed by: wget" {
		t.Fatalf("blocked: %q", b)
	}
	if _, err := e.Apply(context.Background(), p, h.store, nil, nil); !errors.Is(err, engine.ErrBlocked) {
		t.Fatalf("apply: %v", err)
	}
	if !h.brew.HasFormula("htop") || !h.brew.HasFormula("openssl@3") {
		t.Fatal("a blocked apply removed packages")
	}

	h.spec("settings:\n  packages:\n    autoremove: true\npackages:\n  brew:\n    remove:\n      - \"h*\"\n")
	h.fake.Reset()
	p, _ = h.apply()
	if got := summary(p); got != "remove packages.brew:htop" {
		t.Fatalf("plan: %s", got)
	}
	if got := h.fake.Mutations(); !slices.Equal(got, []string{macBrew + " uninstall --formula htop", macBrew + " autoremove"}) {
		t.Fatalf("mutations: %v", got)
	}
	if h.brew.HasFormula("htop") {
		t.Fatal("htop still installed")
	}
}

func TestExclusiveKeepsDependencies(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.Formulae["wget"] = &testsys.BrewFormula{Version: "1.25", OnRequest: true, Deps: []string{"openssl@3"}}
	h.brew.Formulae["openssl@3"] = &testsys.BrewFormula{Version: "3.4.0"}
	h.brew.Formulae["htop"] = &testsys.BrewFormula{Version: "3.3.0", OnRequest: true}
	h.brew.Casks["firefox"] = &testsys.BrewCask{Version: "133.0"}
	h.spec("packages:\n  brew:\n    exclusive: true\n    install:\n      - \"wget\"\n")
	p, _ := h.apply()
	if got := summary(p); got != "remove packages.brew:firefox; remove packages.brew:htop; adopt packages.brew:wget" {
		t.Fatalf("plan: %s", got)
	}
	if !h.brew.HasFormula("openssl@3") || h.brew.HasCask("firefox") {
		t.Fatal("exclusive removed a dependency or kept an unlisted cask")
	}
}

func TestBootstrapInjectsPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		f    facts.Facts
		want []string
	}{
		{debian, []string{"build-essential", "procps", "curl", "file", "git"}},
		{fedora, []string{"@development-tools", "procps-ng", "curl", "file", "git"}},
		{macos, nil},
	} {
		h := newHarness(t, tc.f)
		h.brew.Present = false
		h.spec("packages:\n  brew:\n    init: true\n    install:\n      - \"neovim\"\n")
		e := h.engine()
		if ok, reason := h.mod.Supported(e.RT); !ok {
			t.Fatalf("%s: unsupported: %s", tc.f.Distro, reason)
		}
		ds, err := h.mod.Desired(e.RT)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, inj := range ds.Injections {
			if inj.From != formula(brew.BootstrapID) || inj.Addr.Module != "packages.system" {
				t.Fatalf("%s: injection %+v", tc.f.Distro, inj)
			}
			got = append(got, inj.Addr.ID)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s: injections %v, want %v", tc.f.Distro, got, tc.want)
		}
	}
}

func TestLinuxBootstrapApply(t *testing.T) {
	const script = "#!/bin/bash\necho installing Homebrew\n"
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte(script))
	}))
	defer srv.Close()
	h := newHarness(t, debian)
	h.brew.Present = false
	h.brew.CatalogFormulae = map[string]string{"neovim": "0.11.5"}
	h.http = srv.Client()
	h.installerURL = srv.URL + "/{ref}/install.sh"
	h.spec("settings:\n  brew:\n    installer_ref: \"abc123\"\npackages:\n  brew:\n    init: true\n    install:\n      - \"neovim\"\n")
	_, p := h.plan()
	boot, nv := formula(brew.BootstrapID), formula("neovim")
	if c := p.ByAddr[boot]; c == nil || c.Action != resource.Create || c.Label != "bootstrap" {
		t.Fatalf("bootstrap change: %+v", c)
	}
	for _, pkg := range []string{"build-essential", "procps", "curl", "file", "git"} {
		a := resource.Addr("packages.system", pkg)
		if c := p.ByAddr[a]; c == nil || c.Action != resource.Create {
			t.Fatalf("%s not planned: %s", a, summary(p))
		}
		if wave(p, a) >= wave(p, boot) {
			t.Fatalf("%s must run before the bootstrap: %v", a, p.Waves)
		}
	}
	if wave(p, boot) >= wave(p, nv) {
		t.Fatalf("bootstrap must run before neovim: %v", p.Waves)
	}

	_, rep := h.apply()
	if !slices.Equal(paths, []string{"/abc123/install.sh"}) {
		t.Fatalf("installer requests: %v", paths)
	}
	if h.brew.Installer != script {
		t.Fatalf("installer content: %q", h.brew.Installer)
	}
	var bash runner.Cmd
	seq := []string{}
	for _, c := range h.fake.Calls {
		if !c.Mutates {
			continue
		}
		switch {
		case c.Argv[0] == "apt-get" && c.Argv[1] == "install":
			seq = append(seq, "apt-get install")
		case c.Argv[0] == "/bin/bash":
			bash = c
			seq = append(seq, "installer")
		case c.Argv[0] == linuxBrew:
			seq = append(seq, "brew "+strings.Join(c.Argv[1:], " "))
		}
	}
	if !slices.Equal(seq, []string{"apt-get install", "installer", "brew install --formula neovim"}) {
		t.Fatalf("sequence: %v", seq)
	}
	if !slices.Contains(bash.Env, "NONINTERACTIVE=1") || !bash.Stream || bash.Sudo {
		t.Fatalf("installer command: %+v", bash)
	}
	if _, err := os.Stat(bash.Argv[1]); !os.IsNotExist(err) {
		t.Fatalf("installer temp file left behind: %v", err)
	}
	if !slices.ContainsFunc(rep.Notices, func(n string) bool { return strings.Contains(n, linuxBrew+" shellenv") }) {
		t.Fatalf("notices: %v", rep.Notices)
	}
	if _, p2 := h.plan(); p2.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p2))
	}
}

func TestMacBootstrapNeedsCommandLineTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#!/bin/bash\n"))
	}))
	defer srv.Close()
	h := newHarness(t, macos)
	h.brew.Present, h.brew.CLT = false, false
	h.brew.CatalogFormulae = map[string]string{"neovim": "0.11.5"}
	h.http = srv.Client()
	h.installerURL = srv.URL + "/{ref}/install.sh"
	h.spec("packages:\n  brew:\n    init: true\n    install:\n      - \"neovim\"\n")

	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || rep.Skipped != 1 || !strings.Contains(rep.Err().Error(), `"xcode-select --install"`) {
		t.Fatalf("auto mode: failed=%d skipped=%d err=%v", rep.Failed, rep.Skipped, rep.Err())
	}
	if h.brew.Present {
		t.Fatal("brew installed without the Command Line Tools")
	}

	h.fake.Reset()
	h.brew.CLTAfter = 2
	h.mopts.Interactive = true
	h.apply()
	cmds := h.fake.Commands()
	if i := index(cmds, "xcode-select --install"); i < 0 || !h.brew.Present || !h.brew.HasFormula("neovim") {
		t.Fatalf("interactive bootstrap: %v", cmds)
	}
	polls := 0
	for _, c := range cmds {
		if c == "xcode-select -p" {
			polls++
		}
	}
	if polls < 3 {
		t.Fatalf("expected polling, got %d checks: %v", polls, cmds)
	}
}

func TestUnsupportedWithoutBrew(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.Present = false
	h.spec("packages:\n  brew:\n    install:\n      - \"neovim\"\n")
	_, p := h.plan()
	if len(p.SkippedModules) != 1 || !strings.Contains(p.SkippedModules[0].Reason, "init: true") {
		t.Fatalf("skipped: %+v", p.SkippedModules)
	}
}

func TestUpgrade(t *testing.T) {
	h := newHarness(t, macos)
	h.spec("packages:\n  brew:\n    install: []\nupdate:\n  greedy: true\n")
	e := h.engine()
	if err := h.mod.Upgrade(context.Background(), e.RT, nil); err != nil {
		t.Fatal(err)
	}
	if got := h.fake.Mutations(); !slices.Equal(got, []string{macBrew + " update", macBrew + " upgrade --greedy"}) {
		t.Fatalf("mutations: %v", got)
	}
}

func TestUpgradeNamed(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.Formulae["neovim"] = &testsys.BrewFormula{Version: "0.10", OnRequest: true}
	h.brew.Formulae["jq"] = &testsys.BrewFormula{Version: "1.7", OnRequest: true, Pinned: true}
	h.brew.Casks["firefox"] = &testsys.BrewCask{Version: "130"}
	h.spec("packages:\n  brew:\n    install: []\n")
	e := h.engine()
	if err := h.mod.Upgrade(context.Background(), e.RT, []string{"neovim", "jq", "firefox", "missing"}); err != nil {
		t.Fatal(err)
	}
	want := []string{macBrew + " update", macBrew + " upgrade --formula neovim", macBrew + " upgrade --cask firefox"}
	if got := h.fake.Mutations(); !slices.Equal(got, want) {
		t.Fatalf("mutations:\n got %v\nwant %v", got, want)
	}
	h.fake.Reset()
	if err := h.mod.Upgrade(context.Background(), e.RT, []string{"jq"}); err != nil || len(h.fake.Mutations()) != 0 {
		t.Fatalf("only a pinned formula: %v %v", err, h.fake.Mutations())
	}
}

func TestImportListsOnlyTopLevelInstalls(t *testing.T) {
	h := newHarness(t, macos)
	h.brew.Formulae["pass-otp"] = &testsys.BrewFormula{Version: "1.2", OnRequest: true, Deps: []string{"pass"}}
	h.brew.Formulae["pass"] = &testsys.BrewFormula{Version: "1.7", OnRequest: true, Deps: []string{"gnupg"}}
	h.brew.Formulae["gnupg"] = &testsys.BrewFormula{Version: "2.4"}
	h.brew.Formulae["jq"] = &testsys.BrewFormula{Version: "1.7", OnRequest: true, Pinned: true}
	h.brew.Casks["alacritty"] = &testsys.BrewCask{Version: "0.15"}
	h.spec("packages:\n  brew:\n    install: []\n")
	e := h.engine()
	frag, err := h.mod.Import(context.Background(), e.RT)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range frag.Lookup("packages", "brew", "install").Items {
		if it.IsMap() {
			got = append(got, it.Get("name").Value+" (hold)")
			continue
		}
		got = append(got, it.Value)
	}
	if strings.Join(got, ",") != "alacritty,jq (hold),pass-otp" {
		t.Fatalf("import = %v, want only top-level installs", got)
	}
}

func TestSkippedBrewInjectsNothing(t *testing.T) {
	h := newHarness(t, debian)
	h.brew.Present = false
	h.spec("packages:\n  brew:\n    init: true\n    install:\n      - \"neovim\"\n")
	e := h.engine()
	e.Opts.Skips = resource.Selectors{resource.MustSelector("packages.brew")}
	p, err := e.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p.HasChanges() {
		t.Fatalf("skipped brew still planned: %s", summary(p))
	}
	if _, p = h.plan(); !strings.Contains(summary(p), "packages.system:build-essential") {
		t.Fatalf("unskipped plan lacks prerequisites: %s", summary(p))
	}
}
