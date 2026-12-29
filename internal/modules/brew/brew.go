// Package brew manages Homebrew formulae, casks and taps, and bootstraps brew itself.
package brew

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
)

const (
	Module    = "packages.brew"
	TapModule = "packages.brew.tap"
	// BootstrapID addresses the brew installation itself.
	BootstrapID = "@bootstrap"
)

var knownPaths = []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew", "/home/linuxbrew/.linuxbrew/bin/brew"}

var brewEnv = []string{"HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_ENV_HINTS=1"}

// Data is the desired formula or cask.
type Data struct {
	Item spec.PkgItem
	// Kind is formula or cask, from the spec, the live system or classification; empty until known.
	Kind string
}

type Mod struct {
	modules.Base
	// InstallerURL is the install.sh location; "{ref}" is replaced by brew.installer_ref (default HEAD).
	InstallerURL string
	// PollInterval and PollTimeout bound the wait for the Command Line Tools installer.
	PollInterval time.Duration
	PollTimeout  time.Duration

	bin      string
	kinds    map[string]string
	tapItems map[string][]string
	snap     *snapshot
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module, TapModule} }
func (m *Mod) Rank() int      { return modules.RankPackagesBrew }

func addr(name string) resource.Address    { return resource.Addr(Module, name) }
func tapAddr(name string) resource.Address { return resource.Addr(TapModule, name) }

func section(rt *modules.Runtime) *spec.BrewSection {
	if rt.Spec == nil {
		return nil
	}
	return rt.Spec.Packages.Brew
}

// Locate returns the absolute path of brew, if installed.
func (m *Mod) Locate(rt *modules.Runtime) (string, bool) {
	if m.bin != "" {
		return m.bin, true
	}
	if rt.Binary != nil {
		if p, err := rt.Binary("brew"); err == nil && p != "" {
			m.bin = p
			return p, true
		}
		return "", false
	}
	if p, err := exec.LookPath("brew"); err == nil {
		m.bin = p
		return p, true
	}
	for _, p := range knownPaths {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			m.bin = p
			return p, true
		}
	}
	return "", false
}

// path is the brew to call; before a bootstrap it is the prefix the installer will use.
func (m *Mod) path(rt *modules.Runtime) string {
	if p, ok := m.Locate(rt); ok {
		return p
	}
	switch {
	case rt.Facts.OS == "darwin" && rt.Facts.Arch == "arm64":
		return "/opt/homebrew/bin/brew"
	case rt.Facts.OS == "darwin":
		return "/usr/local/bin/brew"
	}
	return "/home/linuxbrew/.linuxbrew/bin/brew"
}

func (m *Mod) brew(ctx context.Context, rt *modules.Runtime, mutates bool, args ...string) ([]byte, error) {
	out, err := rt.Run.Run(ctx, runner.Cmd{Argv: append([]string{m.path(rt)}, args...), Env: brewEnv, Mutates: mutates})
	return out.Stdout, err
}

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "darwin" && rt.Facts.OS != "linux" {
		return false, "brew is not available on " + rt.Facts.OS
	}
	if _, ok := m.Locate(rt); ok {
		return true, ""
	}
	if sec := section(rt); sec != nil && sec.Init {
		return true, ""
	}
	return false, "brew is not installed (set packages.brew.init: true to install it)"
}

