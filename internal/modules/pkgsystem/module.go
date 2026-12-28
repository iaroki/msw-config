package pkgsystem

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/ytree"
)

const Module = "packages.system"

// sharedReposChanged is set by the repos module after any repo change; the next install refreshes the cache.
const sharedReposChanged = "repos.changed"

// Data is the desired package request.
type Data struct {
	Item spec.PkgItem
}

type Mod struct {
	modules.Base
	// NewBackend overrides backend selection (tests).
	NewBackend func(rt *modules.Runtime) Backend
	backend    Backend
	installed  map[string]Pkg
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankPackagesSystem }

// Backend returns the active backend for this run.
func (m *Mod) Backend(rt *modules.Runtime) Backend {
	if m.backend != nil {
		return m.backend
	}
	if m.NewBackend != nil {
		m.backend = m.NewBackend(rt)
		return m.backend
	}
	switch rt.Facts.SystemPM {
	case "apt":
		ttl := 3600 * time.Second // 1h
		if rt.Config != nil {
			ttl = time.Duration(rt.Config.Packages.AptCacheTTL) * time.Second
		}
		m.backend = &Apt{Run: rt.Run, CacheTTL: ttl}
	case "dnf", "dnf5":
		m.backend = &Dnf{Run: rt.Run, Bin: rt.Facts.SystemPM, V5: rt.Facts.SystemPM == "dnf5"}
	}
	return m.backend
}

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "linux" {
		return false, "no apt or dnf on " + rt.Facts.OS
	}
	if m.Backend(rt) == nil {
		return false, "no supported system package manager (apt or dnf) found"
	}
	return true, ""
}

func addr(name string) resource.Address { return resource.Addr(Module, name) }

// section is the spec's packages.system, empty when the spec has none.
func section(rt *modules.Runtime) *spec.PkgSection {
	if rt.Spec == nil || rt.Spec.Packages.System == nil {
		return &spec.PkgSection{}
	}
	return rt.Spec.Packages.System
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil || rt.Spec.Packages.System == nil {
		return ds, nil
	}
	sec := rt.Spec.Packages.System
	for _, it := range sec.Install {
		d := &resource.Desired{Addr: addr(it.Name), Data: &Data{Item: it}, Pos: it.Pos, Attrs: resource.Attrs{}}
		if it.Version != "" {
			d.Attrs["pin"] = it.Version
		}
		if it.Hold {
			d.Attrs["held"] = true
			if rt.Facts.SystemPM == "dnf" {
				ds.Injections = append(ds.Injections, modules.Injection{Addr: addr("python3-dnf-plugin-versionlock"), From: d.Addr, Reason: "hold needs the dnf versionlock plugin"})
			}
		}
		for _, r := range it.Requires {
			a, err := resource.ParseAddress(r)
			if err != nil {
				return nil, err
			}
			d.Requires = append(d.Requires, a)
		}
		ds.Resources = append(ds.Resources, d)
	}
	for _, r := range sec.Remove {
		ds.Absents = append(ds.Absents, resource.Absent{Module: Module, Pattern: r})
	}
	if sec.Exclusive {
		ds.Exclusive = append(ds.Exclusive, Module)
	}
	return ds, nil
}

func (m *Mod) Inject(_ *modules.Runtime, a resource.Address) (*resource.Desired, error) {
	return &resource.Desired{Addr: a, Data: &Data{Item: spec.PkgItem{Name: a.ID}}, Implicit: true, Attrs: resource.Attrs{}}, nil
}

// repoModules are the repo address modules of the active backend; the first one holds named repos.
func repoModules(pm string) []string {
	if pm == "apt" {
		return []string{"repos.apt"}
	}
	return []string{"repos.dnf", "repos.copr", "repos.enable", "repos.release"}
}

