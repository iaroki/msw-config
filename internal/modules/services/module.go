// Package services manages systemd units: enabled and running, in system or user scope.
package services

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
)

const Module = "services"

const pkgModule = "packages.system"

// Data is the desired service.
type Data struct {
	Unit string
	Svc  spec.Service
}

type Mod struct {
	modules.Base
	inv *modules.Inventory
	// checked holds units observed by Precheck, used instead of the plan-time observation by the Apply that follows.
	checked map[resource.Address]unit
	// Settle is how long a started unit must survive before msw counts it as running.
	Settle time.Duration
}

func New() *Mod { return &Mod{Settle: time.Second} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankServices }

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "linux" {
		return false, "needs Linux, not " + rt.Facts.OS
	}
	if !rt.Facts.Systemd {
		return false, "needs systemd"
	}
	return true, ""
}

func addr(unit string) resource.Address { return resource.Addr(Module, unit) }

func pkgAddr(name string) resource.Address { return resource.Addr(pkgModule, name) }

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil {
		return ds, nil
	}
	units := make([]string, 0, len(rt.Spec.Services))
	for u := range rt.Spec.Services {
		units = append(units, u)
	}
	sort.Strings(units)
	for _, u := range units {
		svc := rt.Spec.Services[u]
		if svc.Scope != "" && svc.Scope != "system" && svc.Scope != "user" {
			return nil, fmt.Errorf("services.%s: scope must be \"system\" or \"user\"", u)
		}
		d := &resource.Desired{Addr: addr(u), Attrs: resource.Attrs{}, Data: &Data{Unit: u, Svc: svc}, Pos: svc.Pos}
		if svc.Enabled != nil {
			d.Attrs["enabled"] = *svc.Enabled
		}
		if svc.Running != nil {
			d.Attrs["running"] = *svc.Running
		}
		for _, r := range svc.Requires {
			a, err := resource.ParseAddress(r)
			if err != nil {
				return nil, fmt.Errorf("services.%s: %w", u, err)
			}
			d.Requires = append(d.Requires, a)
		}
		ds.Resources = append(ds.Resources, d)
	}
	return ds, nil
}

// provider is the package that ships a unit: the package: field, else a same-name package in spec or state.
func provider(inv *modules.Inventory, d *Data) (resource.Address, string) {
	if d.Svc.Package != "" {
		return pkgAddr(d.Svc.Package), "package"
	}
	p := pkgAddr(strings.TrimSuffix(d.Unit, ".service"))
	if inv != nil && inv.Has(p) {
		return p, "inferred: same name"
	}
	return resource.Address{}, ""
}

func (m *Mod) Edges(_ *modules.Runtime, inv *modules.Inventory) []graph.Edge {
	m.inv = inv
	var edges []graph.Edge
	for _, a := range inv.InModule(Module) {
		if d := inv.Desired[a]; d != nil {
			if p, reason := provider(inv, d.Data.(*Data)); !p.IsZero() {
				edges = append(edges, graph.Edge{From: a, To: p, Kind: graph.Hard, Reason: reason})
			}
			continue
		}
		if pkg := inv.State[a].String("package"); pkg != "" && inv.Has(pkgAddr(pkg)) {
			edges = append(edges, graph.Edge{From: a, To: pkgAddr(pkg), Kind: graph.Hard, Reason: "package (state)"})
		}
	}
	return edges
}

func (m *Mod) userScope(a resource.Address, st resource.Attrs) bool {
	if m.inv != nil {
		if d := m.inv.Desired[a]; d != nil {
			return d.Data.(*Data).Svc.Scope == "user"
		}
	}
	return st.String("scope") == "user"
}

// unit is an observed unit.
type unit struct {
	Found bool
	// Enabled is what "systemctl is-enabled" prints.
	Enabled string
	Active  string
}

// enabled reports whether the unit starts at boot; known is false for unit file states that
// "systemctl enable" cannot change (static, indirect, generated, transient, alias, bad).
func (u unit) enabled() (on, known bool) {
	if !u.Found {
		return false, true
	}
	switch u.Enabled {
	case "enabled":
		return true, true
	// enabled-runtime lasts until the next reboot, so it does not count as enabled.
	case "disabled", "enabled-runtime", "linked", "linked-runtime", "masked", "masked-runtime":
		return false, true
	}
	return false, false
}