// Prerequisites are the system packages Homebrew on Linux needs.
func Prerequisites(rt *modules.Runtime) []string {
	switch {
	case rt.Facts.OS != "linux":
		return nil
	case rt.Facts.Is("debian"):
		return []string{"build-essential", "procps", "curl", "file", "git"}
	case rt.Facts.Is("fedora", "rhel", "centos"):
		return []string{"@development-tools", "procps-ng", "curl", "file", "git"}
	}
	return nil
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	m.kinds = map[string]string{}
	m.tapItems = map[string][]string{}
	sec := section(rt)
	if sec == nil {
		return ds, nil
	}
	if sec.Init {
		boot := addr(BootstrapID)
		ds.Resources = append(ds.Resources, &resource.Desired{Addr: boot, Attrs: resource.Attrs{}})
		for _, p := range Prerequisites(rt) {
			ds.Injections = append(ds.Injections, modules.Injection{Addr: resource.Addr("packages.system", p), From: boot, Reason: "Homebrew prerequisite"})
		}
	}
	taps := map[string]bool{}
	for _, t := range sec.Taps {
		name := strings.ToLower(t)
		if parts := strings.Split(name, "/"); len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("taps: %q is not owner/repo", t)
		}
		if taps[name] {
			continue
		}
		taps[name] = true
		ds.Resources = append(ds.Resources, &resource.Desired{Addr: tapAddr(name), Attrs: resource.Attrs{}})
	}
	for _, it := range sec.Install {
		d := &resource.Desired{Addr: addr(it.Name), Data: &Data{Item: it, Kind: it.Kind}, Pos: it.Pos, Attrs: resource.Attrs{}}
		if it.Kind != "" {
			d.Attrs["kind"] = it.Kind
			m.kinds[it.Name] = it.Kind
		}
		if it.Hold {
			d.Attrs["pinned"] = true
		}
		for _, r := range it.Requires {
			a, err := resource.ParseAddress(r)
			if err != nil {
				return nil, err
			}
			d.Requires = append(d.Requires, a)
		}
		ds.Resources = append(ds.Resources, d)
		t := tapOf(it.Name)
		if t != "" {
			m.tapItems[t] = append(m.tapItems[t], it.Name)
		}
		if t != "" && !taps[t] {
			taps[t] = true
			ds.Resources = append(ds.Resources, &resource.Desired{Addr: tapAddr(t), Implicit: true, Pos: it.Pos, Attrs: resource.Attrs{}})
		}
	}
	for _, r := range sec.Remove {
		ds.Absents = append(ds.Absents, resource.Absent{Module: Module, Pattern: r})
	}
	if sec.Exclusive {
		ds.Exclusive = append(ds.Exclusive, Module)
	}
	return ds, nil
}

func (m *Mod) Edges(_ *modules.Runtime, inv *modules.Inventory) []graph.Edge {
	var edges []graph.Edge
	boot := addr(BootstrapID)
	_, hasBoot := inv.Desired[boot]
	var taps []resource.Address
	for _, a := range inv.InModule(TapModule) {
		if inv.Desired[a] != nil {
			taps = append(taps, a)
		}
	}
	for _, mod := range []string{Module, TapModule} {
		for _, a := range inv.InModule(mod) {
			if a == boot {
				continue
			}
			d := inv.Desired[a]
			if d != nil && hasBoot {
				edges = append(edges, graph.Edge{From: a, To: boot, Kind: graph.Hard, Reason: "rule: brew bootstrap"})
			}
			if mod != Module {
				continue
			}
			if t := tapAddr(tapOf(a.ID)); t.ID != "" && (d != nil || inv.Has(t)) {
				edges = append(edges, graph.Edge{From: a, To: t, Kind: graph.Hard, Reason: "rule: tap"})
			}
			if d != nil {
				for _, t := range taps {
					edges = append(edges, graph.Edge{From: a, To: t, Kind: graph.Order, Reason: "rule: taps before packages"})
				}
			}
		}
	}
	return edges
}

func (m *Mod) observe(ctx context.Context, rt *modules.Runtime) (*snapshot, error) {
	out, err := m.brew(ctx, rt, false, "info", "--json=v2", "--installed")
	if err != nil {
		return nil, err
	}
	pkgs, err := ParseInfo(out)
	if err != nil {
		return nil, err
	}
	taps, err := m.brew(ctx, rt, false, "tap")
	if err != nil {
		return nil, err
	}
	snap := newSnapshot(pkgs, ParseLines(taps))
	snap.trust = m.observeTrust(ctx, rt)
	if snap.trust != nil {
		out, err := m.brew(ctx, rt, false, "list", "--formula", "-1")
		if err != nil {
			return nil, err
		}
		snap.racks = map[string]bool{}
		for _, n := range ParseLines(out) {
			snap.racks[strings.ToLower(n)] = true
		}
	}
	return snap, nil
}

// observeTrust returns nil when brew has no trust command, so it loads every tap.
func (m *Mod) observeTrust(ctx context.Context, rt *modules.Runtime) *trust {
	out, err := m.brew(ctx, rt, false, "trust", "--json=v1")
	if err != nil {
		return nil
	}
	t, err := ParseTrust(out)
	if err != nil {
		return nil
	}
	return t
}

