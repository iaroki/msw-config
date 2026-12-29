package testsys

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"msw/internal/runner"
)

type BrewFormula struct {
	Version   string
	OnRequest bool
	Pinned    bool
	// Deps are full names of formulae this one needs.
	Deps []string
}

type BrewCask struct {
	Version string
}

// Brew is an in-memory Homebrew installation.
type Brew struct {
	mu sync.Mutex
	// Bin is the absolute brew path commands are matched on.
	Bin     string
	Present bool
	// CLT reports the Xcode Command Line Tools; CLTAfter polls of "xcode-select -p" after --install flip it on.
	CLT      bool
	CLTAfter int
	cltAsked bool
	// Formulae and Casks are installed, keyed by full name (owner/tap/name for third-party taps).
	Formulae map[string]*BrewFormula
	Casks    map[string]*BrewCask
	Taps     map[string]bool
	// TrustGate makes brew refuse to load third-party taps that are not trusted; without it brew has no trust command.
	TrustGate    bool
	TrustedTaps  map[string]bool
	TrustedItems map[string]bool
	// CatalogFormulae and CatalogCasks are installable names with their versions.
	CatalogFormulae map[string]string
	CatalogCasks    map[string]string
	CatalogDeps     map[string][]string
	// Installer is the script the bootstrap ran.
	Installer   string
	Updates     int
	Upgrades    []string
	Autoremoves int
}

func NewBrew(bin string) *Brew {
	return &Brew{
		Bin: bin, Present: true, CLT: true,
		Formulae: map[string]*BrewFormula{}, Casks: map[string]*BrewCask{}, Taps: map[string]bool{},
		TrustedTaps: map[string]bool{}, TrustedItems: map[string]bool{},
		CatalogFormulae: map[string]string{}, CatalogCasks: map[string]string{}, CatalogDeps: map[string][]string{},
	}
}

// Binary answers rt.Binary for brew.
func (b *Brew) Binary(name string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if name == "brew" && b.Present {
		return b.Bin, nil
	}
	return "", fmt.Errorf("%s not found in PATH", name)
}

// Wire registers brew, xcode-select and the installer on a fake runner.
func (b *Brew) Wire(f *runner.Fake) *runner.Fake {
	on := func(sub string, fn func(args []string) (string, error)) {
		f.OnFunc(b.Bin+" "+sub, func(c runner.Cmd) (runner.Output, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if !b.Present {
				return runner.Output{Code: 127}, &runner.ExitError{Cmd: c.String(), Code: 127, Stderr: b.Bin + ": No such file or directory"}
			}
			out, err := fn(c.Argv[2:])
			if err != nil {
				return runner.Output{Code: 1, Stderr: []byte(err.Error())}, &runner.ExitError{Cmd: c.String(), Code: 1, Stderr: err.Error()}
			}
			return runner.Output{Stdout: []byte(out)}, nil
		})
	}
	on("info", b.info)
	on("tap", b.tap)
	on("list", b.list)
	on("untap", b.untap)
	on("trust", func(args []string) (string, error) { return b.trust(args, true) })
	on("untrust", func(args []string) (string, error) { return b.trust(args, false) })
	on("install", b.install)
	on("uninstall", b.uninstall)
	on("uses", b.uses)
	on("tab", b.tab)
	on("pin", func(args []string) (string, error) { return "", b.pin(args, true) })
	on("unpin", func(args []string) (string, error) { return "", b.pin(args, false) })
	on("autoremove", func([]string) (string, error) { b.Autoremoves++; b.autoremove(); return "", nil })
	on("leaves", func([]string) (string, error) {
		var out strings.Builder
		for _, n := range sortedKeys(b.Formulae) {
			if b.Formulae[n].OnRequest && len(b.dependents(n)) == 0 {
				out.WriteString(n + "\n")
			}
		}
		return out.String(), nil
	})
	on("update", func([]string) (string, error) { b.Updates++; return "", nil })
	on("upgrade", func(args []string) (string, error) {
		b.Upgrades = append(b.Upgrades, strings.Join(args, " "))
		return "", nil
	})
	f.OnFunc("xcode-select -p", func(c runner.Cmd) (runner.Output, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.CLT && b.cltAsked {
			if b.CLTAfter <= 0 {
				b.CLT = true
			} else {
				b.CLTAfter--
			}
		}
		if !b.CLT {
			return runner.Output{Code: 2}, &runner.ExitError{Cmd: c.String(), Code: 2, Stderr: "xcode-select: error: unable to get active developer directory"}
		}
		return runner.Output{Stdout: []byte("/Library/Developer/CommandLineTools\n")}, nil
	})
	f.OnFunc("xcode-select --install", func(runner.Cmd) (runner.Output, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.cltAsked = true
		return runner.Output{}, nil
	})
	f.OnFunc("/bin/bash", func(c runner.Cmd) (runner.Output, error) {
		data, err := os.ReadFile(c.Argv[1])
		if err != nil {
			return runner.Output{Code: 1}, err
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.Installer = string(data)
		b.Present = true
		return runner.Output{}, nil
	})
	return f
}

func flagsAndNames(args []string) (map[string]bool, []string) {
	flags := map[string]bool{}
	var names []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags[a] = true
			continue
		}
		names = append(names, a)
	}
	return flags, names
}