func (u unit) running() bool {
	switch u.Active {
	case "active", "reloading", "activating", "refreshing":
		return true
	}
	return false
}

func (u unit) masked() bool { return strings.HasPrefix(u.Enabled, "masked") }

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	for _, a := range q.Addrs {
		var st resource.Attrs
		if m.inv != nil {
			st = m.inv.State[a]
		}
		u, err := m.observe(ctx, rt, a.ID, m.userScope(a, st))
		if err != nil {
			return nil, err
		}
		obs.Live[a] = liveOf(u)
	}
	return obs, nil
}

func liveOf(u unit) *resource.Live {
	if !u.Found {
		return &resource.Live{Data: u}
	}
	attrs := resource.Attrs{"running": u.running()}
	if on, known := u.enabled(); known {
		attrs["enabled"] = on
	} else {
		attrs["enabled"] = u.Enabled
	}
	return &resource.Live{Exists: true, Attrs: attrs, Data: u}
}

func unitOf(l *resource.Live) unit {
	if l != nil {
		if u, ok := l.Data.(unit); ok {
			return u
		}
	}
	return unit{}
}

func systemctl(user bool, args ...string) []string {
	argv := []string{"systemctl"}
	if user {
		argv = append(argv, "--user")
	}
	return append(argv, args...)
}

// query runs a read-only systemctl call; its exit code encodes the answer, so only stdout matters.
func query(ctx context.Context, rt *modules.Runtime, argv []string) (string, error) {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: argv})
	if err != nil {
		var ee *runner.ExitError
		if !errors.As(err, &ee) {
			return "", err
		}
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(out.Stdout)), "\n")
	return strings.TrimSpace(first), nil
}

// listed looks a unit file up; no match exits non-zero silently, while a message (no user bus) is an error.
func listed(ctx context.Context, rt *modules.Runtime, user bool, name string) (found bool, state string, err error) {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: systemctl(user, "list-unit-files", "--no-legend", "--no-pager", name)})
	if err != nil {
		var ee *runner.ExitError
		if !errors.As(err, &ee) || strings.TrimSpace(ee.Stderr) != "" {
			return false, "", err
		}
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(out.Stdout)), "\n")
	f := strings.Fields(first)
	if len(f) > 1 {
		state = f[1]
	}
	return len(f) > 0, state, nil
}

func (m *Mod) observe(ctx context.Context, rt *modules.Runtime, name string, user bool) (unit, error) {
	en, err := query(ctx, rt, systemctl(user, "is-enabled", name))
	if err != nil {
		return unit{}, err
	}
	if en == "" || en == "not-found" {
		found, state, err := listed(ctx, rt, user, name)
		if err != nil || !found {
			return unit{}, err
		}
		en = state
	}
	act, err := query(ctx, rt, systemctl(user, "is-active", name))
	if err != nil {
		return unit{}, err
	}
	return unit{Found: true, Enabled: en, Active: act}, nil
}

// ops are the systemctl actions that move a unit to a target state.
type ops struct{ enable, disable, start, stop bool }

func (o ops) none() bool { return !o.enable && !o.disable && !o.start && !o.stop }

func (o ops) label() string {
	var parts []string
	switch {
	case o.enable:
		parts = append(parts, "enable")
	case o.disable:
		parts = append(parts, "disable")
	}
	switch {
	case o.start:
		parts = append(parts, "start")
	case o.stop:
		parts = append(parts, "stop")
	}
	return strings.Join(parts, "+")
}

func opsFor(enabled, running *bool, u unit) ops {
	var o ops
	on, known := u.enabled()
	if enabled != nil && known {
		o.enable = *enabled && !on
		o.disable = !*enabled && on
	}
	if running != nil {
		o.start = *running && !u.running()
		o.stop = !*running && u.running()
	}
	return o
}

func boolAttr(a resource.Attrs, k string) *bool {
	if b, ok := a[k].(bool); ok {
		return &b
	}
	return nil
}