func (m *Mod) kindOf(rt *modules.Runtime, a resource.Address) string {
	if k := m.kinds[a.ID]; k != "" {
		return k
	}
	if rt.State != nil {
		if st, ok := rt.State.Get(a); ok {
			return st.String("kind")
		}
	}
	return ""
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	bin, ok := m.Locate(rt)
	if !ok {
		for _, a := range q.Addrs {
			obs.Live[a] = &resource.Live{}
		}
		return obs, nil
	}
	snap, err := m.observe(ctx, rt)
	if err != nil {
		return nil, err
	}
	m.snap = snap
	claimed := map[string]resource.Address{}
	for _, a := range q.Addrs {
		switch {
		case a.Module == TapModule:
			obs.Live[a] = &resource.Live{Exists: snap.taps[strings.ToLower(a.ID)]}
		case a.ID == BootstrapID:
			obs.Live[a] = &resource.Live{Exists: true, Attrs: resource.Attrs{"path": bin}}
		default:
			kind := m.kindOf(rt, a)
			p, found := snap.lookup(a.ID, kind)
			if !found && kind != KindCask {
				p, found = snap.hidden(a.ID)
			}
			obs.Live[a] = liveOf(p, found)
			if found {
				claimed[p.Kind+":"+p.FullName] = a
			}
		}
	}
	if len(q.Patterns) == 0 && !q.Enumerate {
		return obs, nil
	}
	var pats []*regexp.Regexp
	for _, ab := range q.Patterns {
		re, err := resource.GlobRegexp(ab.Pattern)
		if err != nil {
			return nil, err
		}
		pats = append(pats, re)
	}
	for _, p := range snap.pkgs {
		a, ok := claimed[p.Kind+":"+p.FullName]
		if !ok {
			a = addr(p.FullName)
		}
		// Dependencies are listed only when a remove: pattern names them, so exclusive mode keeps them.
		if p.Kind == KindFormula && !p.OnRequest && !anyMatch(pats, a.ID, p.Name) {
			continue
		}
		obs.Present = append(obs.Present, a)
		if _, ok := obs.Live[a]; !ok {
			obs.Live[a] = liveOf(p, true)
		}
	}
	resource.SortAddresses(obs.Present)
	return obs, nil
}

func anyMatch(ps []*regexp.Regexp, names ...string) bool {
	for _, p := range ps {
		for _, n := range names {
			if p.MatchString(n) {
				return true
			}
		}
	}
	return false
}

func liveOf(p Pkg, found bool) *resource.Live {
	if !found {
		return &resource.Live{}
	}
	return &resource.Live{Exists: true, Attrs: resource.Attrs{"kind": p.Kind, "version": p.Version, "pinned": p.Pinned}, Data: p}
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	switch {
	case it.Addr.Module == TapModule:
		return m.planTap(rt, it), nil
	case it.Addr.ID == BootstrapID:
		return planBootstrap(it), nil
	}
	return m.planPkg(rt, it)
}

func planBootstrap(it *modules.PlanItem) *resource.Change {
	c := &resource.Change{Addr: it.Addr, Desired: it.Desired, Live: it.Live, State: it.State, Action: resource.Noop}
	switch {
	case it.Desired != nil && !it.Live.Exists:
		c.Action, c.Label, c.Detail = resource.Create, "bootstrap", "install Homebrew"
	case it.Desired == nil && it.InState:
		c.Action, c.Label, c.StateOnly, c.Detail = resource.Forget, "forget", true, "Homebrew stays installed"
	}
	return c
}

func (m *Mod) planTap(rt *modules.Runtime, it *modules.PlanItem) *resource.Change {
	trust := m.needsTrust(it)
	var diff []resource.AttrDiff
	if trust {
		diff = []resource.AttrDiff{{Name: "trusted", Old: "false", New: "true"}}
	}
	c := modules.ThreeWay(it, !trust, diff)
	verb := "tap"
	if trust {
		verb = "tap+trust"
	}
	switch c.Action {
	case resource.Create:
		c.Label = verb
		if it.Desired.Implicit {
			c.Detail = "for tap-qualified packages"
		}
	case resource.Recreate:
		c.Label, c.Detail = verb, c.Reason
	case resource.Update:
		c.Label, c.Detail = "trust", "tapped, but brew refuses to load untrusted taps"
		if !it.InState {
			c.Label = "adopt+trust"
		}
	case resource.Adopt:
		c.Detail = "already tapped"
		c.NewState = tapRecord(it.Desired, "adopted")
	case resource.Delete, resource.Remove:
		var users []string
		for _, p := range m.snap.tapUsers(it.Addr.ID) {
			if !removing(rt, p) {
				users = append(users, p.FullName)
			}
		}
		if len(users) > 0 {
			c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
			c.Detail = "removed from spec; kept, still used by: " + strings.Join(users, ", ")
			break
		}
		c.Label, c.Detail = "untap", "removed from spec"
	case resource.Forget:
		c.Detail = "removed from spec, not tapped"
	}
	return c
}

