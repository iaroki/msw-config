package pkgsystem_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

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

var (
	debian = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Hostname: "debian", User: "tester", Home: "/home/tester", SystemPM: "apt", MachineID: "sha256:m"}
	fedora = facts.Facts{OS: "linux", Distro: "fedora", Version: "43", Arch: "x86_64", Hostname: "fedora", User: "tester", Home: "/home/tester", SystemPM: "dnf5", MachineID: "sha256:m"}
)

type harness struct {
	t     *testing.T
	dir   string
	facts facts.Facts
	apt   *testsys.Apt
	fake  *runner.Fake
	store *state.Store
	mopts modules.Options
}

func newHarness(t *testing.T, f facts.Facts) *harness {
	h := &harness{t: t, dir: t.TempDir(), facts: f, apt: testsys.NewApt(), fake: &runner.Fake{}}
	if f.SystemPM == "apt" {
		h.apt.Wire(h.fake)
	}
	h.store = &state.Store{Path: filepath.Join(h.dir, "spec.state.yaml")}
	return h
}

func (h *harness) spec(body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "spec.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) plan() (*engine.Engine, *engine.Plan) {
	h.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(h.dir, "spec.yaml"), spec.Options{Facts: h.facts})
	if err != nil {
		h.t.Fatal(err)
	}
	cfg, err := config.Resolve(nil, func(string) string { return "" }, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	st, err := h.store.Load("spec.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	rt := &modules.Runtime{Facts: h.facts, Spec: s, Config: &cfg.Config, Run: h.fake, State: st, Opts: h.mopts}
	e := &engine.Engine{RT: rt, Modules: []modules.Module{pkgsystem.New()}, State: st}
	p, err := e.Plan(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return e, p
}

// apply plans and applies, and returns the plan and the apply error.
func (h *harness) apply() (*engine.Plan, error) {
	h.t.Helper()
	e, p := h.plan()
	h.fake.Reset()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		return p, err
	}
	return p, rep.Err()
}

func (h *harness) mustApply() *engine.Plan {
	h.t.Helper()
	p, err := h.apply()
	if err != nil {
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

func pkg(n string) resource.Address { return resource.Addr(pkgsystem.Module, n) }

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

func TestHoldOnNewerThanRepoIsNotADowngrade(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["terraform"] = &testsys.AptPkg{Version: "1.9.9-1", Auto: true}
	h.apt.Available["terraform"] = []string{"1.9.8-1"}
	h.spec("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.9.*\"\n        hold: true\n")
	p := h.mustApply()
	c := p.ByAddr[pkg("terraform")]
	if c.Action != resource.Update || c.Label != "adopt+update" || c.Downgrade || c.Blocked != "" {
		t.Fatalf("change: %s %s downgrade=%v blocked=%q", c.Action, c.Label, c.Downgrade, c.Blocked)
	}
	if got := h.fake.Mutations(); !slices.Equal(got, []string{"sudo apt-mark manual terraform", "sudo apt-mark hold terraform"}) {
		t.Fatalf("mutations: %v", got)
	}
	if p := h.apt.Get("terraform"); p.Version != "1.9.9-1" || !p.Held || p.Auto {
		t.Fatalf("terraform: %+v", p)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
}

func TestPinResolvedAfterRefreshNeedsAllowDowngrade(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["terraform"] = &testsys.AptPkg{Version: "1.10.0-1"}
	h.fake.OnFunc("apt-get update", func(runner.Cmd) (runner.Output, error) {
		h.apt.Available["terraform"] = []string{"1.10.0-1", "1.9.8-1"}
		return runner.Output{}, nil
	})
	h.spec("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.9.*\"\n")
	_, p := h.plan()
	c := p.ByAddr[pkg("terraform")]
	if c.Blocked != "" || !strings.Contains(c.Detail, "resolved after the cache refresh") {
		t.Fatalf("plan with an empty cache: blocked=%q detail=%q", c.Blocked, c.Detail)
	}
	if slices.ContainsFunc(h.fake.Calls, func(c runner.Cmd) bool { return c.Sudo }) {
		t.Fatalf("plan ran sudo: %v", h.fake.Commands())
	}
	if _, err := h.apply(); err == nil || !strings.Contains(err.Error(), "--allow-downgrade") {
		t.Fatalf("apply without --allow-downgrade: %v", err)
	}
	if v := h.apt.Get("terraform").Version; v != "1.10.0-1" {
		t.Fatalf("downgraded without --allow-downgrade: %s", v)
	}
	h.mopts.AllowDowngrade = true
	h.mustApply()
	if v := h.apt.Get("terraform").Version; v != "1.9.8-1" {
		t.Fatalf("terraform %s, want 1.9.8-1", v)
	}
	if !slices.Contains(h.fake.Mutations(), "sudo apt-get install -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold --allow-downgrades terraform=1.9.8-1") {
		t.Fatalf("mutations: %v", h.fake.Mutations())
	}
}

func TestUnavailablePackageFailsAlone(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Unavailable["nosuch"] = true
	h.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"nosuch\"\n      - \"vim\"\n")
	_, err := h.apply()
	if err == nil || !strings.Contains(err.Error(), "nosuch") || strings.Contains(err.Error(), "packages.system:htop") {
		t.Fatalf("apply error: %v", err)
	}
	if !h.apt.Has("htop") || !h.apt.Has("vim") {
		t.Fatal("one unavailable package blocked the others")
	}
	if _, ok := h.state(pkg("htop")); !ok {
		t.Fatal("htop not recorded")
	}
	if _, ok := h.state(pkg("nosuch")); ok {
		t.Fatal("failed package recorded")
	}
}

func TestFailedInstallKeepsHold(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["terraform"] = &testsys.AptPkg{Version: "1.10.0-1", Held: true}
	h.apt.Available["terraform"] = []string{"1.10.1-1"}
	h.apt.Unavailable["terraform"] = true
	h.spec("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.10.1-*\"\n        hold: true\n")
	if _, err := h.apply(); err == nil {
		t.Fatal("apply succeeded")
	}
	if p := h.apt.Get("terraform"); !p.Held || p.Version != "1.10.0-1" {
		t.Fatalf("terraform after a failed install: %+v", p)
	}
	m := h.fake.Mutations()
	if i, j := slices.Index(m, "sudo apt-mark unhold terraform"), slices.Index(m, "sudo apt-mark hold terraform"); i < 0 || j < i {
		t.Fatalf("mutations: %v", m)
	}
}

func TestForeignHoldKeptAcrossPinChange(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["terraform"] = &testsys.AptPkg{Version: "1.9.8-1", Held: true}
	h.apt.Available["terraform"] = []string{"1.10.1-1", "1.9.8-1"}
	h.spec("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.10.*\"\n")
	h.mustApply()
	if p := h.apt.Get("terraform"); p.Version != "1.10.1-1" || !p.Held {
		t.Fatalf("terraform: %+v", p)
	}
	if st, _ := h.state(pkg("terraform")); st.Bool("held") {
		t.Fatalf("a hold msw did not set recorded as managed: %v", st)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
}

func TestHeldPackageReleasedBeforeRemoval(t *testing.T) {
	h := newHarness(t, debian)
	h.spec("packages:\n  system:\n    install:\n      - name: \"htop\"\n        hold: true\n")
	h.mustApply()
	if !h.apt.Get("htop").Held {
		t.Fatal("htop not held")
	}
	h.spec("packages:\n  system:\n    install: []\n")
	p := h.mustApply()
	if got := summary(p); got != "delete packages.system:htop" {
		t.Fatalf("plan: %s", got)
	}
	if m := h.fake.Mutations(); len(m) != 2 || m[0] != "sudo apt-mark unhold htop" || !strings.Contains(m[1], "apt-get remove") {
		t.Fatalf("mutations: %v", m)
	}
	if h.apt.Has("htop") {
		t.Fatal("htop still installed")
	}
}

func TestPrivilegeToolBlocked(t *testing.T) {
	h := newHarness(t, debian)
	h.mopts.AllowCollateral = true
	h.apt.Installed["sudo"] = &testsys.AptPkg{Version: "1.9.16", Priority: "optional"}
	h.apt.Installed["libsudo-plugin"] = &testsys.AptPkg{Version: "1.0", RDeps: []string{"sudo"}}
	h.spec("packages:\n  system:\n    remove:\n      - \"libsudo-plugin\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("libsudo-plugin")]; !strings.Contains(c.Blocked, "sudo is the privilege tool") {
		t.Fatalf("collateral removal of sudo: %q", c.Blocked)
	}

	h.spec("packages:\n  system:\n    install:\n      - \"sudo\"\n")
	h.mustApply()
	h.spec("packages:\n  system:\n    install: []\n")
	_, p = h.plan()
	if c := p.ByAddr[pkg("sudo")]; c.Action != resource.Delete || !strings.Contains(c.Blocked, "privilege tool") {
		t.Fatalf("dropping sudo from the spec: %s %q", c.Action, c.Blocked)
	}
}

func TestGuardedRemovals(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["gnome-tour"] = &testsys.AptPkg{Version: "1"}
	h.apt.Installed["gnome-base"] = &testsys.AptPkg{Version: "1", Priority: "required", Essential: true}
	h.apt.Installed["libc6"] = &testsys.AptPkg{Version: "2.41", Priority: "required"}
	h.spec("packages:\n  system:\n    remove:\n      - \"gnome-*\"\n      - \"libc6\"\n")
	e, p := h.plan()
	if got := summary(p); got != "remove packages.system:gnome-tour; remove packages.system:libc6 [blocked]" {
		t.Fatalf("plan: %s", got)
	}
	if c := p.ByAddr[pkg("libc6")]; c.Blocked != "libc6 has priority required" {
		t.Fatalf("libc6: %q", c.Blocked)
	}
	if c := p.ByAddr[pkg("gnome-base")]; c.Action != resource.Noop || c.Detail != "kept: gnome-base is Essential" {
		t.Fatalf("gnome-base: %s %q", c.Action, c.Detail)
	}
	if n := e.RT.Notices(); len(n) != 1 || !strings.Contains(n[0], "kept gnome-base") {
		t.Fatalf("notices: %v", n)
	}
}

func TestExclusiveTopLevelOnly(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	h.apt.Installed["vim"] = &testsys.AptPkg{Version: "2:9.1-1"}
	h.apt.Installed["libbar"] = &testsys.AptPkg{Version: "1.0", Auto: true, RDeps: []string{"htop"}}
	h.apt.Installed["base-files"] = &testsys.AptPkg{Version: "13.5", Priority: "required", Essential: true}
	h.spec("packages:\n  system:\n    exclusive: true\n    install:\n      - \"htop\"\n")
	_, p := h.plan()
	if got := summary(p); got != "adopt packages.system:htop; remove packages.system:vim" {
		t.Fatalf("plan: %s", got)
	}
	if c := p.ByAddr[pkg("vim")]; c.Detail != "not in spec (exclusive)" {
		t.Fatalf("vim: %q", c.Detail)
	}
}

func TestCollateralTakingSpecPackageBlocked(t *testing.T) {
	h := newHarness(t, debian)
	h.mopts.AllowCollateral = true
	h.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	h.apt.Installed["libbar"] = &testsys.AptPkg{Version: "1.0", Auto: true, RDeps: []string{"htop"}}
	h.spec("packages:\n  system:\n    install:\n      - \"htop\"\n    remove:\n      - \"libbar\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("libbar")]; c.Blocked != "collateral removal: htop is installed by the spec" {
		t.Fatalf("libbar: %q", c.Blocked)
	}
}

func TestForeignArchPackage(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["steam"] = &testsys.AptPkg{Version: "1:1.0.0.81", Auto: true}
	h.spec("packages:\n  system:\n    install:\n      - \"steam:i386\"\n")
	h.mustApply()
	if got := h.fake.Mutations(); !slices.Equal(got, []string{"sudo apt-mark manual steam:i386"}) {
		t.Fatalf("mutations: %v", got)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
	h.spec("packages:\n  system:\n    install: []\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("steam:i386")]; c.Action != resource.Delete || len(c.Collateral) != 0 || c.Blocked != "" {
		t.Fatalf("removal: %s collateral=%v blocked=%q", c.Action, c.Collateral, c.Blocked)
	}
}

// dnf simulates the rpm database, versionlock and comps groups for dnf5.
type dnf struct {
	installed    map[string]string
	locked       map[string]bool
	groups       map[string]bool
	environments map[string]bool
	user         map[string]bool
	// protects maps a package to the protected package that removing it would take along.
	protects map[string]string
	// members are the packages a group removal takes.
	members map[string][]string
	// available lists what the repos offer; nil offers everything.
	available map[string]bool
	// provides maps a name to the installed package that provides it.
	provides map[string]string
	// conflicts lists what installing a package erases; without --allowerasing the install fails.
	conflicts map[string][]string
	// failSwap makes dnf swap fail.
	failSwap string
}

func (d *dnf) offers(name string) bool { return d.available == nil || d.available[name] }

// resolve checks an install of names like dnf: what nothing matches, and what --allowerasing erases.
func (d *dnf) resolve(argv []string) (names, missing, erased []string, conflict string) {
	allow := slices.Contains(argv, "--allowerasing")
	for _, a := range argv {
		if strings.HasPrefix(a, "-") {
			continue
		}
		names = append(names, a)
		if !d.offers(a) {
			missing = append(missing, a)
			continue
		}
		for _, x := range d.conflicts[a] {
			if _, ok := d.installed[x]; !ok {
				continue
			}
			if !allow {
				conflict = "Problem: problem with installed package " + x + " conflicts with " + a + " provided by " + a + "\n  (try to add '--allowerasing' to command line to replace conflicting packages)\n"
			}
			erased = append(erased, x)
		}
	}
	return names, missing, erased, conflict
}

func (d *dnf) table(install, remove []string, replacing map[string]bool) string {
	b := "Package  Arch  Version  Repository  Size\nInstalling:\n"
	for _, n := range install {
		b += " " + n + "  x86_64  1.0-1.fc45  updates  1 KiB\n"
	}
	for _, n := range remove {
		if replacing[n] {
			b += "   replacing " + n + "  x86_64  " + d.installed[n] + "  updates  1 KiB\n"
		}
	}
	b += "Removing:\n"
	for _, n := range remove {
		if !replacing[n] {
			b += " " + n + "  x86_64  " + d.installed[n] + "  updates  1 KiB\n"
		}
	}
	return b + "\nTransaction Summary:\n Installing: 1 package\nOperation aborted by the user.\n"
}

func failed(c runner.Cmd, msg string) (runner.Output, error) {
	return runner.Output{Code: 1, Stderr: []byte(msg)}, &runner.ExitError{Cmd: c.String(), Code: 1, Stderr: msg}
}

func noMatch(missing []string) string {
	msg := "Failed to resolve the transaction:\n"
	for _, n := range missing {
		msg += "No match for argument: " + n + "\n"
	}
	return msg + "You can try to add to command line:\n  --skip-unavailable to skip unavailable packages\n"
}

func (d *dnf) wire(f *runner.Fake) {
	out := func(s string) (runner.Output, error) { return runner.Output{Stdout: []byte(s)}, nil }
	f.OnFunc("rpm -qa", func(runner.Cmd) (runner.Output, error) {
		var b strings.Builder
		for _, n := range sortedKeys(d.installed) {
			b.WriteString(n + "\t0:" + d.installed[n] + "\n")
		}
		return out(b.String())
	})
	f.OnFunc("rpm -q --whatprovides", func(c runner.Cmd) (runner.Output, error) {
		name := c.Argv[len(c.Argv)-1]
		if p := d.provides[name]; p != "" {
			if _, ok := d.installed[p]; ok {
				return out(p + "\n")
			}
		}
		return runner.Output{Code: 1, Stdout: []byte("no package provides " + name + "\n")}, &runner.ExitError{Cmd: c.String(), Code: 1}
	})
	f.OnFunc("dnf5 versionlock list", func(runner.Cmd) (runner.Output, error) {
		var b strings.Builder
		for _, n := range sortedKeys(d.locked) {
			b.WriteString("# Added by 'versionlock add' command\nPackage name: " + n + "\nevr = " + d.installed[n] + "\n\n")
		}
		return out(b.String())
	})
	f.OnFunc("dnf5 versionlock add", func(c runner.Cmd) (runner.Output, error) {
		for _, n := range c.Argv[3:] {
			d.locked[n] = true
		}
		return out("")
	})
	f.OnFunc("dnf5 group list", func(runner.Cmd) (runner.Output, error) {
		b := "ID                   Name                Installed\n"
		for _, g := range sortedKeys(d.groups) {
			b += g + "    Some Group    yes\n"
		}
		return out(b)
	})
	f.OnFunc("dnf5 environment list", func(runner.Cmd) (runner.Output, error) {
		b := "ID                   Name                Installed\n"
		for _, g := range sortedKeys(d.environments) {
			b += g + "    Some Environment    yes\n"
		}
		return out(b)
	})
	f.OnFunc("dnf5 repoquery --userinstalled", func(runner.Cmd) (runner.Output, error) {
		return out(strings.Join(sortedKeys(d.user), "\n"))
	})
	f.OnFunc("dnf5 install", func(c runner.Cmd) (runner.Output, error) {
		names, missing, erased, conflict := d.resolve(c.Argv[2:])
		switch {
		case len(missing) > 0:
			return failed(c, noMatch(missing))
		case conflict != "":
			return failed(c, "Failed to resolve the transaction:\n"+conflict)
		}
		for _, x := range erased {
			delete(d.installed, x)
		}
		for _, a := range names {
			if strings.HasPrefix(a, "@") {
				d.groups[strings.TrimPrefix(a, "@")] = true
			} else {
				d.installed[a] = "1.0-1.fc43"
			}
		}
		return out("")
	})
	f.OnFunc("dnf5 install --assumeno", func(c runner.Cmd) (runner.Output, error) {
		names, missing, erased, conflict := d.resolve(c.Argv[3:])
		switch {
		case len(missing) > 0:
			return failed(c, noMatch(missing))
		case conflict != "":
			return failed(c, "Failed to resolve the transaction:\n"+conflict)
		}
		replacing := map[string]bool{}
		for _, x := range erased {
			replacing[x] = true
		}
		return runner.Output{Code: 1, Stdout: []byte(d.table(names, erased, replacing))}, &runner.ExitError{Cmd: c.String(), Code: 1}
	})
	f.OnFunc("dnf5 swap --assumeno", func(c runner.Cmd) (runner.Output, error) {
		pos := slices.DeleteFunc(slices.Clone(c.Argv[3:]), func(a string) bool { return strings.HasPrefix(a, "-") })
		old, name := pos[0], pos[1]
		_, missing, erased, _ := d.resolve(append(slices.Clone(c.Argv[3:len(c.Argv)-2]), name))
		if len(missing) > 0 {
			return failed(c, noMatch(missing))
		}
		remove := append([]string{old}, slices.DeleteFunc(erased, func(x string) bool { return x == old })...)
		replacing := map[string]bool{}
		for _, x := range remove[1:] {
			replacing[x] = true
		}
		return runner.Output{Code: 1, Stdout: []byte(d.table([]string{name}, remove, replacing))}, &runner.ExitError{Cmd: c.String(), Code: 1}
	})
	f.OnFunc("dnf5 swap -y", func(c runner.Cmd) (runner.Output, error) {
		if d.failSwap != "" {
			return failed(c, d.failSwap)
		}
		pos := slices.DeleteFunc(slices.Clone(c.Argv[3:]), func(a string) bool { return strings.HasPrefix(a, "-") })
		old, name := pos[0], pos[1]
		_, missing, erased, _ := d.resolve(append(slices.Clone(c.Argv[3:len(c.Argv)-2]), name))
		if len(missing) > 0 {
			return failed(c, noMatch(missing))
		}
		delete(d.installed, old)
		for _, x := range erased {
			delete(d.installed, x)
		}
		d.installed[name] = "1.0-1.fc45"
		return out("")
	})
	f.OnFunc("dnf5 remove --assumeno", func(c runner.Cmd) (runner.Output, error) {
		var protected []string
		for _, a := range c.Argv[3:] {
			if p := d.protects[a]; p != "" {
				protected = append(protected, p)
			}
		}
		if len(protected) > 0 {
			msg := "Failed to resolve the transaction:\nProblem: The operation would result in removing the following protected packages: " + strings.Join(protected, ", ") + "\n"
			return runner.Output{Code: 1, Stderr: []byte(msg)}, &runner.ExitError{Cmd: c.String(), Code: 1, Stderr: msg}
		}
		b := "Package  Arch  Version  Repository  Size\nRemoving:\n"
		for _, a := range c.Argv[3:] {
			switch {
			case strings.HasPrefix(a, "@"):
				for _, m := range d.members[a] {
					b += " " + m + "  x86_64  " + d.installed[m] + "  updates  1 KiB\n"
				}
			case !strings.HasPrefix(a, "-"):
				b += " " + a + "  x86_64  " + d.installed[a] + "  updates  1 KiB\n"
			}
		}
		b += "\nTransaction Summary:\n Removing:  1 package\nOperation aborted by the user.\n"
		return runner.Output{Code: 1, Stdout: []byte(b)}, &runner.ExitError{Cmd: c.String(), Code: 1}
	})
	f.OnFunc("dnf5 remove -y", func(c runner.Cmd) (runner.Output, error) {
		for _, a := range c.Argv[3:] {
			delete(d.installed, a)
		}
		return out("")
	})
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestDnfAdoptUserInstalled(t *testing.T) {
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{"htop": "3.3.0-1.fc43"})
	d.user["htop"] = true
	h.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	h.mustApply()
	if m := h.fake.Mutations(); len(m) != 0 {
		t.Fatalf("adopting a user-installed package changed the system: %v", m)
	}
}

func TestDnfGroupsHoldsAndAdoption(t *testing.T) {
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{"htop": "3.3.0-1.fc43"})
	h.spec("packages:\n  system:\n    install:\n      - \"@development-tools\"\n      - \"htop\"\n      - name: \"jq\"\n        hold: true\n")
	p := h.mustApply()
	if got := summary(p); got != "create packages.system:@development-tools; adopt packages.system:htop; create packages.system:jq" {
		t.Fatalf("plan: %s", got)
	}
	want := []string{"sudo dnf5 install -y -q @development-tools jq", "sudo dnf5 mark user -y htop", "sudo dnf5 versionlock add jq"}
	if got := h.fake.Mutations(); !slices.Equal(got, want) {
		t.Fatalf("mutations:\n got %v\nwant %v", got, want)
	}
	if st, _ := h.state(pkg("@development-tools")); st.String("origin") != "created" {
		t.Fatalf("group state: %v", st)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}

	h.spec("packages:\n  system:\n    install:\n      - \"@development-tools\"\n      - name: \"jq\"\n        hold: true\n")
	h.fake.Reset()
	h.plan()
	i := slices.IndexFunc(h.fake.Calls, func(c runner.Cmd) bool { return slices.Contains(c.Argv, "--assumeno") })
	if i < 0 {
		t.Fatalf("no removal simulation: %v", h.fake.Commands())
	}
	if sim := h.fake.Calls[i]; !sim.Sudo || sim.Mutates || !slices.Contains(sim.Argv, "--setopt=clean_requirements_on_remove=0") {
		t.Fatalf("simulation: %+v", sim)
	}
	h.mustApply()
	if m := h.fake.Mutations(); !slices.Equal(m, []string{"sudo dnf5 remove -y -q --setopt=clean_requirements_on_remove=0 htop"}) {
		t.Fatalf("mutations: %v", m)
	}
	if _, ok := d.installed["htop"]; ok {
		t.Fatal("htop still installed")
	}
}

func newDnf(h *harness, installed map[string]string) *dnf {
	d := &dnf{installed: installed, locked: map[string]bool{}, groups: map[string]bool{}, environments: map[string]bool{}, user: map[string]bool{}, protects: map[string]string{}, provides: map[string]string{}, conflicts: map[string][]string{}}
	d.wire(h.fake)
	return d
}

func simulated(f *runner.Fake) bool {
	return slices.ContainsFunc(f.Calls, func(c runner.Cmd) bool { return slices.Contains(c.Argv, "--assumeno") })
}

func TestBlockedRemovalNotSimulated(t *testing.T) {
	h := newHarness(t, fedora)
	newDnf(h, map[string]string{"sudo": "1.9.15-1.fc43"})
	h.spec("packages:\n  system:\n    remove:\n      - \"sudo\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("sudo")]; !strings.Contains(c.Blocked, "privilege tool") {
		t.Fatalf("sudo removal: %q", c.Blocked)
	}
	if simulated(h.fake) {
		t.Fatalf("a blocked removal was simulated: %v", h.fake.Commands())
	}
}

func TestDnfProtectedRemoval(t *testing.T) {
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{"grub2-pc": "2.12-1.fc43", "htop": "3.3.0-1.fc43", "libfoo": "1.0-1.fc43"})
	d.protects["grub2-pc"] = "grub2-pc"
	h.spec("packages:\n  system:\n    remove:\n      - \"grub2-pc\"\n      - \"htop\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("grub2-pc")]; c.Blocked != "grub2-pc is protected by dnf5" {
		t.Fatalf("grub2-pc: %q", c.Blocked)
	}
	if c := p.ByAddr[pkg("htop")]; c.Action != resource.Remove || c.Blocked != "" {
		t.Fatalf("htop: %s %q", c.Action, c.Blocked)
	}

	d.protects["libfoo"] = "systemd"
	h.spec("packages:\n  system:\n    remove:\n      - \"libfoo\"\n      - \"htop\"\n")
	_, p = h.plan()
	for _, n := range []string{"libfoo", "htop"} {
		if c := p.ByAddr[pkg(n)]; c.Blocked != "collateral removal: systemd protected by dnf5" {
			t.Fatalf("%s: %q", n, c.Blocked)
		}
	}
}

func TestHeldCollateralBlocked(t *testing.T) {
	h := newHarness(t, debian)
	h.mopts.AllowCollateral = true
	h.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", RDeps: []string{"foo-tools"}}
	h.apt.Installed["foo-tools"] = &testsys.AptPkg{Version: "1.0", Held: true}
	h.spec("packages:\n  system:\n    remove:\n      - \"libfoo\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("libfoo")]; c.Blocked != "collateral removal: foo-tools is held" {
		t.Fatalf("libfoo: %q", c.Blocked)
	}
}

func TestDnfEnvironmentGroup(t *testing.T) {
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{})
	d.environments["workstation-product-environment"] = true
	h.spec("packages:\n  system:\n    install:\n      - \"@^workstation-product-environment\"\n      - \"@workstation-product-environment\"\n")
	_, p := h.plan()
	if got := summary(p); got != "adopt packages.system:@^workstation-product-environment; create packages.system:@workstation-product-environment" {
		t.Fatalf("plan: %s", got)
	}
}

func TestUpgradeNamed(t *testing.T) {
	h := newHarness(t, debian)
	for n, held := range map[string]bool{"htop": false, "terraform": false, "vim": true} {
		h.apt.Installed[n] = &testsys.AptPkg{Version: "1.0", Held: held}
		h.apt.Available[n] = []string{"2.0", "1.0"}
	}
	h.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"vim\"\n      - name: \"terraform\"\n        version: \"1.*\"\n")
	e, _ := h.plan()
	mod := e.Modules[0].(*pkgsystem.Mod)
	ctx := context.Background()
	h.fake.Reset()
	if err := mod.Upgrade(ctx, e.RT, []string{"htop", "terraform", "vim", "nosuch"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"sudo apt-get update -q", "sudo apt-get install -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold --only-upgrade htop"}
	if got := h.fake.Mutations(); !slices.Equal(got, want) {
		t.Fatalf("named upgrade:\n got %v\nwant %v", got, want)
	}
	if h.apt.Get("htop").Version != "2.0" || h.apt.Get("terraform").Version != "1.0" || h.apt.Get("vim").Version != "1.0" {
		t.Fatalf("versions: htop %s terraform %s vim %s", h.apt.Get("htop").Version, h.apt.Get("terraform").Version, h.apt.Get("vim").Version)
	}
	h.fake.Reset()
	if err := mod.Upgrade(ctx, e.RT, nil); err != nil {
		t.Fatal(err)
	}
	want = []string{"sudo apt-get update -q", "sudo apt-mark hold terraform", "sudo apt-get upgrade -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold", "sudo apt-mark unhold terraform"}
	if got := h.fake.Mutations(); !slices.Equal(got, want) {
		t.Fatalf("full upgrade:\n got %v\nwant %v", got, want)
	}
	if h.apt.Get("terraform").Version != "1.0" || h.apt.Get("terraform").Held || !h.apt.Get("vim").Held {
		t.Fatalf("pins and holds: terraform %+v vim %+v", h.apt.Get("terraform"), h.apt.Get("vim"))
	}
}

func TestDryRunRunsNoMutation(t *testing.T) {
	h := newHarness(t, debian)
	h.fake.DryRun = true
	h.mopts.DryRun = true
	h.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	h.mustApply()
	if h.apt.Has("htop") {
		t.Fatal("dry run installed htop")
	}
	if got := h.fake.Mutations(); !slices.Equal(got, []string{"sudo apt-get update -q", "sudo apt-get install -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold htop"}) {
		t.Fatalf("dry run would run: %v", got)
	}
}

func TestUpgradeKeepsHoldOfPinnedForeignArchPackage(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", Held: true}
	h.apt.Available["libfoo"] = []string{"2.0", "1.0"}
	h.spec("packages:\n  system:\n    install:\n      - name: \"libfoo:i386\"\n        version: \"1.*\"\n        hold: true\n")
	e, _ := h.plan()
	h.fake.Reset()
	if err := e.Modules[0].(*pkgsystem.Mod).Upgrade(context.Background(), e.RT, nil); err != nil {
		t.Fatal(err)
	}
	if p := h.apt.Get("libfoo"); !p.Held || p.Version != "1.0" {
		t.Fatalf("libfoo after update: %+v, mutations %v", p, h.fake.Mutations())
	}
}

// apt and dnf take a local package file only by its .deb or .rpm name, which a download URL may lack.
func TestSourceURLWithoutPackageName(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("pkg")) }))
	defer srv.Close()
	for _, c := range []struct {
		f    facts.Facts
		ext  string
		wire func(*harness)
	}{
		{debian, ".deb", func(*harness) {}},
		{fedora, ".rpm", func(h *harness) { newDnf(h, map[string]string{}) }},
	} {
		h := newHarness(t, c.f)
		c.wire(h)
		h.spec("packages:\n  system:\n    install:\n      - name: \"chat\"\n        source: \"" + srv.URL + "/api/download?platform=linux&format=x\"\n")
		e, p := h.plan()
		e.RT.HTTP = srv.Client()
		h.fake.Reset()
		_, _ = e.Apply(context.Background(), p, nil, nil, nil)
		i := slices.IndexFunc(h.fake.Calls, func(c runner.Cmd) bool { return slices.Contains(c.Argv, "install") })
		if i < 0 {
			t.Fatalf("%s: no install: %v", c.f.SystemPM, h.fake.Commands())
		}
		argv := h.fake.Calls[i].Argv
		if arg := argv[len(argv)-1]; !strings.HasSuffix(arg, "/chat"+c.ext) {
			t.Errorf("%s: install argument %q", c.f.SystemPM, arg)
		}
	}
}