func (m *Mod) Edges(rt *modules.Runtime, inv *modules.Inventory) []graph.Edge {
	var edges []graph.Edge
	mods := repoModules(rt.Facts.SystemPM)
	var repos []resource.Address
	for _, rm := range mods {
		for _, r := range inv.InModule(rm) {
			if inv.Desired[r] != nil {
				repos = append(repos, r)
			}
		}
	}
	for _, a := range inv.InModule(Module) {
		d := inv.Desired[a]
		if d == nil {
			if repo := inv.State[a].String("repo"); repo != "" {
				edges = append(edges, graph.Edge{From: a, To: resource.Addr(mods[0], repo), Kind: graph.Hard, Reason: "repo (state)"})
			}
			continue
		}
		// Implicit packages (dnf-plugins-core for COPR) may be what a repo needs, so they do not wait for repos.
		if !d.Implicit {
			for _, r := range repos {
				edges = append(edges, graph.Edge{From: a, To: r, Kind: graph.Order, Reason: "rule: repos before packages"})
			}
		}
		if repo := d.Data.(*Data).Item.Repo; repo != "" {
			edges = append(edges, graph.Edge{From: a, To: resource.Addr(mods[0], repo), Kind: graph.Hard, Reason: "repo"})
		}
	}
	return edges
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	b := m.Backend(rt)
	inst, err := b.Installed(ctx)
	if err != nil {
		return nil, err
	}
	m.installed = inst
	names := make([]string, 0, len(q.Addrs))
	for _, a := range q.Addrs {
		names = append(names, a.ID)
	}
	found, err := lookup(ctx, b, inst, names, exactNames(rt))
	if err != nil {
		return nil, err
	}
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	claimed := map[string]resource.Address{}
	for _, a := range q.Addrs {
		obs.Live[a] = liveOf(found[a.ID])
		if p := found[a.ID]; p != nil {
			claimed[baseName(p.Name)] = a
		}
	}
	if len(q.Patterns) == 0 && !q.Enumerate {
		return obs, nil
	}
	present := map[resource.Address]bool{}
	add := func(name string) {
		p, ok := inst[baseName(name)]
		if !ok {
			return
		}
		a, ok := claimed[baseName(name)]
		if !ok {
			p.Name, a = name, addr(name)
			obs.Live[a] = liveOf(&p)
		}
		present[a] = true
	}
	// Exclusive mode sees only top-level packages you installed; remove: patterns may name any package.
	if q.Enumerate {
		top, err := b.Manual(ctx)
		if err != nil {
			return nil, err
		}
		for _, n := range top {
			add(n)
		}
	}
	for _, ab := range q.Patterns {
		re, err := resource.GlobRegexp(ab.Pattern)
		if err != nil {
			return nil, err
		}
		for n := range inst {
			if re.MatchString(n) {
				add(n)
			}
		}
	}
	for a := range present {
		obs.Present = append(obs.Present, a)
	}
	resource.SortAddresses(obs.Present)
	return obs, nil
}

// lookup finds the installed package behind each name: the package itself (apt "name:arch" included),
// the package that provides it (apt virtual packages, rpm provides) unless the name is in exact, or for
// "@group" and "@^environment" an installed dnf group.
func lookup(ctx context.Context, b Backend, inst map[string]Pkg, names []string, exact map[string]bool) (map[string]*Pkg, error) {
	found := map[string]*Pkg{}
	var provided, groups []string
	for _, n := range names {
		if p, ok := inst[n]; ok {
			found[n] = &p
			continue
		}
		if p, ok := inst[baseName(n)]; ok {
			p.Name = n
			found[n] = &p
			continue
		}
		switch {
		case strings.HasPrefix(n, "@"):
			groups = append(groups, n)
		case !exact[n]:
			provided = append(provided, n)
		}
	}
	if pb, ok := b.(Provider); ok && len(provided) > 0 {
		// Provider lookups are best effort: a name nothing provides is simply not installed.
		res, _ := pb.WhatProvides(ctx, provided)
		for n, real := range res {
			if p, ok := inst[real]; ok {
				found[n] = &p
			}
		}
	}
	if gb, ok := b.(Grouper); ok && len(groups) > 0 {
		envs := slices.ContainsFunc(groups, func(g string) bool { return strings.HasPrefix(g, "@^") })
		installed, err := gb.Groups(ctx, envs)
		if err != nil {
			return nil, fmt.Errorf("list installed groups: %w", err)
		}
		for _, g := range groups {
			if installed[strings.ToLower(strings.TrimPrefix(g, "@"))] {
				found[g] = &Pkg{Name: g}
			}
		}
	}
	return found, nil
}

func liveOf(p *Pkg) *resource.Live {
	if p == nil {
		return &resource.Live{}
	}
	return &resource.Live{Exists: true, Attrs: resource.Attrs{"version": p.Version, "held": p.Held}, Data: *p}
}

// livePkg is the observed package of a change, if it exists.
func livePkg(c *resource.Change) (Pkg, bool) {
	if c.Live == nil || !c.Live.Exists {
		return Pkg{}, false
	}
	p, ok := c.Live.Data.(Pkg)
	return p, ok
}

// pkgName is the installed package behind a change, which differs from its id for provided names.
func pkgName(c *resource.Change) string {
	if p, ok := livePkg(c); ok && p.Name != "" {
		return p.Name
	}
	return c.Addr.ID
}