// needsTrust never widens trust the user gave to single items of an implicit tap.
func (m *Mod) needsTrust(it *modules.PlanItem) bool {
	if it.Desired == nil {
		return false
	}
	// No snapshot means brew is not installed yet, and the brew a bootstrap installs has trust.
	if m.snap == nil {
		return true
	}
	if m.snap.trust == nil || m.snap.trust.taps[it.Addr.ID] {
		return false
	}
	if !it.Desired.Implicit {
		return true
	}
	return slices.ContainsFunc(m.tapItems[it.Addr.ID], func(n string) bool { return !m.snap.loads(n) })
}

func trusting(c *resource.Change) bool {
	return slices.ContainsFunc(c.Diff, func(d resource.AttrDiff) bool { return d.Name == "trusted" })
}

func removing(rt *modules.Runtime, p Pkg) bool {
	for _, a := range []resource.Address{addr(p.FullName), addr(p.Name)} {
		if c := rt.Pending(a); c != nil && c.Action.IsRemoval() {
			return true
		}
	}
	return false
}

func tapRecord(d *resource.Desired, origin string) resource.Attrs {
	if d != nil && d.Implicit {
		origin = "implicit"
	}
	if origin == "" {
		origin = "created"
	}
	return resource.Attrs{"origin": origin}
}

func (m *Mod) planPkg(rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	var pkg Pkg
	if it.Live.Exists {
		pkg, _ = it.Live.Data.(Pkg)
	}
	if it.Desired == nil {
		c := modules.ThreeWay(it, true, nil)
		switch c.Action {
		case resource.Remove:
			var remove []string
			if s := section(rt); s != nil {
				remove = s.Remove
			}
			c.Reason, _ = modules.AbsentReason(remove, it.Addr.ID)
			c.Label, c.Detail = "uninstall", c.Reason
		case resource.Delete:
			c.Label, c.Detail = "uninstall", "removed from spec ("+it.State.String("origin")+")"
		case resource.Forget:
			c.Detail = "removed from spec, not installed"
		}
		return c, nil
	}
	data := it.Desired.Data.(*Data)
	item := data.Item
	if it.Live.Exists && data.Kind == "" {
		data.Kind = pkg.Kind
	}
	if item.Hold && data.Kind == KindCask {
		return nil, fmt.Errorf("%s is a cask; casks cannot be pinned, drop hold", item.Name)
	}
	equal := true
	var diff []resource.AttrDiff
	verb := ""
	if it.Live.Exists && item.Hold != pkg.Pinned && (item.Hold || it.State.Bool("pinned")) {
		equal = false
		verb = "pin"
		if !item.Hold {
			verb = "unpin"
		}
		diff = append(diff, resource.AttrDiff{Name: "pinned", Old: fmt.Sprint(pkg.Pinned), New: fmt.Sprint(item.Hold)})
	}
	c := modules.ThreeWay(it, equal, diff)
	switch c.Action {
	case resource.Create:
		c.Label, c.Detail = "install", detail(data)
	case resource.Recreate:
		c.Label, c.Detail = "reinstall", c.Reason
	case resource.Adopt:
		c.Detail = "already installed"
		switch {
		case pkg.Hidden:
			c.Detail = "already installed, read once its tap is trusted"
		case pkg.Kind == KindFormula && !pkg.OnRequest:
			c.Detail = "already installed as a dependency"
		}
		c.NewState = record(it.Desired, pkg, "adopted")
	case resource.Update:
		c.Label = verb
		if !it.InState {
			c.Label = "adopt+" + verb
		}
	case resource.Noop:
		if it.InState {
			c.NewState = record(it.Desired, pkg, it.State.String("origin"))
		}
	}
	return c, nil
}

func detail(d *Data) string {
	var parts []string
	if d.Kind != "" {
		parts = append(parts, d.Kind)
	}
	if d.Item.Hold {
		parts = append(parts, "pin")
	}
	return strings.Join(parts, ", ")
}