// reachable rejects a desired state that systemctl cannot give the unit.
func reachable(data *Data, u unit) error {
	svc := data.Svc
	if u.masked() && ((svc.Enabled != nil && *svc.Enabled) || (svc.Running != nil && *svc.Running)) {
		return fmt.Errorf("unit %s is masked; run \"systemctl unmask %s\" first", data.Unit, data.Unit)
	}
	if _, known := u.enabled(); svc.Enabled != nil && !known {
		return fmt.Errorf("unit %s is %s, so systemctl cannot enable or disable it; drop enabled: (running: still applies)", data.Unit, u.Enabled)
	}
	return nil
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	u := unitOf(it.Live)
	if it.Desired == nil {
		return m.planRemoval(it, u), nil
	}
	data := it.Desired.Data.(*Data)
	svc := data.Svc
	if err := reachable(data, u); err != nil {
		return nil, err
	}
	deferred := false
	if !u.Found {
		var err error
		if deferred, err = m.provided(rt, it.Desired, data); err != nil {
			return nil, err
		}
	}
	o := opsFor(svc.Enabled, svc.Running, u)
	var diff []resource.AttrDiff
	if o.enable || o.disable {
		diff = append(diff, resource.AttrDiff{Name: "enabled", Old: strconv.FormatBool(!*svc.Enabled), New: strconv.FormatBool(*svc.Enabled)})
	}
	if o.start || o.stop {
		diff = append(diff, resource.AttrDiff{Name: "running", Old: strconv.FormatBool(!*svc.Running), New: strconv.FormatBool(*svc.Running)})
	}
	c := modules.ThreeWay(it, o.none(), diff)
	switch c.Action {
	case resource.Create, resource.Recreate:
		c.Label = desiredLabel(svc)
		if deferred {
			c.Detail = "unit not present yet"
		}
	case resource.Update:
		c.Label = o.label()
		if !it.InState {
			c.Label = "adopt+" + c.Label
		}
		if it.InState && drifted(it.State, u) {
			c.Drift = true
		}
	case resource.Adopt:
		c.Detail = "already " + u.Enabled + ", " + choose(u.running(), "running", "stopped")
		c.NewState = m.record(it.Desired, it.State, u, &u)
	case resource.Noop:
		if it.InState {
			c.NewState = m.record(it.Desired, it.State, u, &u)
		}
	}
	if c.Label == "" {
		c.Label = string(c.Action)
	}
	if deferred {
		c.Deferred = append(c.Deferred, "unit "+data.Unit+" exists")
	}
	return c, nil
}

func desiredLabel(svc spec.Service) string {
	var parts []string
	if svc.Enabled != nil {
		parts = append(parts, choose(*svc.Enabled, "enable", "disable"))
	}
	if svc.Running != nil {
		parts = append(parts, choose(*svc.Running, "start", "stop"))
	}
	return strings.Join(parts, "+")
}