// needsInstall reports whether a desired change runs the package manager's install: the package is
// missing, or its version is off the pin. Other changes only adopt or toggle the hold.
func needsInstall(c *resource.Change) bool {
	p, live := livePkg(c)
	return !live || !MatchVersion(c.Desired.Data.(*Data).Item.Version, p.Version)
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	live := it.Live
	var pkg Pkg
	if live.Exists {
		pkg = live.Data.(Pkg)
	}
	if it.Desired == nil {
		c := modules.ThreeWay(it, true, nil)
		switch c.Action {
		case resource.Remove:
			reason, byName := modules.AbsentReason(section(rt).Remove, it.Addr.ID)
			c.Label, c.Reason, c.Detail = "uninstall", reason, reason
			// A glob or exclusive mode passes over a guarded package; naming one is blocked.
			if why := guarded(rt, pkg); why != "" {
				if byName {
					c.Blocked = pkg.Name + " " + why
					break
				}
				c.Action, c.Label, c.Reason, c.Detail = resource.Noop, "", "", "kept: "+pkg.Name+" "+why
				rt.Notice("%s: kept %s, which %s (%s)", Module, pkg.Name, why, reason)
			}
		case resource.Delete:
			origin := it.State.String("origin")
			if owner := releaseOwner(rt, it.Addr.ID); owner != "" {
				c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
				c.Detail = "now managed by repos.release." + owner + "; kept installed"
				break
			}
			if origin == "implicit" {
				c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
				c.Detail = "implicit dependency no longer needed; kept installed"
				break
			}
			c.Label = "uninstall"
			c.Detail = "removed from spec (" + origin + ")"
			if isSwapBack(c) {
				c.Label = "swap back"
				c.Detail = "restores " + restoreOf(c) + " (removed from spec)"
			}
			if why := guarded(rt, pkg); why != "" {
				c.Blocked = pkg.Name + " " + why
			}
		case resource.Forget:
			c.Detail = "removed from spec, not installed"
		}
		return c, nil
	}
	item := it.Desired.Data.(*Data).Item
	equal := true
	var diff []resource.AttrDiff
	var notes []string
	if live.Exists {
		if item.Version != "" && !MatchVersion(item.Version, pkg.Version) {
			equal = false
			diff = append(diff, resource.AttrDiff{Name: "version", Old: pkg.Version, New: item.Version})
		}
		if item.Hold != pkg.Held && (item.Hold || it.State.Bool("held")) {
			equal = false
			verb := "hold"
			if !item.Hold {
				verb = "unhold"
			}
			notes = append(notes, verb)
			diff = append(diff, resource.AttrDiff{Name: "held", Old: fmt.Sprint(pkg.Held), New: fmt.Sprint(item.Hold)})
		}
	}
	c := modules.ThreeWay(it, equal, diff)
	switch c.Action {
	case resource.Create:
		c.Label = "install"
		c.Detail = pinDetail(item, "")
	case resource.Recreate:
		c.Label = "reinstall"
		c.Detail = c.Reason
	case resource.Adopt:
		c.Detail = "already installed"
		if pkg.Name != "" && pkg.Name != it.Addr.ID && !strings.HasPrefix(it.Addr.ID, "@") && baseName(pkg.Name) != baseName(it.Addr.ID) {
			c.Detail = "already installed as " + pkg.Name + ", which provides " + it.Addr.ID
		}
		c.NewState = record(it.Desired, pkg, "adopted")
	case resource.Update:
		c.Label = "update"
		if !it.InState {
			c.Label = "adopt+update"
		}
		var parts []string
		for _, d := range diff {
			if d.Name == "version" {
				parts = append(parts, d.Old+" -> "+pinDetail(item, ""))
			}
		}
		parts = append(parts, notes...)
		c.Detail = strings.Join(parts, ", ")
		if it.InState && it.State.String("version") != "" && it.State.String("version") != pkg.Version {
			c.Drift = true
		}
	case resource.Noop:
		if it.InState {
			c.NewState = record(it.Desired, pkg, it.State.String("origin"))
			if r := it.State.String("replaced"); r != "" && len(item.Replaces) > 0 {
				c.NewState["replaced"] = r
			}
			if it.State.String("origin") == "implicit" && !it.Desired.Implicit {
				c.Action, c.Label, c.Detail, c.StateOnly = resource.Adopt, "adopt", "now listed in the spec", true
			}
		}
	}
	if len(item.Replaces) > 0 {
		m.planReplace(it, c)
	}
	if it.Desired.Implicit && c.Action != resource.Noop {
		c.Detail = strings.TrimSpace(c.Detail + " (implicit)")
	}
	return c, nil
}

func pinDetail(item spec.PkgItem, resolved string) string {
	var parts []string
	switch {
	case resolved != "" && item.Version != "":
		parts = append(parts, resolved+" (pin "+item.Version+")")
	case item.Version != "":
		parts = append(parts, "pin "+item.Version)
	}
	if item.Hold {
		parts = append(parts, "hold")
	}
	if item.Source != "" {
		parts = append(parts, "from "+item.Source)
	}
	return strings.Join(parts, ", ")
}

func record(d *resource.Desired, p Pkg, origin string) resource.Attrs {
	switch {
	case d.Implicit:
		origin = "implicit"
	case origin == "implicit":
		origin = "adopted"
	case origin == "":
		origin = "created"
	}
	item := d.Data.(*Data).Item
	st := resource.Attrs{"origin": origin, "version": p.Version}
	if item.Version != "" {
		st["pin"] = item.Version
	}
	if item.Hold {
		st["held"] = true
	}
	if item.Repo != "" {
		st["repo"] = item.Repo
	}
	if item.Source != "" {
		st["source"] = item.Source
	}
	return st
}

// protectedSystem stand in for the Essential flag on rpm systems.
var protectedSystem = []string{"systemd", "glibc", "dnf", "dnf5", "rpm", "sudo", "bash", "coreutils", "kernel*", "filesystem", "setup"}