func record(d *resource.Desired, p Pkg, origin string) resource.Attrs {
	if origin == "" {
		origin = "created"
	}
	st := resource.Attrs{"origin": origin, "kind": p.Kind, "version": p.Version}
	if d != nil {
		data := d.Data.(*Data)
		if d.Implicit {
			st["origin"] = "implicit"
		}
		if p.Kind == "" {
			st["kind"] = data.Kind
		}
		if data.Item.Hold {
			st["pinned"] = true
		}
	}
	return st
}

func (m *Mod) Preflight(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) error {
	_, haveBrew := m.Locate(rt)
	var unknown []*resource.Change
	var removals []*resource.Change
	for _, c := range cs {
		if c.Addr.Module != Module || c.Addr.ID == BootstrapID {
			continue
		}
		switch {
		case c.Action.IsRemoval():
			removals = append(removals, c)
		case c.Desired != nil && (c.Action == resource.Create || c.Action == resource.Recreate):
			// brew info taps a tap-qualified name's tap by itself, so those wait for apply.
			// brew info also fails on an untrusted tap, which apply trusts first.
			if t := tapOf(c.Addr.ID); c.Desired.Data.(*Data).Kind == "" && (t == "" || m.snap != nil && m.snap.taps[t] && m.snap.loads(c.Addr.ID)) {
				unknown = append(unknown, c)
			}
		}
	}
	if len(unknown) > 0 && haveBrew {
		names := make([]string, 0, len(unknown))
		for _, c := range unknown {
			names = append(names, c.Addr.ID)
		}
		// A failed lookup is retried per name at apply time, where it fails only the unknown package.
		if kinds, err := m.classifyBatch(ctx, rt, names); err == nil {
			for _, c := range unknown {
				data := c.Desired.Data.(*Data)
				data.Kind = kinds[c.Addr.ID]
				if data.Item.Hold && data.Kind == KindCask {
					return fmt.Errorf("%s is a cask; casks cannot be pinned, drop hold", c.Addr.ID)
				}
				if c.Action == resource.Create {
					c.Detail = detail(data)
				}
			}
		}
	}
	if len(removals) == 0 {
		return nil
	}
	gone := map[string]bool{}
	for _, c := range removals {
		gone[strings.ToLower(shortName(c.Addr.ID))] = true
		if p, ok := c.Live.Data.(Pkg); ok {
			gone[strings.ToLower(p.Name)] = true
		}
	}
	for _, c := range removals {
		p, ok := c.Live.Data.(Pkg)
		if !ok || p.Kind != KindFormula {
			continue
		}
		out, err := m.brew(ctx, rt, false, "uses", "--installed", "--recursive", c.Addr.ID)
		if err != nil {
			return fmt.Errorf("brew uses %s: %w", c.Addr.ID, err)
		}
		var users []string
		for _, u := range ParseLines(out) {
			if !gone[strings.ToLower(shortName(u))] {
				users = append(users, u)
			}
		}
		if len(users) > 0 {
			sort.Strings(users)
			c.Blocked = "still needed by: " + strings.Join(users, ", ")
		}
	}
	if rt.Config != nil && rt.Config.Packages.Autoremove {
		removals[0].Notes = append(removals[0].Notes, "then brew autoremove")
	}
	return nil
}

func (m *Mod) classifyBatch(ctx context.Context, rt *modules.Runtime, names []string) (map[string]string, error) {
	out, err := m.brew(ctx, rt, false, append([]string{"info", "--json=v2"}, names...)...)
	if err != nil {
		return nil, err
	}
	pkgs, err := ParseInfo(out)
	if err != nil {
		return nil, err
	}
	snap := newSnapshot(pkgs, nil)
	kinds := map[string]string{}
	for _, n := range names {
		p, ok := snap.lookup(n, "")
		if !ok {
			return nil, fmt.Errorf("no formula or cask named %s", n)
		}
		kinds[n] = p.Kind
	}
	return kinds, nil
}