func choose(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

func drifted(st resource.Attrs, u unit) bool {
	if b := boolAttr(st, "running"); b != nil && *b != u.running() {
		return true
	}
	if on, known := u.enabled(); known {
		if b := boolAttr(st, "enabled"); b != nil && *b != on {
			return true
		}
	}
	return false
}

func (m *Mod) planRemoval(it *modules.PlanItem, u unit) *resource.Change {
	c := modules.ThreeWay(it, true, nil)
	switch c.Action {
	case resource.Forget:
		c.Detail = "removed from spec, unit gone"
	case resource.Delete:
		prev := it.State.Map("previous")
		o := opsFor(boolAttr(prev, "enabled"), boolAttr(prev, "running"), u)
		if o.none() {
			c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
			c.Detail = "removed from spec; already in its previous state"
			break
		}
		c.Label, c.Detail = o.label(), "restore previous state"
	}
	return c
}

// provided decides what a missing unit means: deferred while a provider is pending, an error otherwise.
func (m *Mod) provided(rt *modules.Runtime, d *resource.Desired, data *Data) (bool, error) {
	var providers []resource.Address
	if p, _ := provider(m.inv, data); !p.IsZero() {
		providers = append(providers, p)
	}
	providers = append(providers, d.Requires...)
	if len(providers) == 0 {
		return false, fmt.Errorf("unit %q does not exist and nothing in the spec provides it.\n    Set package: to the package that ships it.", data.Unit)
	}
	for _, p := range providers {
		if rt.WillProvide(m.inv, p) {
			return true, nil
		}
	}
	names := make([]string, len(providers))
	for i, p := range providers {
		names[i] = p.String()
	}
	return false, fmt.Errorf("unit %q does not exist, and %s does not provide it", data.Unit, strings.Join(names, ", "))
}

// pendingProvider reports whether a provider may still create something before this resource applies.
// record writes what msw manages and the state from before msw first touched the unit.
// A nil after (the change failed part-way) leaves enabled and running out: they are unknown.
func (m *Mod) record(d *resource.Desired, st resource.Attrs, before unit, after *unit) resource.Attrs {
	data := d.Data.(*Data)
	out := resource.Attrs{}
	if after != nil {
		on, known := after.enabled()
		switch {
		case data.Svc.Enabled != nil:
			out["enabled"] = *data.Svc.Enabled
		case known:
			out["enabled"] = on
		}
		if data.Svc.Running != nil {
			out["running"] = *data.Svc.Running
		} else {
			out["running"] = after.running()
		}
	}
	if prev := st.Map("previous"); prev != nil {
		out["previous"] = map[string]any(prev.Clone())
	} else {
		prev := map[string]any{"running": before.running()}
		if on, known := before.enabled(); known {
			prev["enabled"] = on
		}
		out["previous"] = prev
	}
	if data.Svc.Scope == "user" {
		out["scope"] = "user"
	}
	if p, _ := provider(m.inv, data); !p.IsZero() {
		out["package"] = p.ID
	}
	return out
}

func (m *Mod) Precheck(ctx context.Context, rt *modules.Runtime, c *resource.Change) error {
	if c.Desired == nil {
		return nil
	}
	u, err := m.observe(ctx, rt, c.Addr.ID, m.userScope(c.Addr, c.State))
	if err != nil {
		return err
	}
	if !u.Found {
		return fmt.Errorf("unit %q still does not exist after its dependencies applied", c.Addr.ID)
	}
	if err := reachable(c.Desired.Data.(*Data), u); err != nil {
		return err
	}
	if m.checked == nil {
		m.checked = map[resource.Address]unit{}
	}
	m.checked[c.Addr] = u
	return nil
}

// job is one unit's work in an Apply batch.
type job struct {
	c      *resource.Change
	user   bool
	before unit
	ops    ops
}

// verbs are the batched systemctl calls in the order they run.
var verbs = []struct {
	args []string
	pick func(ops) bool
}{
	{[]string{"enable", "--now"}, func(o ops) bool { return o.enable && o.start }},
	{[]string{"disable", "--now"}, func(o ops) bool { return o.disable && o.stop }},
	{[]string{"enable"}, func(o ops) bool { return o.enable && !o.start }},
	{[]string{"disable"}, func(o ops) bool { return o.disable && !o.stop }},
	{[]string{"start"}, func(o ops) bool { return o.start && !o.enable }},
	{[]string{"stop"}, func(o ops) bool { return o.stop && !o.disable }},
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	results := map[resource.Address]resource.Result{}
	var jobs []*job
	for _, c := range cs {
		before := unitOf(c.Live)
		if u, ok := m.checked[c.Addr]; ok {
			before = u
			delete(m.checked, c.Addr)
		}
		switch c.Action {
		case resource.Forget:
			results[c.Addr] = modules.Forgotten(c)
			continue
		case resource.Adopt:
			results[c.Addr] = modules.OK(c, c.NewState)
			continue
		}
		j := &job{c: c, user: m.userScope(c.Addr, c.State), before: before}
		if c.Desired != nil && !j.before.Found {
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: fmt.Errorf("unit %q does not exist", c.Addr.ID)}
			continue
		}
		if c.Desired != nil {
			svc := c.Desired.Data.(*Data).Svc
			j.ops = opsFor(svc.Enabled, svc.Running, j.before)
		} else {
			prev := c.State.Map("previous")
			j.ops = opsFor(boolAttr(prev, "enabled"), boolAttr(prev, "running"), j.before)
		}
		jobs = append(jobs, j)
	}
	for _, user := range []bool{false, true} {
		for _, v := range verbs {
			var batch []*job
			var names []string
			for _, j := range jobs {
				if j.user == user && v.pick(j.ops) {
					if _, failed := results[j.c.Addr]; failed {
						continue
					}
					batch = append(batch, j)
					names = append(names, j.c.Addr.ID)
				}
			}
			if len(batch) == 0 {
				continue
			}
			run := func(names ...string) error {
				_, err := rt.Cmd(ctx, runner.Cmd{Argv: append(systemctl(user, v.args...), names...), Sudo: !user, Mutates: true})
				return err
			}
			err := run(names...)
			if err == nil {
				continue
			}
			// One failing unit fails the whole call; the verbs are idempotent, so rerunning each unit finds which.
			for _, j := range batch {
				if len(batch) > 1 {
					err = run(j.c.Addr.ID)
				}
				if err != nil {
					results[j.c.Addr] = resource.Result{Addr: j.c.Addr, Err: err}
				}
			}
		}
	}
	m.verifyStarted(ctx, rt, jobs, results)
	for _, j := range jobs {
		r, failed := results[j.c.Addr]
		switch {
		case failed && j.c.Desired != nil:
			// systemctl may have done part of the work (enabled, then failed to start), so keep previous for a later restore.
			r.State = m.record(j.c.Desired, j.c.State, j.before, nil)
			results[j.c.Addr] = r
		case failed:
		case j.c.Desired == nil:
			results[j.c.Addr] = modules.Forgotten(j.c)
		default:
			a := after(j.before, j.ops)
			results[j.c.Addr] = modules.OK(j.c, m.record(j.c.Desired, j.c.State, j.before, &a))
		}
	}
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		out = append(out, results[c.Addr])
	}
	return out
}