func short(name string) string { return name[strings.LastIndex(name, "/")+1:] }

func tapOfName(full string) string {
	if p := strings.Split(full, "/"); len(p) == 3 {
		return p[0] + "/" + p[1]
	}
	return "homebrew/core"
}

func (b *Brew) resolve(name string, catalog map[string]string, installed func(string) bool) (string, bool) {
	if _, ok := catalog[name]; ok || installed(name) {
		return name, true
	}
	if strings.Contains(name, "/") {
		return "", false
	}
	var keys []string
	for k := range catalog {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if short(k) == name {
			return k, true
		}
	}
	return "", false
}

func (b *Brew) formulaName(name string) (string, bool) {
	return b.resolve(name, b.CatalogFormulae, func(n string) bool { _, ok := b.Formulae[n]; return ok })
}

func (b *Brew) caskName(name string) (string, bool) {
	return b.resolve(name, b.CatalogCasks, func(n string) bool { _, ok := b.Casks[n]; return ok })
}

type jsonFormula struct {
	Name      string          `json:"name"`
	FullName  string          `json:"full_name"`
	Tap       string          `json:"tap"`
	Aliases   []string        `json:"aliases"`
	Pinned    bool            `json:"pinned"`
	LinkedKeg *string         `json:"linked_keg"`
	Installed []jsonInstalled `json:"installed"`
}

type jsonInstalled struct {
	Version            string `json:"version"`
	InstalledOnRequest bool   `json:"installed_on_request"`
}

type jsonCask struct {
	Token     string  `json:"token"`
	FullToken string  `json:"full_token"`
	Tap       string  `json:"tap"`
	Installed *string `json:"installed"`
	Version   string  `json:"version"`
}

func (b *Brew) formulaJSON(full string) jsonFormula {
	j := jsonFormula{Name: short(full), FullName: full, Tap: tapOfName(full), Aliases: []string{}, Installed: []jsonInstalled{}}
	if f, ok := b.Formulae[full]; ok {
		v := f.Version
		j.LinkedKeg = &v
		j.Pinned = f.Pinned
		j.Installed = append(j.Installed, jsonInstalled{Version: f.Version, InstalledOnRequest: f.OnRequest})
	}
	return j
}

func (b *Brew) caskJSON(full string) jsonCask {
	j := jsonCask{Token: short(full), FullToken: full, Tap: "homebrew/cask", Version: b.CatalogCasks[full]}
	if c, ok := b.Casks[full]; ok {
		v := c.Version
		j.Installed = &v
		j.Version = v
	}
	return j
}