// classify resolves names, falling back to one call per name so an unknown name fails alone.
func (m *Mod) classify(ctx context.Context, rt *modules.Runtime, names []string) (map[string]string, map[string]error) {
	if len(names) == 0 {
		return map[string]string{}, nil
	}
	if kinds, err := m.classifyBatch(ctx, rt, names); err == nil {
		return kinds, nil
	}
	kinds, errs := map[string]string{}, map[string]error{}
	for _, n := range names {
		k, err := m.classifyBatch(ctx, rt, []string{n})
		if err != nil {
			errs[n] = fmt.Errorf("no formula or cask named %s: %w", n, err)
			continue
		}
		kinds[n] = k[n]
	}
	return kinds, errs
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	results := map[resource.Address]resource.Result{}
	var boot, tapAdd, tapDel, install, pinOnly, adopt, removals []*resource.Change
	for _, c := range cs {
		switch {
		case c.Action == resource.Forget:
			results[c.Addr] = modules.Forgotten(c)
		case c.Addr.ID == BootstrapID:
			boot = append(boot, c)
		case c.Addr.Module == TapModule:
			switch {
			case c.Action == resource.Create || c.Action == resource.Recreate || c.Action == resource.Update:
				tapAdd = append(tapAdd, c)
			case c.Action.IsRemoval():
				tapDel = append(tapDel, c)
			default:
				results[c.Addr] = modules.OK(c, c.NewState)
			}
		default:
			switch c.Action {
			case resource.Create, resource.Recreate:
				install = append(install, c)
			case resource.Update:
				if c.Live != nil && c.Live.Exists {
					pinOnly = append(pinOnly, c)
				} else {
					install = append(install, c)
				}
			case resource.Adopt:
				adopt = append(adopt, c)
			case resource.Delete, resource.Remove:
				removals = append(removals, c)
			}
		}
	}
	for _, c := range boot {
		if err := m.bootstrap(ctx, rt); err != nil {
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
		} else {
			results[c.Addr] = resource.Result{Addr: c.Addr}
		}
	}
	for _, c := range tapAdd {
		if c.Action != resource.Update {
			if _, err := m.brew(ctx, rt, true, "tap", c.Addr.ID); err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				continue
			}
		}
		// Planned before brew was installed: trust only if the installed brew has the command.
		if trusting(c) && (m.snap != nil || m.observeTrust(ctx, rt) != nil) {
			if _, err := m.brew(ctx, rt, true, "trust", "--tap", c.Addr.ID); err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				continue
			}
		}
		origin := c.State.String("origin")
		if origin == "" && c.Action == resource.Update {
			origin = "adopted"
		}
		results[c.Addr] = modules.OK(c, tapRecord(c.Desired, origin))
	}
	m.reveal(ctx, rt, append(append([]*resource.Change(nil), pinOnly...), adopt...), results)
	if len(removals) > 0 {
		m.remove(ctx, rt, removals, results)
	}
	for _, c := range tapDel {
		if _, err := m.brew(ctx, rt, true, "untap", c.Addr.ID); err != nil {
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
			continue
		}
		if m.snap != nil && m.snap.trust != nil && m.snap.trust.taps[c.Addr.ID] {
			if _, err := m.brew(ctx, rt, true, "untrust", "--tap", c.Addr.ID); err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				continue
			}
		}
		results[c.Addr] = modules.Forgotten(c)
	}
	if len(install) > 0 {
		m.install(ctx, rt, install, results)
	}
	m.markOnRequest(ctx, rt, append(append([]*resource.Change(nil), pinOnly...), adopt...), results)
	var pin, unpin []string
	for _, c := range append(append([]*resource.Change(nil), install...), pinOnly...) {
		if _, failed := results[c.Addr]; failed {
			continue
		}
		data := c.Desired.Data.(*Data)
		pinned := c.Live != nil && c.Live.Exists && c.Live.Attrs.Bool("pinned")
		switch {
		case data.Item.Hold && data.Kind == KindCask:
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: fmt.Errorf("%s is a cask; casks cannot be pinned", c.Addr.ID)}
		case data.Item.Hold && !pinned:
			pin = append(pin, c.Addr.ID)
		case !data.Item.Hold && pinned:
			unpin = append(unpin, c.Addr.ID)
		}
	}
	for _, op := range []struct {
		verb  string
		names []string
	}{{"pin", pin}, {"unpin", unpin}} {
		if len(op.names) == 0 {
			continue
		}
		if _, err := m.brew(ctx, rt, true, append([]string{op.verb}, op.names...)...); err != nil {
			for _, n := range op.names {
				results[addr(n)] = resource.Result{Addr: addr(n), Err: err}
			}
		}
	}
	done := append(append(append([]*resource.Change(nil), install...), pinOnly...), adopt...)
	var snap *snapshot
	if len(install)+len(pinOnly) > 0 && !rt.Opts.DryRun {
		var err error
		if snap, err = m.observe(ctx, rt); err != nil {
			for _, c := range done {
				if _, ok := results[c.Addr]; !ok {
					results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				}
			}
		}
		m.snap = snap
	}
	for _, c := range done {
		if _, ok := results[c.Addr]; ok {
			continue
		}
		if c.Action == resource.Adopt {
			results[c.Addr] = modules.OK(c, c.NewState)
			continue
		}
		origin := "created"
		switch {
		case c.State.String("origin") != "":
			origin = c.State.String("origin")
		case c.Action == resource.Update && c.State == nil:
			origin = "adopted"
		}
		data := c.Desired.Data.(*Data)
		p := Pkg{Kind: data.Kind}
		if snap != nil {
			var ok bool
			if p, ok = snap.lookup(c.Addr.ID, data.Kind); !ok {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: fmt.Errorf("%s is not installed after brew install", c.Addr.ID)}
				continue
			}
		}
		results[c.Addr] = modules.OK(c, record(c.Desired, p, origin))
	}
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		if r, ok := results[c.Addr]; ok {
			out = append(out, r)
		} else {
			out = append(out, resource.Result{Addr: c.Addr})
		}
	}
	return out
}

