// Package flatpak manages Flatpak applications and remotes in the system or user installation.
package flatpak

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"slices"
	"sort"
	"strings"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
)

const (
	Module       = "packages.flatpak"
	RemoteModule = "packages.flatpak.remote"
	Flathub      = "flathub"
	FlathubURL   = "https://dl.flathub.org/repo/flathub.flatpakrepo"
	ScopeSystem  = "system"
	ScopeUser    = "user"
)

// AppData is the desired application.
type AppData struct {
	Item   spec.PkgItem
	Remote string
	Scope  string
}

// RemoteData is the desired remote.
type RemoteData struct {
	Name  string
	URL   string
	Scope string
}

type Mod struct {
	modules.Base
	apps    []App
	remotes []Remote
	want    map[string]*AppData
	wantRem map[string]*RemoteData
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module, RemoteModule} }
func (m *Mod) Rank() int      { return modules.RankPackagesFlatpak }

func addr(id string) resource.Address         { return resource.Addr(Module, id) }
func remoteAddr(name string) resource.Address { return resource.Addr(RemoteModule, name) }

func section(rt *modules.Runtime) *spec.FlatpakSection {
	if rt.Spec == nil {
		return nil
	}
	return rt.Spec.Packages.Flatpak
}

func (m *Mod) installed(rt *modules.Runtime) bool {
	if rt.Binary != nil {
		_, err := rt.Binary("flatpak")
		return err == nil
	}
	_, err := exec.LookPath("flatpak")
	return err == nil
}

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "linux" {
		return false, "flatpak is Linux only"
	}
	if m.installed(rt) {
		return true, ""
	}
	if sec := section(rt); sec != nil && sec.Init {
		return true, ""
	}
	return false, "flatpak is not installed (set packages.flatpak.init: true to install it)"
}

func scopeFlag(scope string) string { return "--" + scope }

// run calls flatpak; changes to the system installation go through sudo.
func (m *Mod) run(ctx context.Context, rt *modules.Runtime, scope string, mutates bool, args ...string) ([]byte, error) {
	out, err := rt.Run.Run(ctx, runner.Cmd{Argv: append([]string{"flatpak"}, args...), Sudo: mutates && scope == ScopeSystem, Mutates: mutates})
	return out.Stdout, err
}