func (b *Brew) info(args []string) (string, error) {
	flags, names := flagsAndNames(args)
	out := struct {
		Formulae []jsonFormula `json:"formulae"`
		Casks    []jsonCask    `json:"casks"`
	}{Formulae: []jsonFormula{}, Casks: []jsonCask{}}
	if flags["--installed"] {
		for _, n := range sortedKeys(b.Formulae) {
			// brew skips installed formulae it cannot load.
			if b.loadable(n) != nil {
				continue
			}
			out.Formulae = append(out.Formulae, b.formulaJSON(n))
		}
		for _, n := range sortedKeys(b.Casks) {
			out.Casks = append(out.Casks, b.caskJSON(n))
		}
	}
	for _, n := range names {
		if full, ok := b.formulaName(n); ok {
			if err := b.loadable(full); err != nil {
				return "", err
			}
			out.Formulae = append(out.Formulae, b.formulaJSON(full))
			continue
		}
		if full, ok := b.caskName(n); ok {
			out.Casks = append(out.Casks, b.caskJSON(full))
			continue
		}
		return "", fmt.Errorf("Error: No available formula or cask with the name %q.", n)
	}
	data, err := json.Marshal(out)
	return string(data), err
}

// list handles "brew list --formula -1": rack names, read without loading formulae.
func (b *Brew) list(args []string) (string, error) {
	flags, _ := flagsAndNames(args)
	if !flags["--formula"] || !flags["-1"] {
		return "", fmt.Errorf("Error: unsupported brew list %s", strings.Join(args, " "))
	}
	var sb strings.Builder
	for _, n := range sortedKeys(b.Formulae) {
		sb.WriteString(short(n) + "\n")
	}
	return sb.String(), nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (b *Brew) tap(args []string) (string, error) {
	if len(args) == 0 {
		var sb strings.Builder
		for _, t := range sortedKeys(b.Taps) {
			sb.WriteString(t + "\n")
		}
		return sb.String(), nil
	}
	b.Taps[strings.ToLower(args[0])] = true
	return "", nil
}

func (b *Brew) untap(args []string) (string, error) {
	for _, t := range args {
		t = strings.ToLower(t)
		for n := range b.Formulae {
			if tapOfName(n) == t {
				return "", fmt.Errorf("Error: Refusing to untap %s because it contains the following installed formulae: %s", t, short(n))
			}
		}
		if !b.Taps[t] {
			return "", fmt.Errorf("Error: No available tap %s.", t)
		}
		delete(b.Taps, t)
	}
	return "", nil
}

// trust handles "brew trust|untrust [--tap] names" and "brew trust --json=v1".
func (b *Brew) trust(args []string, on bool) (string, error) {
	if !b.TrustGate {
		return "", fmt.Errorf("Error: Unknown command: brew trust")
	}
	flags, names := flagsAndNames(args)
	if flags["--json=v1"] {
		data, err := json.Marshal(map[string][]string{"taps": sortedKeys(b.TrustedTaps), "formulae": sortedKeys(b.TrustedItems), "casks": {}, "commands": {}})
		return string(data), err
	}
	for _, n := range names {
		set := b.TrustedItems
		if flags["--tap"] {
			set, n = b.TrustedTaps, strings.ToLower(n)
		}
		if on {
			set[n] = true
		} else {
			delete(set, n)
		}
	}
	return "", nil
}

// loadable fails for a formula of an untrusted third-party tap, as brew does with trust.
func (b *Brew) loadable(full string) error {
	t := tapOfName(full)
	if !b.TrustGate || t == "homebrew/core" || b.TrustedTaps[t] || b.TrustedItems[full] {
		return nil
	}
	return fmt.Errorf("Error: Refusing to load formula %s from untrusted tap %s.", full, t)
}

// install resolves every name before installing any, as brew does.
func (b *Brew) install(args []string) (string, error) {
	flags, names := flagsAndNames(args)
	var fulls []string
	for _, n := range names {
		full, ok := b.formulaName(n)
		if flags["--cask"] {
			full, ok = b.caskName(n)
		}
		if !ok {
			return "", fmt.Errorf("Error: No available formula or cask with the name %q.", n)
		}
		if err := b.loadable(full); err != nil {
			return "", err
		}
		fulls = append(fulls, full)
	}
	for _, full := range fulls {
		if flags["--cask"] {
			if _, ok := b.Casks[full]; !ok {
				b.Casks[full] = &BrewCask{Version: b.CatalogCasks[full]}
			}
			continue
		}
		if t := tapOfName(full); t != "homebrew/core" {
			b.Taps[t] = true
		}
		b.installFormula(full, true)
	}
	return "", nil
}

// tab handles "brew tab --installed-on-request|--no-installed-on-request --formula names".
func (b *Brew) tab(args []string) (string, error) {
	flags, names := flagsAndNames(args)
	for _, n := range names {
		full, ok := b.formulaName(n)
		f := b.Formulae[full]
		if !ok || f == nil {
			return "", fmt.Errorf("Error: No such keg: %s", n)
		}
		f.OnRequest = flags["--installed-on-request"]
	}
	return "", nil
}

func (b *Brew) installFormula(full string, onRequest bool) {
	if f, ok := b.Formulae[full]; ok {
		f.OnRequest = f.OnRequest || onRequest
		return
	}
	v := b.CatalogFormulae[full]
	if v == "" {
		v = "1.0"
	}
	b.Formulae[full] = &BrewFormula{Version: v, OnRequest: onRequest, Deps: b.CatalogDeps[full]}
	for _, d := range b.CatalogDeps[full] {
		b.installFormula(d, false)
	}
}

func (b *Brew) uninstall(args []string) (string, error) {
	flags, names := flagsAndNames(args)
	if flags["--cask"] {
		for _, n := range names {
			full, ok := b.caskName(n)
			if _, inst := b.Casks[full]; !ok || !inst {
				return "", fmt.Errorf("Error: Cask '%s' is not installed.", n)
			}
			delete(b.Casks, full)
		}
		return "", nil
	}
	var fulls []string
	gone := map[string]bool{}
	for _, n := range names {
		full, ok := b.formulaName(n)
		if _, inst := b.Formulae[full]; !ok || !inst {
			return "", fmt.Errorf("Error: No such keg: %s", n)
		}
		fulls = append(fulls, full)
		gone[full] = true
	}
	for _, full := range fulls {
		for _, u := range b.dependents(full) {
			if !gone[u] {
				return "", fmt.Errorf("Error: Refusing to uninstall %s because it is required by %s, which is currently installed.", short(full), short(u))
			}
		}
	}
	for _, full := range fulls {
		delete(b.Formulae, full)
	}
	return "", nil
}

// dependents lists installed formulae that need full, directly or not.
func (b *Brew) dependents(full string) []string {
	var out []string
	for _, n := range sortedKeys(b.Formulae) {
		if n != full && b.needs(n, full, map[string]bool{}) {
			out = append(out, n)
		}
	}
	return out
}

func (b *Brew) needs(from, target string, seen map[string]bool) bool {
	if seen[from] {
		return false
	}
	seen[from] = true
	f := b.Formulae[from]
	if f == nil {
		return false
	}
	for _, d := range f.Deps {
		if d == target || b.needs(d, target, seen) {
			return true
		}
	}
	return false
}

func (b *Brew) uses(args []string) (string, error) {
	_, names := flagsAndNames(args)
	var sb strings.Builder
	for _, n := range names {
		full, ok := b.formulaName(n)
		if !ok {
			return "", fmt.Errorf("Error: No available formula with the name %q.", n)
		}
		for _, u := range b.dependents(full) {
			sb.WriteString(short(u) + "\n")
		}
	}
	return sb.String(), nil
}

func (b *Brew) pin(args []string, on bool) error {
	for _, n := range args {
		full, ok := b.formulaName(n)
		f := b.Formulae[full]
		if !ok || f == nil {
			return fmt.Errorf("Error: %s is not installed", n)
		}
		f.Pinned = on
	}
	return nil
}

func (b *Brew) autoremove() {
	for {
		removed := false
		for _, n := range sortedKeys(b.Formulae) {
			if !b.Formulae[n].OnRequest && len(b.dependents(n)) == 0 {
				delete(b.Formulae, n)
				removed = true
			}
		}
		if !removed {
			return
		}
	}
}

func (b *Brew) HasFormula(full string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.Formulae[full]
	return ok
}

func (b *Brew) HasCask(token string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.Casks[token]
	return ok
}

func (b *Brew) Formula(full string) BrewFormula {
	b.mu.Lock()
	defer b.mu.Unlock()
	if f, ok := b.Formulae[full]; ok {
		return *f
	}
	return BrewFormula{}
}

func (b *Brew) HasTap(t string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Taps[t]
}