func (m *Mod) install(ctx context.Context, rt *modules.Runtime, cs []*resource.Change, results map[resource.Address]resource.Result) {
	var unknown []string
	for _, c := range cs {
		if c.Desired.Data.(*Data).Kind == "" {
			unknown = append(unknown, c.Addr.ID)
		}
	}
	kinds, errs := map[string]string{}, map[string]error{}
	if len(unknown) > 0 {
		if _, ok := m.Locate(rt); ok || !rt.Opts.DryRun {
			kinds, errs = m.classify(ctx, rt, unknown)
		}
	}
	groups := map[string][]*resource.Change{}
	var single []*resource.Change
	for _, c := range cs {
		data := c.Desired.Data.(*Data)
		if data.Kind == "" {
			if err := errs[c.Addr.ID]; err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				continue
			}
			data.Kind = kinds[c.Addr.ID]
		}
		if data.Kind == "" {
			data.Kind = KindFormula
		}
		if len(data.Item.Args) > 0 {
			single = append(single, c)
			continue
		}
		groups[data.Kind] = append(groups[data.Kind], c)
	}
	run := func(kind string, list []*resource.Change, extra []string) {
		install := func(cs []*resource.Change) error {
			args := append([]string{"install", "--" + kind}, extra...)
			for _, c := range cs {
				args = append(args, c.Addr.ID)
			}
			_, err := m.brew(ctx, rt, true, args...)
			return err
		}
		err := install(list)
		if err == nil {
			return
		}
		if len(list) == 1 {
			results[list[0].Addr] = resource.Result{Addr: list[0].Addr, Err: err}
			return
		}
		// brew refuses the whole batch over one unknown name, so each package is retried alone.
		for _, c := range list {
			if err := install([]*resource.Change{c}); err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
			}
		}
	}
	for _, kind := range []string{KindFormula, KindCask} {
		if len(groups[kind]) > 0 {
			run(kind, groups[kind], nil)
		}
	}
	for _, c := range single {
		data := c.Desired.Data.(*Data)
		run(data.Kind, []*resource.Change{c}, data.Item.Args)
	}
}

// reveal reads kegs that were hidden behind an untrusted tap at plan time, now that the tap is trusted.
func (m *Mod) reveal(ctx context.Context, rt *modules.Runtime, cs []*resource.Change, results map[resource.Address]resource.Result) {
	var hidden []*resource.Change
	for _, c := range cs {
		if p, ok := c.Live.Data.(Pkg); ok && p.Hidden {
			hidden = append(hidden, c)
		}
	}
	if len(hidden) == 0 || rt.Opts.DryRun {
		return
	}
	snap, err := m.observe(ctx, rt)
	if err == nil {
		m.snap = snap
	}
	for _, c := range hidden {
		var p Pkg
		ok := false
		if err == nil {
			p, ok = snap.lookup(c.Addr.ID, KindFormula)
		}
		switch {
		case err != nil:
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
		case !ok:
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: fmt.Errorf("%s is installed, but brew does not load it from %s", c.Addr.ID, tapOf(c.Addr.ID))}
		default:
			c.Live = liveOf(p, true)
			if c.Action == resource.Adopt {
				c.NewState = record(c.Desired, p, "adopted")
			}
		}
	}
}