// Preflight resolves pins for display and downgrade checks, and runs the collateral check for removals.
// Pins are resolved from the current package cache without refreshing it, so plan stays read-only;
// install resolves them again after the refresh.
func (m *Mod) Preflight(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) error {
	b := m.Backend(rt)
	var removals, missing []*resource.Change
	for _, c := range cs {
		switch {
		case isSwapBack(c):
			if c.Blocked == "" {
				if err := m.previewReplace(ctx, rt, b, c); err != nil {
					return err
				}
			}
		case c.Action.IsRemoval():
			removals = append(removals, c)
		case c.Desired != nil && c.Action != resource.Forget:
			if needsInstall(c) {
				m.previewPin(ctx, rt, b, c)
			}
			switch _, live := livePkg(c); {
			case m.isReplace(c, m.installed):
				if olds := installedOlds(itemOf(c), m.installed); len(olds) > 0 && !live && !strings.HasPrefix(c.Detail, "replaces ") {
					c.Detail = joinDetail("replaces "+strings.Join(olds, ", "), c.Detail)
				}
				if err := m.previewReplace(ctx, rt, b, c); err != nil {
					return err
				}
			case !live && itemOf(c).Source == "":
				missing = append(missing, c)
			}
		}
	}
	m.checkAvailable(ctx, rt, b, missing)
	if len(removals) == 0 {
		return nil
	}
	return m.checkRemovals(ctx, rt, b, removals)
}

func (m *Mod) previewPin(ctx context.Context, rt *modules.Runtime, b Backend, c *resource.Change) {
	item := c.Desired.Data.(*Data).Item
	if item.Version == "" || item.Source != "" {
		return
	}
	if reposPending(rt, item) {
		c.Detail = pinDetail(item, "") + " (resolved after the repo is added)"
		return
	}
	v, err := b.ResolveVersion(ctx, item.Name, item.Version)
	if err != nil {
		c.Detail = pinDetail(item, "") + " (resolved after the cache refresh)"
		c.Notes = append(c.Notes, err.Error())
		return
	}
	c.Detail = pinDetail(item, v)
	if p, live := livePkg(c); live && b.Compare(v, p.Version) < 0 && len(installedOlds(item, m.installed)) == 0 {
		c.Downgrade = true
		c.Label = "downgrade"
		c.Detail = p.Version + " -> " + pinDetail(item, v)
		if !rt.Opts.AllowDowngrade && !rt.Opts.Interactive {
			c.Blocked = "downgrade needs --allow-downgrade"
		}
	}
}

func privilegeTool(rt *modules.Runtime) string {
	if rt.Config != nil && rt.Config.Privilege.Method != "" {
		return rt.Config.Privilege.Method
	}
	return "sudo"
}

// isPrivilegeTool matches the package of the tool msw elevates with; doas ships as "opendoas" on Fedora.
func isPrivilegeTool(rt *modules.Runtime, name string) bool {
	if rt.Facts.Root {
		return false
	}
	tool := privilegeTool(rt)
	return name == tool || tool == "doas" && name == "opendoas"
}

// guarded says why a package must not be removed ("is Essential"), or returns "".
func guarded(rt *modules.Runtime, p Pkg) string {
	n := baseName(p.Name)
	switch {
	case isPrivilegeTool(rt, n):
		return "is the privilege tool msw runs with (privilege.method)"
	case p.Essential:
		return "is Essential"
	case p.Priority == "required" || p.Priority == "important":
		return "has priority " + p.Priority
	}
	var protected []string
	if rt.Config != nil {
		protected = rt.Config.Removal.Protected
	}
	if rt.Facts.SystemPM != "apt" {
		protected = append(slices.Clone(protected), protectedSystem...)
	}
	for _, pat := range protected {
		if ok, _ := path.Match(pat, n); ok {
			return "is protected (" + pat + ")"
		}
	}
	return ""
}

// checkRemovals simulates the removals as one transaction and blocks the batch when it would also take a
// guarded, held or spec-installed package, or more packages than the removal policy allows.
func (m *Mod) checkRemovals(ctx context.Context, rt *modules.Runtime, b Backend, removals []*resource.Change) error {
	pending, sim, err := simulate(ctx, b, removals)
	if err != nil || len(pending) == 0 {
		return err
	}
	requested := map[string]bool{}
	for _, c := range pending {
		requested[baseName(pkgName(c))] = true
	}
	var collateral []Pkg
	for _, p := range sim {
		if requested[baseName(p.Name)] {
			continue
		}
		if ip, ok := m.installed[baseName(p.Name)]; ok {
			p.Essential, p.Priority, p.Held = ip.Essential, ip.Priority, ip.Held
		}
		collateral = append(collateral, p)
	}
	if len(collateral) == 0 {
		return nil
	}
	counted := len(collateral)
	if slices.ContainsFunc(pending, isGroup) {
		// A group removal is meant to take the group's packages, so only what the plain package removals take counts.
		if counted, err = packageCollateral(ctx, b, pending, requested); err != nil {
			return err
		}
	}
	block, err := m.collateralBlock(ctx, rt, b, collateral, counted, "removal")
	if err != nil {
		return err
	}
	cnames := make([]string, 0, len(collateral))
	for _, p := range collateral {
		cnames = append(cnames, p.Name)
	}
	sort.Strings(cnames)
	// The simulation covers the whole batch, so the note goes on the first removal.
	first := pending[0]
	first.Collateral = cnames
	first.Notes = append(first.Notes, "also removes: "+strings.Join(cnames, ", "))
	if block != "" {
		for _, c := range pending {
			c.Blocked = block
		}
	}
	return nil
}