func checkScope(where, s string) error {
	if s != ScopeSystem && s != ScopeUser {
		return fmt.Errorf("%s: scope must be %q or %q, got %q", where, ScopeSystem, ScopeUser, s)
	}
	return nil
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	m.want, m.wantRem = map[string]*AppData{}, map[string]*RemoteData{}
	sec := section(rt)
	if sec == nil {
		return ds, nil
	}
	def := sec.Scope
	if def == "" {
		def = ScopeSystem
	}
	if err := checkScope("packages.flatpak", def); err != nil {
		return nil, err
	}
	implicit := map[string]bool{}
	for name, r := range sec.Remotes {
		if r.URL == "" {
			return nil, fmt.Errorf("packages.flatpak.remotes.%s: url is required", name)
		}
		scope := r.Scope
		if scope == "" {
			scope = def
		}
		if err := checkScope("packages.flatpak.remotes."+name, scope); err != nil {
			return nil, err
		}
		m.wantRem[name] = &RemoteData{Name: name, URL: r.URL, Scope: scope}
	}
	usesFlathub := false
	for _, it := range sec.Install {
		if it.Remote == "" || it.Remote == Flathub {
			usesFlathub = true
		}
	}
	if _, ok := m.wantRem[Flathub]; !ok && (sec.Init || usesFlathub) {
		m.wantRem[Flathub] = &RemoteData{Name: Flathub, URL: FlathubURL, Scope: def}
		implicit[Flathub] = true
	}
	names := make([]string, 0, len(m.wantRem))
	for n := range m.wantRem {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := m.wantRem[n]
		a := remoteAddr(n)
		ds.Resources = append(ds.Resources, &resource.Desired{Addr: a, Data: r, Implicit: implicit[n], Attrs: resource.Attrs{"url": r.URL, "scope": r.Scope}})
		if sec.Init {
			ds.Injections = append(ds.Injections, modules.Injection{Addr: resource.Addr("packages.system", "flatpak"), From: a, Reason: "flatpak init"})
		}
	}
	for _, it := range sec.Install {
		remote := it.Remote
		if remote == "" {
			remote = Flathub
		}
		scope := def
		if r, ok := m.wantRem[remote]; ok {
			scope = r.Scope
		}
		data := &AppData{Item: it, Remote: remote, Scope: scope}
		m.want[it.Name] = data
		d := &resource.Desired{Addr: addr(it.Name), Data: data, Pos: it.Pos, Attrs: resource.Attrs{"remote": remote, "scope": scope}}
		if it.Branch != "" {
			d.Attrs["branch"] = it.Branch
		}
		if it.Commit != "" {
			d.Attrs["commit"] = it.Commit
		}
		if it.Hold {
			d.Attrs["held"] = true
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

func (m *Mod) Edges(_ *modules.Runtime, inv *modules.Inventory) []graph.Edge {
	var edges []graph.Edge
	for _, a := range inv.InModule(Module) {
		if d := inv.Desired[a]; d != nil {
			edges = append(edges, graph.Edge{From: a, To: remoteAddr(d.Data.(*AppData).Remote), Kind: graph.Hard, Reason: "rule: remote"})
			continue
		}
		if r := remoteAddr(inv.State[a].String("remote")); r.ID != "" && inv.Has(r) {
			edges = append(edges, graph.Edge{From: a, To: r, Kind: graph.Hard, Reason: "rule: remote (state)"})
		}
	}
	return edges
}

func (m *Mod) observe(ctx context.Context, rt *modules.Runtime) error {
	out, err := m.run(ctx, rt, "", false, "list", "--app", "--columns=application,installation,origin,branch,active")
	if err != nil {
		return err
	}
	apps := ParseList(out)
	out, err = m.run(ctx, rt, "", false, "remotes", "--show-disabled", "--columns=name,options")
	if err != nil {
		return err
	}
	m.remotes = ParseRemotes(out)
	masks := map[string][]string{}
	for _, a := range apps {
		if a.Installation != ScopeSystem && a.Installation != ScopeUser {
			continue
		}
		if _, done := masks[a.Installation]; done {
			continue
		}
		out, err := m.run(ctx, rt, a.Installation, false, "mask", scopeFlag(a.Installation))
		if err != nil {
			return err
		}
		masks[a.Installation] = ParseMasks(out)
	}
	for i := range apps {
		apps[i].Masked = masked(apps[i], masks[apps[i].Installation])
	}
	m.apps = apps
	return nil
}

func masked(a App, patterns []string) bool {
	for _, p := range patterns {
		if p == a.ID || strings.HasPrefix(p, a.ID+"//") || strings.HasPrefix(p, "app/"+a.ID+"/") {
			return true
		}
		if ok, _ := path.Match(p, a.ID); ok {
			return true
		}
	}
	return false
}

func (m *Mod) findApp(id, scope, branch string) (App, bool) {
	for _, a := range m.apps {
		if a.ID == id && (scope == "" || a.Installation == scope) && (branch == "" || a.Branch == branch) {
			return a, true
		}
	}
	return App{}, false
}

func (m *Mod) findRemote(name, scope string) (Remote, bool) {
	for _, r := range m.remotes {
		if r.Name == name && (scope == "" || r.Scope == scope) {
			return r, true
		}
	}
	return Remote{}, false
}

func appLive(a App, ok bool) *resource.Live {
	if !ok {
		return &resource.Live{}
	}
	return &resource.Live{Exists: true, Data: a, Attrs: resource.Attrs{"remote": a.Origin, "scope": a.Installation, "branch": a.Branch, "commit": a.Commit, "held": a.Masked}}
}

// wantScope is the scope and branch an address is expected in: from the spec, then state.
func (m *Mod) wantScope(rt *modules.Runtime, a resource.Address) (scope, branch string) {
	if a.Module == RemoteModule {
		if r := m.wantRem[a.ID]; r != nil {
			return r.Scope, ""
		}
	} else if d := m.want[a.ID]; d != nil {
		return d.Scope, d.Item.Branch
	}
	if rt.State != nil {
		if st, ok := rt.State.Get(a); ok {
			return st.String("scope"), st.String("branch")
		}
	}
	return "", ""
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	m.apps, m.remotes = nil, nil
	if m.installed(rt) {
		if err := m.observe(ctx, rt); err != nil {
			return nil, err
		}
	}
	for _, a := range q.Addrs {
		scope, branch := m.wantScope(rt, a)
		if a.Module == RemoteModule {
			r, ok := m.findRemote(a.ID, scope)
			l := &resource.Live{Exists: ok}
			if ok {
				l.Attrs, l.Data = resource.Attrs{"scope": r.Scope}, r
			}
			obs.Live[a] = l
			continue
		}
		obs.Live[a] = appLive(m.findApp(a.ID, scope, branch))
	}
	if len(q.Patterns) > 0 || q.Enumerate {
		seen := map[string]bool{}
		for _, app := range m.apps {
			if seen[app.ID] {
				continue
			}
			seen[app.ID] = true
			a := addr(app.ID)
			obs.Present = append(obs.Present, a)
			if _, ok := obs.Live[a]; !ok {
				obs.Live[a] = appLive(app, true)
			}
		}
		resource.SortAddresses(obs.Present)
	}
	return obs, nil
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	if it.Addr.Module == RemoteModule {
		return planRemote(it), nil
	}
	return planApp(rt, it), nil
}

func planRemote(it *modules.PlanItem) *resource.Change {
	r, _ := it.Live.Data.(Remote)
	var diff []resource.AttrDiff
	if r.Disabled {
		diff = append(diff, resource.AttrDiff{Name: "enabled", Old: "false", New: "true"})
	}
	c := modules.ThreeWay(it, !r.Disabled, diff)
	switch c.Action {
	case resource.Update:
		c.Label, c.Detail = "enable", "the remote is disabled"
	case resource.Create, resource.Recreate:
		r := it.Desired.Data.(*RemoteData)
		c.Label, c.Detail = "add", r.URL+" ("+r.Scope+")"
		if c.Action == resource.Recreate {
			c.Detail = c.Reason
		}
	case resource.Adopt:
		c.Detail = "already configured"
		c.NewState = remoteRecord(it.Desired, "adopted")
	case resource.Delete:
		c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
		c.Detail = "removed from spec; the remote is kept"
	case resource.Forget:
		c.Detail = "removed from spec, not configured"
	}
	return c
}

func remoteRecord(d *resource.Desired, origin string) resource.Attrs {
	if origin == "" {
		origin = "created"
	}
	if d.Implicit {
		origin = "implicit"
	}
	r := d.Data.(*RemoteData)
	return resource.Attrs{"origin": origin, "url": r.URL, "scope": r.Scope}
}

func planApp(rt *modules.Runtime, it *modules.PlanItem) *resource.Change {
	var app App
	if it.Live.Exists {
		app, _ = it.Live.Data.(App)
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
		return c
	}
	data := it.Desired.Data.(*AppData)
	item := data.Item
	equal := true
	var diff []resource.AttrDiff
	var verbs []string
	if it.Live.Exists {
		if item.Commit != "" && !sameCommit(app.Commit, item.Commit) {
			equal = false
			verbs = append(verbs, "deploy")
			diff = append(diff, resource.AttrDiff{Name: "commit", Old: app.Commit, New: item.Commit})
		}
		if item.Hold != app.Masked && (item.Hold || it.State.Bool("held")) {
			equal = false
			verb := "mask"
			if !item.Hold {
				verb = "unmask"
			}
			verbs = append(verbs, verb)
			diff = append(diff, resource.AttrDiff{Name: "held", Old: fmt.Sprint(app.Masked), New: fmt.Sprint(item.Hold)})
		}
	}
	c := modules.ThreeWay(it, equal, diff)
	switch c.Action {
	case resource.Create:
		c.Label, c.Detail = "install", installDetail(data)
	case resource.Recreate:
		c.Label, c.Detail = "reinstall", c.Reason
	case resource.Adopt:
		c.Detail = "already installed"
		c.NewState = appRecord(it.Desired, app, "adopted")
	case resource.Update:
		c.Label = strings.Join(verbs, "+")
		if !it.InState {
			c.Label = "adopt+" + c.Label
		}
		if slices.Contains(verbs, "deploy") {
			c.Detail = "commit " + item.Commit
		}
	case resource.Noop:
		if it.InState {
			c.NewState = appRecord(it.Desired, app, it.State.String("origin"))
		}
	}
	return c
}

func installDetail(d *AppData) string {
	parts := []string{d.Remote + ", " + d.Scope}
	if d.Item.Branch != "" {
		parts = append(parts, "branch "+d.Item.Branch)
	}
	if d.Item.Commit != "" {
		parts = append(parts, "commit "+d.Item.Commit)
	}
	if d.Item.Hold {
		parts = append(parts, "mask")
	}
	return strings.Join(parts, ", ")
}

func appRecord(d *resource.Desired, a App, origin string) resource.Attrs {
	if origin == "" {
		origin = "created"
	}
	data := d.Data.(*AppData)
	st := resource.Attrs{"origin": origin, "remote": data.Remote, "scope": data.Scope, "branch": a.Branch, "commit": a.Commit}
	if d.Implicit {
		st["origin"] = "implicit"
	}
	if data.Item.Hold {
		st["held"] = true
	}
	return st
}

func (m *Mod) Preflight(_ context.Context, rt *modules.Runtime, cs []*resource.Change) error {
	if rt.Config == nil || !rt.Config.Packages.Autoremove {
		return nil
	}
	for _, c := range cs {
		if c.Addr.Module == Module && c.Action.IsRemoval() {
			c.Notes = append(c.Notes, "then flatpak uninstall --unused")
			return nil
		}
	}
	return nil
}

type batchKey struct{ scope, remote string }

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	results := map[resource.Address]resource.Result{}
	setErr := func(c *resource.Change, err error) {
		if results[c.Addr].Err == nil {
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
		}
	}
	var installs, updates, adopts, removals []*resource.Change
	for _, c := range cs {
		switch {
		case c.Action == resource.Forget:
			results[c.Addr] = modules.Forgotten(c)
		case c.Addr.Module == RemoteModule:
			if c.Action == resource.Create || c.Action == resource.Recreate {
				r := c.Desired.Data.(*RemoteData)
				if _, err := m.run(ctx, rt, r.Scope, true, "remote-add", "--if-not-exists", scopeFlag(r.Scope), r.Name, r.URL); err != nil {
					setErr(c, err)
					continue
				}
				results[c.Addr] = modules.OK(c, remoteRecord(c.Desired, c.State.String("origin")))
				continue
			}
			if c.Action == resource.Update {
				r := c.Desired.Data.(*RemoteData)
				if _, err := m.run(ctx, rt, r.Scope, true, "remote-modify", "--enable", scopeFlag(r.Scope), r.Name); err != nil {
					setErr(c, err)
					continue
				}
				results[c.Addr] = modules.OK(c, remoteRecord(c.Desired, cmp.Or(c.State.String("origin"), "adopted")))
				continue
			}
			results[c.Addr] = modules.OK(c, c.NewState)
		case c.Action == resource.Create || c.Action == resource.Recreate:
			installs = append(installs, c)
		case c.Action == resource.Update:
			updates = append(updates, c)
		case c.Action == resource.Adopt:
			adopts = append(adopts, c)
		case c.Action.IsRemoval():
			removals = append(removals, c)
		}
	}
	if len(removals) > 0 {
		m.remove(ctx, rt, removals, results)
	}
	batches := map[batchKey][]*resource.Change{}
	for _, c := range installs {
		d := c.Desired.Data.(*AppData)
		k := batchKey{d.Scope, d.Remote}
		batches[k] = append(batches[k], c)
	}
	keys := make([]batchKey, 0, len(batches))
	for k := range batches {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].scope != keys[j].scope {
			return keys[i].scope < keys[j].scope
		}
		return keys[i].remote < keys[j].remote
	})
	for _, k := range keys {
		install := func(cs []*resource.Change) error {
			args := []string{"install", "-y", "--noninteractive", scopeFlag(k.scope), k.remote}
			for _, c := range cs {
				args = append(args, ref(c.Desired.Data.(*AppData).Item))
			}
			_, err := m.run(ctx, rt, k.scope, true, args...)
			return err
		}
		list := batches[k]
		err := install(list)
		if err == nil {
			continue
		}
		if len(list) == 1 {
			setErr(list[0], err)
			continue
		}
		// flatpak refuses the whole batch over one ref it cannot find, so each app is retried alone.
		for _, c := range list {
			if err := install([]*resource.Change{c}); err != nil {
				setErr(c, err)
			}
		}
	}
	mask, unmask := map[string][]string{}, map[string][]string{}
	for _, c := range append(append([]*resource.Change(nil), installs...), updates...) {
		if results[c.Addr].Err != nil {
			continue
		}
		d := c.Desired.Data.(*AppData)
		var live App
		if c.Live != nil && c.Live.Exists {
			live, _ = c.Live.Data.(App)
		}
		if d.Item.Commit != "" && !sameCommit(live.Commit, d.Item.Commit) {
			if _, err := m.run(ctx, rt, d.Scope, true, "update", "-y", "--noninteractive", scopeFlag(d.Scope), "--commit="+d.Item.Commit, d.Item.Name); err != nil {
				setErr(c, err)
				continue
			}
		}
		switch {
		case d.Item.Hold && !live.Masked:
			mask[d.Scope] = append(mask[d.Scope], d.Item.Name)
		case !d.Item.Hold && live.Masked && c.State.Bool("held"):
			unmask[d.Scope] = append(unmask[d.Scope], d.Item.Name)
		}
	}
	for _, scope := range []string{ScopeSystem, ScopeUser} {
		for _, op := range []struct {
			args []string
			ids  []string
		}{{[]string{"mask", scopeFlag(scope)}, mask[scope]}, {[]string{"mask", "--remove", scopeFlag(scope)}, unmask[scope]}} {
			if len(op.ids) == 0 {
				continue
			}
			if _, err := m.run(ctx, rt, scope, true, append(op.args, op.ids...)...); err != nil {
				for _, id := range op.ids {
					setErr(&resource.Change{Addr: addr(id)}, err)
				}
			}
		}
	}
	changed := append(append([]*resource.Change(nil), installs...), updates...)
	if len(changed) > 0 && !rt.Opts.DryRun {
		if err := m.observe(ctx, rt); err != nil {
			for _, c := range changed {
				setErr(c, err)
			}
		}
	}
	for _, c := range append(changed, adopts...) {
		if _, done := results[c.Addr]; done {
			continue
		}
		if c.Action == resource.Adopt {
			results[c.Addr] = modules.OK(c, c.NewState)
			continue
		}
		d := c.Desired.Data.(*AppData)
		origin := c.State.String("origin")
		if origin == "" && c.Action == resource.Update {
			origin = "adopted"
		}
		app := App{Branch: d.Item.Branch, Commit: d.Item.Commit}
		if !rt.Opts.DryRun {
			var ok bool
			if app, ok = m.findApp(d.Item.Name, d.Scope, d.Item.Branch); !ok {
				setErr(c, fmt.Errorf("%s is not installed after flatpak install", d.Item.Name))
				continue
			}
		}
		results[c.Addr] = modules.OK(c, appRecord(c.Desired, app, origin))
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

func ref(it spec.PkgItem) string {
	if it.Branch != "" {
		return it.Name + "//" + it.Branch
	}
	return it.Name
}

// remove lifts only masks msw set itself.
func (m *Mod) remove(ctx context.Context, rt *modules.Runtime, cs []*resource.Change, results map[resource.Address]resource.Result) {
	byScope := map[string][]*resource.Change{}
	unmask := map[string][]string{}
	for _, c := range cs {
		scope := ""
		if c.Action == resource.Delete {
			scope = c.State.String("scope")
		}
		found := false
		for _, a := range m.apps {
			if a.ID != c.Addr.ID || (scope != "" && a.Installation != scope) {
				continue
			}
			found = true
			byScope[a.Installation] = append(byScope[a.Installation], c)
			if c.State.Bool("held") && a.Masked {
				unmask[a.Installation] = append(unmask[a.Installation], c.Addr.ID)
			}
		}
		if !found && c.Live != nil && c.Live.Exists {
			if a, ok := c.Live.Data.(App); ok {
				byScope[a.Installation] = append(byScope[a.Installation], c)
			}
		}
	}
	var used []string
	for _, scope := range []string{ScopeSystem, ScopeUser} {
		list := byScope[scope]
		if len(list) == 0 {
			continue
		}
		if ids := unmask[scope]; len(ids) > 0 {
			if _, err := m.run(ctx, rt, scope, true, append([]string{"mask", "--remove", scopeFlag(scope)}, ids...)...); err != nil {
				for _, c := range list {
					results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				}
				continue
			}
		}
		args := []string{"uninstall", "-y", "--noninteractive", scopeFlag(scope)}
		seen := map[string]bool{}
		for _, c := range list {
			if !seen[c.Addr.ID] {
				seen[c.Addr.ID] = true
				args = append(args, c.Addr.ID)
			}
		}
		if _, err := m.run(ctx, rt, scope, true, args...); err != nil {
			for _, c := range list {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
			}
			continue
		}
		used = append(used, scope)
	}
	for _, c := range cs {
		if _, failed := results[c.Addr]; failed {
			continue
		}
		results[c.Addr] = resource.Result{Addr: c.Addr}
	}
	if rt.Config == nil || !rt.Config.Packages.Autoremove {
		return
	}
	for _, scope := range used {
		if _, err := m.run(ctx, rt, scope, true, "uninstall", "-y", "--noninteractive", scopeFlag(scope), "--unused"); err != nil {
			for _, c := range byScope[scope] {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: fmt.Errorf("flatpak uninstall --unused: %w", err)}
			}
		}
	}
}

// Scopes lists the installations the spec and state use; the system installation by default.
func (m *Mod) Scopes(rt *modules.Runtime) []string {
	use := map[string]bool{}
	if sec := section(rt); sec != nil {
		def := sec.Scope
		if def == "" {
			def = ScopeSystem
		}
		use[def] = true
		for _, r := range sec.Remotes {
			if r.Scope != "" {
				use[r.Scope] = true
			}
		}
	}
	if rt.State != nil {
		for _, a := range rt.State.Addresses() {
			if a.Module == Module {
				if st, _ := rt.State.Get(a); st.String("scope") != "" {
					use[st.String("scope")] = true
				}
			}
		}
	}
	if len(use) == 0 {
		use[ScopeSystem] = true
	}
	var out []string
	for _, s := range []string{ScopeSystem, ScopeUser} {
		if use[s] {
			out = append(out, s)
		}
	}
	return out
}

// Upgrade updates the named apps, or every used installation; masked refs stay.
func (m *Mod) Upgrade(ctx context.Context, rt *modules.Runtime, names []string) error {
	if !m.installed(rt) {
		return errors.New("flatpak is not installed")
	}
	update := func(scope string, refs ...string) error {
		_, err := m.run(ctx, rt, scope, true, append([]string{"update", "-y", "--noninteractive", scopeFlag(scope)}, refs...)...)
		return err
	}
	if len(names) == 0 {
		for _, scope := range m.Scopes(rt) {
			if err := update(scope); err != nil {
				return err
			}
		}
		return nil
	}
	if err := m.observe(ctx, rt); err != nil {
		return err
	}
	refs := map[string][]string{}
	for _, n := range names {
		scope, branch := m.wantScope(rt, addr(n))
		for _, a := range m.apps {
			if a.ID == n && !a.Masked && (scope == "" || a.Installation == scope) && (branch == "" || a.Branch == branch) {
				refs[a.Installation] = append(refs[a.Installation], a.ID+"//"+a.Branch)
			}
		}
	}
	for _, scope := range []string{ScopeSystem, ScopeUser} {
		if len(refs[scope]) > 0 {
			if err := update(scope, refs[scope]...); err != nil {
				return err
			}
		}
	}
	return nil
}