// markOnRequest marks adopted dependency formulae as installed on request, so brew autoremove keeps them.
func (m *Mod) markOnRequest(ctx context.Context, rt *modules.Runtime, cs []*resource.Change, results map[resource.Address]resource.Result) {
	var names []string
	var marked []*resource.Change
	for _, c := range cs {
		if p, ok := c.Live.Data.(Pkg); ok && c.State == nil && p.Kind == KindFormula && !p.OnRequest {
			names = append(names, c.Addr.ID)
			marked = append(marked, c)
		}
	}
	if len(names) == 0 {
		return
	}
	if _, err := m.brew(ctx, rt, true, append([]string{"tab", "--installed-on-request", "--formula"}, names...)...); err != nil {
		for _, c := range marked {
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
		}
	}
}

func (m *Mod) remove(ctx context.Context, rt *modules.Runtime, cs []*resource.Change, results map[resource.Address]resource.Result) {
	var unpin []string
	groups := map[string][]*resource.Change{}
	for _, c := range cs {
		p, _ := c.Live.Data.(Pkg)
		kind := p.Kind
		if kind == "" {
			kind = KindFormula
		}
		if p.Pinned {
			unpin = append(unpin, c.Addr.ID)
		}
		groups[kind] = append(groups[kind], c)
	}
	if len(unpin) > 0 {
		if _, err := m.brew(ctx, rt, true, append([]string{"unpin"}, unpin...)...); err != nil {
			for _, c := range cs {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
			}
			return
		}
	}
	ok := false
	for _, kind := range []string{KindFormula, KindCask} {
		list := groups[kind]
		if len(list) == 0 {
			continue
		}
		args := []string{"uninstall", "--" + kind}
		for _, c := range list {
			args = append(args, c.Addr.ID)
		}
		if _, err := m.brew(ctx, rt, true, args...); err != nil {
			for _, c := range list {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
			}
			continue
		}
		ok = true
		for _, c := range list {
			results[c.Addr] = resource.Result{Addr: c.Addr}
		}
	}
	if ok && rt.Config != nil && rt.Config.Packages.Autoremove {
		if _, err := m.brew(ctx, rt, true, "autoremove"); err != nil {
			for _, c := range cs {
				if results[c.Addr].Err == nil {
					results[c.Addr] = resource.Result{Addr: c.Addr, Err: fmt.Errorf("brew autoremove: %w", err)}
				}
			}
		}
	}
}

// Upgrade runs brew update, then brew upgrade for the named packages or all of them. Without names brew
// skips pinned formulae by itself; named ones fail on a pin, so they are filtered here.
func (m *Mod) Upgrade(ctx context.Context, rt *modules.Runtime, names []string) error {
	if _, ok := m.Locate(rt); !ok {
		return errors.New("brew is not installed")
	}
	var byKind map[string][]string
	if len(names) > 0 {
		snap, err := m.observe(ctx, rt)
		if err != nil {
			return err
		}
		byKind = map[string][]string{}
		for _, n := range names {
			if p, ok := snap.lookup(n, m.kindOf(rt, addr(n))); ok && !p.Pinned && !slices.Contains(byKind[p.Kind], p.FullName) {
				byKind[p.Kind] = append(byKind[p.Kind], p.FullName)
			}
		}
		if len(byKind) == 0 {
			return nil
		}
	}
	if _, err := m.brew(ctx, rt, true, "update"); err != nil {
		return err
	}
	upgrade := func(args ...string) error {
		if rt.Config != nil && rt.Config.Brew.Greedy || rt.Spec != nil && rt.Spec.Update != nil && rt.Spec.Update.Greedy {
			args = append([]string{"--greedy"}, args...)
		}
		_, err := m.brew(ctx, rt, true, append([]string{"upgrade"}, args...)...)
		return err
	}
	if byKind == nil {
		return upgrade()
	}
	for _, kind := range []string{KindFormula, KindCask} {
		if list := byKind[kind]; len(list) > 0 {
			if err := upgrade(append([]string{"--" + kind}, list...)...); err != nil {
				return err
			}
		}
	}
	return nil
}
