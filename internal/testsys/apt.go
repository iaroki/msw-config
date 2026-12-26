// Package testsys simulates package managers behind runner.Fake for tests.
package testsys

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"msw/internal/runner"
)

type AptPkg struct {
	Version   string
	Essential bool
	Priority  string
	Held      bool
	Auto      bool
	// RDeps are removed with this package (reverse dependencies in apt terms).
	RDeps []string
	// Provides are virtual package names this package carries.
	Provides []string
}

// Apt is an in-memory dpkg/apt. Like apt, a transaction either completes or changes nothing.
type Apt struct {
	mu        sync.Mutex
	Installed map[string]*AptPkg
	// Available maps names to versions apt-cache madison reports (newest first).
	Available map[string][]string
	// Unavailable names make "apt-get install" fail with "Unable to locate package".
	Unavailable map[string]bool
	Updates     int
}

func NewApt() *Apt {
	return &Apt{Installed: map[string]*AptPkg{}, Available: map[string][]string{}, Unavailable: map[string]bool{}}
}

// Wire registers the apt commands on a fake runner.
func (a *Apt) Wire(f *runner.Fake) *runner.Fake {
	f.OnFunc("dpkg-query", func(c runner.Cmd) (runner.Output, error) {
		q := strings.Join(c.Argv, " ")
		if strings.Contains(q, "${Depends}") {
			return a.out(a.depsQuery()), nil
		}
		if strings.Contains(q, "${Provides}") {
			return a.out(a.providesQuery()), nil
		}
		return a.out(a.dpkgQuery()), nil
	})
	f.OnFunc("apt-mark showhold", func(runner.Cmd) (runner.Output, error) {
		return a.out(a.list(func(p *AptPkg) bool { return p.Held })), nil
	})
	f.OnFunc("apt-mark hold", func(c runner.Cmd) (runner.Output, error) {
		a.set(c.Argv[2:], func(p *AptPkg) { p.Held = true })
		return runner.Output{}, nil
	})
	f.OnFunc("apt-mark unhold", func(c runner.Cmd) (runner.Output, error) {
		a.set(c.Argv[2:], func(p *AptPkg) { p.Held = false })
		return runner.Output{}, nil
	})
	f.OnFunc("apt-mark manual", func(c runner.Cmd) (runner.Output, error) {
		a.set(c.Argv[2:], func(p *AptPkg) { p.Auto = false })
		return runner.Output{}, nil
	})
	f.OnFunc("apt-get update", func(runner.Cmd) (runner.Output, error) {
		a.mu.Lock()
		a.Updates++
		a.mu.Unlock()
		return runner.Output{}, nil
	})
	f.OnFunc("apt-get install", func(c runner.Cmd) (runner.Output, error) { return a.result(c, a.install(c.Argv)) })
	f.OnFunc("apt-get remove", func(c runner.Cmd) (runner.Output, error) { return a.result(c, a.removeHeld(args(c.Argv))) })
	f.OnFunc("apt-get autoremove", func(runner.Cmd) (runner.Output, error) { return runner.Output{}, nil })
	f.OnFunc("apt-get -s remove", func(c runner.Cmd) (runner.Output, error) { return a.out(a.simulate(args(c.Argv[1:]))), nil })
	f.OnFunc("apt-mark showmanual", func(runner.Cmd) (runner.Output, error) {
		return a.out(a.list(func(p *AptPkg) bool { return !p.Auto })), nil
	})
	f.OnFunc("apt-mark showauto", func(c runner.Cmd) (runner.Output, error) { return a.out(a.showauto(c.Argv[2:])), nil })
	f.OnFunc("apt-get upgrade", func(runner.Cmd) (runner.Output, error) { a.upgrade(); return runner.Output{}, nil })
	f.OnFunc("apt-get full-upgrade", func(runner.Cmd) (runner.Output, error) { a.upgrade(); return runner.Output{}, nil })
	f.OnFunc("apt-cache madison", func(c runner.Cmd) (runner.Output, error) { return a.out(a.madison(c.Argv[2])), nil })
	return f
}

func (a *Apt) out(s string) runner.Output { return runner.Output{Stdout: []byte(s)} }

// result turns an apt error message into the exit status 100 apt-get uses.
func (a *Apt) result(c runner.Cmd, msg string) (runner.Output, error) {
	if msg == "" {
		return runner.Output{}, nil
	}
	return runner.Output{Code: 100, Stderr: []byte(msg)}, &runner.ExitError{Cmd: c.String(), Code: 100, Stderr: msg}
}

func args(argv []string) []string {
	var out []string
	for _, x := range argv[2:] {
		if !strings.HasPrefix(x, "-") {
			out = append(out, x)
		}
	}
	return out
}

func (a *Apt) dpkgQuery() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	names := a.names()
	var b strings.Builder
	for _, n := range names {
		p := a.Installed[n]
		ess := "no"
		if p.Essential {
			ess = "yes"
		}
		prio := p.Priority
		if prio == "" {
			prio = "optional"
		}
		fmt.Fprintf(&b, "%s\tii \t%s\t%s\t%s\n", n, p.Version, ess, prio)
	}
	return b.String()
}