func isGroup(c *resource.Change) bool { return strings.HasPrefix(pkgName(c), "@") }

// packageCollateral counts what the batch's package removals take beyond the requested packages, leaving out its groups.
func packageCollateral(ctx context.Context, b Backend, pending []*resource.Change, requested map[string]bool) (int, error) {
	var names []string
	for _, c := range pending {
		if !isGroup(c) {
			names = append(names, pkgName(c))
		}
	}
	if len(names) == 0 {
		return 0, nil
	}
	sim, err := b.SimulateRemove(ctx, names)
	if err != nil {
		return 0, fmt.Errorf("simulate removal: %w", err)
	}
	n := 0
	for _, p := range sim {
		if !requested[baseName(p.Name)] {
			n++
		}
	}
	return n, nil
}

// kept lists the installed packages behind the spec's install list, targeted or not.
func (m *Mod) kept(ctx context.Context, rt *modules.Runtime, b Backend) (map[string]bool, error) {
	var names []string
	for _, it := range section(rt).Install {
		names = append(names, it.Name)
	}
	found, err := lookup(ctx, b, m.installed, names, exactNames(rt))
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	for _, p := range found {
		kept[baseName(p.Name)] = true
	}
	return kept, nil
}

// simulate dry-runs the removals that are not blocked yet as one transaction. A removal the package manager
// refuses for protected packages is blocked: when it names a requested package, that package is blocked and
// the rest simulated again; otherwise the whole batch is.
func simulate(ctx context.Context, b Backend, removals []*resource.Change) ([]*resource.Change, []Pkg, error) {
	for {
		pending := slices.DeleteFunc(slices.Clone(removals), func(c *resource.Change) bool { return c.Blocked != "" })
		if len(pending) == 0 {
			return nil, nil, nil
		}
		names := make([]string, 0, len(pending))
		for _, c := range pending {
			names = append(names, pkgName(c))
		}
		sim, err := b.SimulateRemove(ctx, names)
		var pe *ProtectedError
		if !errors.As(err, &pe) {
			if err != nil {
				return nil, nil, fmt.Errorf("simulate removal: %w", err)
			}
			return pending, sim, nil
		}
		direct := false
		for _, c := range pending {
			if n := pkgName(c); slices.Contains(pe.Names, baseName(n)) {
				c.Blocked = n + " is protected by " + b.Name()
				direct = true
			}
		}
		if !direct {
			for _, c := range pending {
				c.Blocked = "collateral removal: " + strings.Join(pe.Names, ", ") + " protected by " + b.Name()
			}
			return nil, nil, nil
		}
	}
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	b := m.Backend(rt)
	errs := map[resource.Address]error{}
	fail := func(list []*resource.Change, err error) {
		for _, c := range list {
			if errs[c.Addr] == nil {
				errs[c.Addr] = err
			}
		}
	}
	// replaced records the packages each change swapped out, for state.
	replaced := map[resource.Address][]string{}
	var install, keep, removals, swapBack []*resource.Change
	for _, c := range cs {
		switch {
		case isSwapBack(c):
			swapBack = append(swapBack, c)
		case c.Action.IsRemoval():
			removals = append(removals, c)
		case c.Action == resource.Forget || c.Desired == nil:
		case needsInstall(c):
			install = append(install, c)
		default:
			keep = append(keep, c)
		}
	}
	if len(removals) > 0 {
		names := make([]string, 0, len(removals))
		for _, c := range removals {
			names = append(names, pkgName(c))
		}
		err := b.Hold(ctx, heldNames(removals), false)
		if err == nil {
			err = b.Remove(ctx, names, true)
		}
		if err == nil && rt.Config != nil && rt.Config.Packages.Autoremove {
			err = b.Autoremove(ctx)
		}
		if err != nil {
			fail(removals, err)
		}
	}
	for _, c := range swapBack {
		err := b.Hold(ctx, heldNames([]*resource.Change{c}), false)
		if t, ok := b.(Transactor); err == nil && ok {
			err = t.Swap(ctx, pkgName(c), Req{Name: restoreOf(c)}, TxOpts{AllowErasing: true})
		}
		if err != nil {
			fail([]*resource.Change{c}, err)
		}
	}
	if len(install) > 0 {
		m.install(ctx, rt, b, install, errs, replaced)
	}
	m.removeReplaced(ctx, rt, b, keep, errs, replaced)
	desired := append(append([]*resource.Change(nil), install...), keep...)
	var adopted []string
	for _, c := range desired {
		adopting := c.State == nil || c.State.String("origin") == "implicit"
		if _, live := livePkg(c); live && adopting && !c.Desired.Implicit && errs[c.Addr] == nil && !strings.HasPrefix(pkgName(c), "@") {
			adopted = append(adopted, pkgName(c))
		}
	}
	if err := b.MarkManual(ctx, adopted); err != nil {
		for _, c := range desired {
			if slices.Contains(adopted, pkgName(c)) {
				fail([]*resource.Change{c}, err)
			}
		}
	}
	final := map[resource.Address]Pkg{}
	for _, c := range desired {
		final[c.Addr], _ = livePkg(c)
	}
	if len(desired) > 0 && !rt.Opts.DryRun {
		if err := reobserve(ctx, b, desired, final, errs, exactNames(rt)); err != nil {
			fail(desired, err)
		}
	}
	var hold, unhold []string
	var holdCs, unholdCs []*resource.Change
	for _, c := range desired {
		if errs[c.Addr] != nil {
			continue
		}
		live, _ := livePkg(c)
		// A hold msw did not set stays; install released every hold of the packages it changed.
		want := c.Desired.Data.(*Data).Item.Hold || live.Held && !c.State.Bool("held")
		held := live.Held && !needsInstall(c)
		name := cmp.Or(final[c.Addr].Name, c.Addr.ID)
		switch {
		case want && !held:
			hold, holdCs = append(hold, name), append(holdCs, c)
		case !want && held:
			unhold, unholdCs = append(unhold, name), append(unholdCs, c)
		}
	}
	if err := b.Hold(ctx, hold, true); err != nil {
		fail(holdCs, err)
	}
	if err := b.Hold(ctx, unhold, false); err != nil {
		fail(unholdCs, err)
	}
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		switch {
		case errs[c.Addr] != nil:
			out = append(out, resource.Result{Addr: c.Addr, Err: errs[c.Addr]})
		case c.Desired == nil:
			out = append(out, resource.Result{Addr: c.Addr})
		default:
			st := record(c.Desired, final[c.Addr], origin(c))
			if r := replaced[c.Addr]; len(r) > 0 {
				st["replaced"] = strings.Join(r, ",")
			} else if prev := c.State.String("replaced"); prev != "" && len(itemOf(c).Replaces) > 0 {
				st["replaced"] = prev
			}
			out = append(out, modules.OK(c, st))
		}
	}
	return out
}