// A package msw first pulled in as an implicit dependency is uninstalled like any other once the spec has named it.
func TestImplicitPackageNamedInSpec(t *testing.T) {
	h := newHarness(t, debian)
	h.apt.Installed["flatpak"] = &testsys.AptPkg{Version: "1.16.0-1"}
	st, err := h.store.Load("spec.yaml")
	if err != nil {
		t.Fatal(err)
	}
	st.Set(pkg("flatpak"), resource.Attrs{"origin": "implicit", "version": "1.16.0-1"})
	if err := h.store.Save(st, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.apt.Installed["flatpak"].Auto = true
	h.spec("packages:\n  system:\n    install:\n      - \"flatpak\"\n")
	if _, p := h.plan(); summary(p) != "adopt packages.system:flatpak" {
		t.Fatalf("named in the spec: %s", summary(p))
	}
	h.mustApply()
	if h.apt.Installed["flatpak"].Auto {
		t.Fatal("flatpak still marked auto after the spec named it")
	}
	h.spec("packages:\n  system:\n    install: []\n")
	if _, p := h.plan(); summary(p) != "delete packages.system:flatpak" || p.ByAddr[pkg("flatpak")].Label != "uninstall" {
		t.Fatalf("plan: %s", summary(p))
	}
}

func TestGroupMembersAreNotCollateral(t *testing.T) {
	h := newHarness(t, fedora)
	members := []string{"autoconf", "automake", "gcc", "gettext", "libtool", "make", "patch"}
	installed := map[string]string{"htop": "3.3.0-1.fc43"}
	for _, m := range members {
		installed[m] = "1.0-1.fc43"
	}
	d := newDnf(h, installed)
	d.members = map[string][]string{"@development-tools": members}
	h.spec("packages:\n  system:\n    install:\n      - \"@development-tools\"\n")
	h.mustApply()

	h.spec("packages:\n  system:\n    install: []\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("@development-tools")]; c.Action != resource.Delete || c.Blocked != "" || len(c.Collateral) != len(members) {
		t.Fatalf("group removal: %s blocked=%q collateral=%v", c.Action, c.Blocked, c.Collateral)
	}

	h.spec("packages:\n  system:\n    install:\n      - \"make\"\n")
	_, p = h.plan()
	if c := p.ByAddr[pkg("@development-tools")]; c.Blocked != "collateral removal: make is installed by the spec" {
		t.Fatalf("group removal taking a spec package: %q", c.Blocked)
	}
}