// verifyStarted fails units that exited, or that systemd is restarting after a crash, once Settle has passed.
func (m *Mod) verifyStarted(ctx context.Context, rt *modules.Runtime, jobs []*job, results map[resource.Address]resource.Result) {
	if rt.Opts.DryRun {
		return
	}
	var started []*job
	for _, j := range jobs {
		if _, failed := results[j.c.Addr]; !failed && j.ops.start {
			started = append(started, j)
		}
	}
	if len(started) == 0 {
		return
	}
	if m.Settle > 0 {
		select {
		case <-time.After(m.Settle):
		case <-ctx.Done():
		}
	}
	for _, j := range started {
		st := stopped(ctx, rt, j.user, j.c.Addr.ID)
		if st == "" {
			continue
		}
		scope := ""
		if j.user {
			scope = "--user "
		}
		results[j.c.Addr] = resource.Result{Addr: j.c.Addr, Err: fmt.Errorf("%s did not stay running: %s; see journalctl %s-u %s", j.c.Addr.ID, st, scope, j.c.Addr.ID)}
	}
}

// stopped returns the active state of a unit that is not running or is waiting to restart after a crash, else "".
func stopped(ctx context.Context, rt *modules.Runtime, user bool, name string) string {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: systemctl(user, "show", "-p", "ActiveState", "-p", "SubState", name)})
	if err != nil {
		return ""
	}
	props := map[string]string{}
	for line := range strings.SplitSeq(string(out.Stdout), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	active, sub := props["ActiveState"], props["SubState"]
	switch {
	case active == "":
		return ""
	case strings.HasPrefix(sub, "auto-restart"):
		return active + " (" + sub + ")"
	case (unit{Active: active}).running():
		return ""
	}
	return active
}

// after is the unit state once ops ran.
func after(u unit, o ops) unit {
	switch {
	case o.enable:
		u.Enabled = "enabled"
	case o.disable:
		u.Enabled = "disabled"
	}
	switch {
	case o.start:
		u.Active = "active"
	case o.stop:
		u.Active = "inactive"
	}
	return u
}