// removeReplaced removes the old packages still installed next to an installed target, as one simulated removal each.
func (m *Mod) removeReplaced(ctx context.Context, rt *modules.Runtime, b Backend, cs []*resource.Change, errs map[resource.Address]error, replaced map[resource.Address][]string) {
	var todo []*resource.Change
	for _, c := range cs {
		if len(itemOf(c).Replaces) > 0 && errs[c.Addr] == nil {
			todo = append(todo, c)
		}
	}
	if len(todo) == 0 {
		return
	}
	inst := m.installed
	if !rt.Opts.DryRun {
		var err error
		if inst, err = b.Installed(ctx); err != nil {
			for _, c := range todo {
				errs[c.Addr] = err
			}
			return
		}
	}
	for _, c := range todo {
		olds := installedOlds(itemOf(c), inst)
		if len(olds) == 0 {
			continue
		}
		if err := b.Remove(ctx, olds, true); err != nil {
			errs[c.Addr] = err
			continue
		}
		replaced[c.Addr] = olds
	}
}

// reobserve reads the packages back after the transaction, so state records what is installed.
func reobserve(ctx context.Context, b Backend, cs []*resource.Change, final map[resource.Address]Pkg, errs map[resource.Address]error, exact map[string]bool) error {
	inst, err := b.Installed(ctx)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(cs))
	for _, c := range cs {
		names = append(names, c.Addr.ID)
	}
	found, err := lookup(ctx, b, inst, names, exact)
	if err != nil {
		return err
	}
	for _, c := range cs {
		switch p := found[c.Addr.ID]; {
		case p != nil:
			final[c.Addr] = *p
		case errs[c.Addr] == nil:
			errs[c.Addr] = fmt.Errorf("%s is not installed after the transaction", c.Addr.ID)
		}
	}
	return nil
}

// origin is how a package came under management: kept from state, adopted when it was already installed, else created.
func origin(c *resource.Change) string {
	if o := c.State.String("origin"); o != "" {
		return o
	}
	if _, live := livePkg(c); live {
		return "adopted"
	}
	return "created"
}

// heldNames lists the held packages among the changes, which must be released before apt or dnf may change them.
func heldNames(cs []*resource.Change) []string {
	var names []string
	for _, c := range cs {
		if p, live := livePkg(c); live && p.Held {
			names = append(names, p.Name)
		}
	}
	return names
}