func (a *Apt) names() []string {
	names := make([]string, 0, len(a.Installed))
	for n := range a.Installed {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (a *Apt) list(f func(*AptPkg) bool) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	for _, n := range a.names() {
		if f(a.Installed[n]) {
			b.WriteString(n + "\n")
		}
	}
	return b.String()
}

// showauto prints the auto-installed packages among names as given ("name:arch" included).
func (a *Apt) showauto(names []string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	for _, n := range names {
		if p, ok := a.Installed[baseName(n)]; ok && p.Auto {
			b.WriteString(n + "\n")
		}
	}
	return b.String()
}

func baseName(n string) string {
	name, _, _ := strings.Cut(n, ":")
	return name
}

func (a *Apt) set(names []string, f func(*AptPkg)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, n := range names {
		if p, ok := a.Installed[baseName(n)]; ok {
			f(p)
		}
	}
}

func (a *Apt) install(argv []string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	downgrades := slices.Contains(argv, "--allow-downgrades")
	onlyUpgrade := slices.Contains(argv, "--only-upgrade")
	want := map[string]string{}
	var order []string
	for _, x := range argv[2:] {
		if strings.HasPrefix(x, "-") || strings.HasPrefix(x, "Dpkg::") {
			continue
		}
		name, ver, _ := strings.Cut(x, "=")
		if _, ok := a.Installed[name]; onlyUpgrade && !ok {
			continue
		}
		if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "./") {
			base := name[strings.LastIndex(name, "/")+1:]
			name, _, _ = strings.Cut(base, "_")
			ver = "1.0"
		}
		if a.Unavailable[name] {
			return "E: Unable to locate package " + name
		}
		if ver == "" {
			if vs := a.Available[name]; len(vs) > 0 {
				ver = vs[0]
			} else {
				ver = "1.0-1"
			}
		}
		if p, ok := a.Installed[name]; ok {
			if p.Held && p.Version != ver {
				return "E: Held packages were changed and -y was used without --allow-change-held-packages."
			}
			if !downgrades && compareVersions(ver, p.Version) < 0 {
				return "E: Packages were downgraded and -y was used without --allow-downgrades."
			}
		}
		want[name] = ver
		order = append(order, name)
	}
	for _, name := range order {
		if p, ok := a.Installed[name]; ok {
			p.Version, p.Auto = want[name], false
			continue
		}
		a.Installed[name] = &AptPkg{Version: want[name]}
	}
	return ""
}

// compareVersions orders the simple dotted versions tests use; it is not dpkg's algorithm.
func compareVersions(x, y string) int {
	xs, ys := strings.FieldsFunc(x, notDigit), strings.FieldsFunc(y, notDigit)
	for i := 0; i < len(xs) && i < len(ys); i++ {
		a, _ := strconv.Atoi(xs[i])
		b, _ := strconv.Atoi(ys[i])
		if a != b {
			return a - b
		}
	}
	return len(xs) - len(ys)
}

func notDigit(r rune) bool { return r < '0' || r > '9' }

func (a *Apt) removeHeld(names []string) string {
	a.mu.Lock()
	for _, n := range a.closure(names) {
		if a.Installed[n].Held {
			a.mu.Unlock()
			return "E: Held packages were changed and -y was used without --allow-change-held-packages."
		}
	}
	a.mu.Unlock()
	a.remove(names)
	return ""
}

func (a *Apt) remove(names []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, n := range a.closure(names) {
		delete(a.Installed, n)
	}
}

func (a *Apt) closure(names []string) []string {
	seen := map[string]bool{}
	var out []string
	var visit func(string)
	visit = func(n string) {
		p, ok := a.Installed[n]
		if !ok || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, n)
		for _, r := range p.RDeps {
			visit(r)
		}
	}
	for _, n := range names {
		visit(n)
	}
	return out
}

func (a *Apt) simulate(names []string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	for _, n := range a.closure(names) {
		fmt.Fprintf(&b, "Purg %s [%s]\n", n, a.Installed[n].Version)
	}
	return b.String()
}

func (a *Apt) madison(name string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	for _, v := range a.Available[name] {
		fmt.Fprintf(&b, "%10s | %s | https://deb.example trixie/main amd64 Packages\n", name, v)
	}
	return b.String()
}

func (a *Apt) Has(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.Installed[name]
	return ok
}

func (a *Apt) Get(name string) AptPkg {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, ok := a.Installed[name]; ok {
		return *p
	}
	return AptPkg{}
}

// Uninstall removes packages behind msw's back (drift).
func (a *Apt) Uninstall(names ...string) { a.remove(names) }

func (a *Apt) upgrade() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for n, p := range a.Installed {
		if v := a.Available[n]; len(v) > 0 && !p.Held {
			p.Version = v[0]
		}
	}
}

// depsQuery answers dpkg-query for status, package, priority and dependencies; RDeps are inverted into Depends.
func (a *Apt) depsQuery() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	deps := map[string][]string{}
	for n, p := range a.Installed {
		for _, r := range p.RDeps {
			deps[r] = append(deps[r], n)
		}
	}
	var b strings.Builder
	for _, n := range a.names() {
		p := a.Installed[n]
		sort.Strings(deps[n])
		fmt.Fprintf(&b, "ii \t%s\t%s\t, %s, \n", n, p.Priority, strings.Join(deps[n], ", "))
	}
	return b.String()
}

func (a *Apt) providesQuery() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	for _, n := range a.names() {
		fmt.Fprintf(&b, "ii \t%s\t%s\n", n, strings.Join(a.Installed[n].Provides, ", "))
	}
	return b.String()
}