// install runs one transaction per set of transaction options; when one fails, each package is retried alone
// so one unavailable package fails by itself. Items with replaces run alone: a swap, or an install that may
// erase what they replace.
func (m *Mod) install(ctx context.Context, rt *modules.Runtime, b Backend, cs []*resource.Change, errs map[resource.Address]error, replaced map[resource.Address][]string) {
	if err := b.Refresh(ctx, rt.Shared(sharedReposChanged) == true); err != nil {
		for _, c := range cs {
			errs[c.Addr] = err
		}
		return
	}
	rt.SetShared(sharedReposChanged, false)
	var ready []*resource.Change
	reqs := map[resource.Address]Req{}
	for _, c := range cs {
		r, cleanup, err := m.request(ctx, rt, b, c)
		defer cleanup()
		if err != nil {
			errs[c.Addr] = err
			continue
		}
		ready = append(ready, c)
		reqs[c.Addr] = r
	}
	if len(ready) == 0 {
		return
	}
	if err := b.Hold(ctx, heldNames(ready), false); err != nil {
		for _, c := range ready {
			errs[c.Addr] = err
		}
		return
	}
	t, transactor := b.(Transactor)
	batches := map[string][]*resource.Change{}
	var keys []string
	for _, c := range ready {
		item := itemOf(c)
		if len(item.Replaces) > 0 && transactor {
			m.replace(ctx, rt, b, t, c, reqs[c.Addr], errs, replaced)
			continue
		}
		k := txOpts(item).key()
		if _, ok := batches[k]; !ok {
			keys = append(keys, k)
		}
		batches[k] = append(batches[k], c)
	}
	for _, k := range keys {
		batch := batches[k]
		opts := txOpts(itemOf(batch[0]))
		run := func(rs []Req) error {
			if transactor {
				return t.InstallWith(ctx, rs, opts)
			}
			return b.Install(ctx, rs)
		}
		rs := make([]Req, 0, len(batch))
		for _, c := range batch {
			rs = append(rs, reqs[c.Addr])
		}
		if err := run(rs); err != nil {
			if len(rs) == 1 {
				errs[batch[0].Addr] = err
				continue
			}
			for i, r := range rs {
				if err := run([]Req{r}); err != nil {
					errs[batch[i].Addr] = err
				}
			}
		}
	}
	var rehold []string
	for _, c := range ready {
		if p, live := livePkg(c); live && p.Held && errs[c.Addr] != nil {
			rehold = append(rehold, p.Name)
		}
	}
	// Best effort: a package whose install failed keeps the hold it had; its install error is what gets reported.
	_ = b.Hold(ctx, rehold, true)
}

// replace installs an item with replaces in its own transaction: dnf swap when an old package is installed,
// else an install allowed to erase what the item replaces. Old packages left after the swap are removed.
func (m *Mod) replace(ctx context.Context, rt *modules.Runtime, b Backend, t Transactor, c *resource.Change, r Req, errs map[resource.Address]error, replaced map[resource.Address][]string) {
	item := itemOf(c)
	opts := txOpts(item)
	inst := m.installed
	if !rt.Opts.DryRun {
		var err error
		if inst, err = b.Installed(ctx); err != nil {
			errs[c.Addr] = err
			return
		}
	}
	olds := installedOlds(item, inst)
	if len(olds) == 0 {
		if err := t.InstallWith(ctx, []Req{r}, opts); err != nil {
			errs[c.Addr] = err
		}
		return
	}
	if err := t.Swap(ctx, olds[0], r, opts); err != nil {
		errs[c.Addr] = err
		return
	}
	replaced[c.Addr] = olds
	if len(olds) == 1 || rt.Opts.DryRun {
		return
	}
	inst, err := b.Installed(ctx)
	if err == nil {
		if rest := installedOlds(item, inst); len(rest) > 0 {
			err = b.Remove(ctx, rest, true)
		}
	}
	if err != nil {
		errs[c.Addr] = err
	}
}

// request builds the install request: a downloaded or direct package URL, or the newest version matching the pin.
func (m *Mod) request(ctx context.Context, rt *modules.Runtime, b Backend, c *resource.Change) (Req, func(), error) {
	item := c.Desired.Data.(*Data).Item
	r := Req{Name: item.Name}
	nothing := func() {}
	ext := ".rpm"
	if rt.Facts.SystemPM == "apt" {
		ext = ".deb"
	}
	switch {
	case item.Source != "" && b.URLInstallDirect() && item.Sha256 == "" && fileName(item.Source, ext) != "":
		r.URL = item.Source
	case item.Source != "":
		dir, file, err := download(ctx, rt, item, ext)
		cleanup := func() {
			if dir != "" {
				_ = os.RemoveAll(dir)
			}
		}
		r.File = file
		return r, cleanup, err
	case item.Version != "":
		v, err := b.ResolveVersion(ctx, item.Name, item.Version)
		if err != nil {
			return r, nothing, err
		}
		r.Version = v
		if p, live := livePkg(c); live && b.Compare(v, p.Version) < 0 {
			if !c.Downgrade && !rt.Opts.AllowDowngrade {
				return r, nothing, fmt.Errorf("%s: reaching pin %s needs a downgrade from %s to %s; pass --allow-downgrade", item.Name, item.Version, p.Version, v)
			}
			r.Downgrade = true
		}
	}
	return r, nothing, nil
}

// fileName is the last path segment of a package URL when it ends with ext, the only name apt or dnf takes as a file.
func fileName(source, ext string) string {
	u, err := url.Parse(source)
	if err != nil || !strings.HasSuffix(u.Path, ext) {
		return ""
	}
	return path.Base(u.Path)
}

// download fetches a package file into a private temp dir and verifies its sha256.
func download(ctx context.Context, rt *modules.Runtime, item spec.PkgItem, ext string) (string, string, error) {
	name := cmp.Or(fileName(item.Source, ext), item.Name+ext)
	if rt.Opts.DryRun {
		return "", "./" + name, nil
	}
	if !strings.HasPrefix(item.Source, "https://") {
		return "", "", fmt.Errorf("%s: package sources must use https", item.Name)
	}
	dir, err := os.MkdirTemp("", "msw-pkg-")
	if err != nil {
		return "", "", err
	}
	// apt reads local packages as the unprivileged _apt user.
	if err := os.Chmod(dir, 0o755); err != nil {
		return dir, "", err
	}
	file := filepath.Join(dir, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, item.Source, nil)
	if err != nil {
		return dir, "", err
	}
	client := rt.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return dir, "", err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return dir, "", fmt.Errorf("download %s: %s", item.Source, resp.Status)
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return dir, "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close() //nolint:errcheck
		return dir, "", err
	}
	if err := f.Close(); err != nil {
		return dir, "", err
	}
	if item.Sha256 != "" {
		if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, item.Sha256) {
			return dir, "", fmt.Errorf("%s: sha256 mismatch: got %s, want %s", item.Source, got, item.Sha256)
		}
	}
	return dir, file, nil
}

// Upgrade upgrades the named packages, or every package, leaving pinned and held packages alone.
func (m *Mod) Upgrade(ctx context.Context, rt *modules.Runtime, names []string) error {
	b := m.Backend(rt)
	var pins []string
	full := rt.Config != nil && rt.Config.Packages.FullUpgrade
	if rt.Spec != nil {
		if sec := rt.Spec.Packages.System; sec != nil {
			for _, it := range sec.Install {
				if it.Version != "" {
					pins = append(pins, it.Name)
				}
			}
		}
		full = full || rt.Spec.Update != nil && rt.Spec.Update.FullUpgrade
	}
	inst, err := b.Installed(ctx)
	if err != nil {
		return err
	}
	found, err := lookup(ctx, b, inst, append(slices.Clone(pins), names...), exactNames(rt))
	if err != nil {
		return err
	}
	pinned := map[string]bool{}
	for _, n := range pins {
		if p := found[n]; p != nil {
			pinned[p.Name] = true
		}
	}
	if len(names) == 0 {
		// A held package stays put by itself; excluding it would release its hold afterwards on apt.
		var exclude []string
		for n := range pinned {
			if !inst[baseName(n)].Held {
				exclude = append(exclude, n)
			}
		}
		sort.Strings(exclude)
		return b.Upgrade(ctx, exclude, full)
	}
	var only []string
	for _, n := range names {
		if p := found[n]; p != nil && !p.Held && !pinned[p.Name] && !slices.Contains(only, p.Name) {
			only = append(only, p.Name)
		}
	}
	if len(only) == 0 {
		return nil
	}
	return b.UpgradePackages(ctx, only)
}

// Import returns a spec fragment listing the manually installed packages.
func (m *Mod) Import(ctx context.Context, rt *modules.Runtime) (*ytree.Node, error) {
	b := m.Backend(rt)
	if b == nil {
		return nil, nil
	}
	names, err := b.Manual(ctx)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	frag := ytree.NewMap()
	sys := ytree.NewMap()
	sys.Set("install", ytree.NewStrings(names...))
	pk := ytree.NewMap()
	pk.Set("system", sys)
	frag.Set("packages", pk)
	return frag, nil
}

// reposPending reports whether a repo the item may come from changes in this run,
// so its pin can only be resolved after the package cache is refreshed.
func reposPending(rt *modules.Runtime, item spec.PkgItem) bool {
	pending := func(a resource.Address) bool {
		c := rt.Pending(a)
		return c != nil && (c.Action == resource.Create || c.Action == resource.Recreate || c.Action == resource.Update)
	}
	mods := repoModules(rt.Facts.SystemPM)
	if item.Repo != "" {
		return pending(resource.Addr(mods[0], item.Repo))
	}
	r := rt.Spec.Repos
	var addrs []resource.Address
	for name := range r.Apt {
		addrs = append(addrs, resource.Addr("repos.apt", name))
	}
	for name := range r.Dnf {
		addrs = append(addrs, resource.Addr("repos.dnf", name))
	}
	for name := range r.Release {
		addrs = append(addrs, resource.Addr("repos.release", name))
	}
	for _, x := range r.Copr {
		addrs = append(addrs, resource.Addr("repos.copr", x))
	}
	for _, x := range r.Enable {
		addrs = append(addrs, resource.Addr("repos.enable", x))
	}
	for _, a := range addrs {
		if slices.Contains(mods, a.Module) && pending(a) {
			return true
		}
	}
	return false
}
