// Package engine plans and applies a spec: desired resources, dependency graph,
// selection, observation, three-way planning, safety checks and execution waves.
package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/state"
)

type Skip struct {
	Selector string
	Origin   string
}

type Options struct {
	Targets resource.Selectors
	Skips   resource.Selectors
	// SkipOrigins pairs each skip with where it came from, for the plan header.
	SkipOrigins []Skip
	NoDeps      bool
}

type Engine struct {
	RT      *modules.Runtime
	Modules []modules.Module
	State   *state.State
	Opts    Options
	// Task, when set, hears what plan and apply are doing, for a progress line.
	Task func(task string)

	owner map[string]modules.Module
}

type SkippedModule struct {
	Module string
	Reason string
	Count  int
}

type Plan struct {
	// Changes holds every planned address, no-ops included, in display order.
	Changes []*resource.Change
	ByAddr  map[resource.Address]*resource.Change
	Graph   *graph.Graph
	Waves   [][]resource.Address
	// SkippedModules are unsupported on this machine.
	SkippedModules []SkippedModule
	Skips          []Skip
	Warnings       []string
	Header         []string
	// Live holds observations, including skipped or external dependencies.
	Live    map[resource.Address]*resource.Live
	Desired map[resource.Address]*resource.Desired
}

// Pending returns the changes that do something, in display order.
func (p *Plan) Pending() []*resource.Change {
	var out []*resource.Change
	for _, c := range p.Changes {
		if c.Action != resource.Noop {
			out = append(out, c)
		}
	}
	return out
}

// Blocked returns changes stopped by a safety rail.
func (p *Plan) Blocked() []*resource.Change {
	var out []*resource.Change
	for _, c := range p.Changes {
		if c.Blocked != "" {
			out = append(out, c)
		}
	}
	return out
}

func (p *Plan) HasChanges() bool { return len(p.Pending()) > 0 }

// PlanError collects validation failures found while planning.
type PlanError struct{ Msgs []string }

func (e *PlanError) Error() string {
	return "plan failed:\n  " + strings.Join(e.Msgs, "\n  ")
}

func (e *PlanError) add(format string, args ...any) {
	e.Msgs = append(e.Msgs, fmt.Sprintf(format, args...))
}

// ErrBlocked marks a run stopped by a safety rail (exit code 3).
var ErrBlocked = errors.New("blocked by a safety rail")

// Graph builds desired resources and the dependency graph without observing the system.
func (e *Engine) Graph(ctx context.Context) (*Plan, error) { return e.plan(ctx, true) }

// Plan computes the change set.
func (e *Engine) Plan(ctx context.Context) (*Plan, error) { return e.plan(ctx, false) }

func (e *Engine) moduleFor(addrModule string) modules.Module { return e.owner[addrModule] }

func (e *Engine) task(t string) {
	if e.Task != nil {
		e.Task(t)
	}
}

func (e *Engine) rank(a resource.Address) int {
	if m := e.moduleFor(a.Module); m != nil {
		return m.Rank()
	}
	return 1000
}

func (e *Engine) sortedModules() []modules.Module {
	ms := append([]modules.Module(nil), e.Modules...)
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].Rank() < ms[j].Rank() })
	return ms
}

func (e *Engine) plan(ctx context.Context, graphOnly bool) (*Plan, error) {
	rt := e.RT
	if rt.State == nil {
		rt.State = e.State
	}
	e.owner = map[string]modules.Module{}
	for _, m := range e.Modules {
		for _, o := range m.Owns() {
			e.owner[o] = m
		}
	}
	p := &Plan{
		ByAddr:  map[resource.Address]*resource.Change{},
		Skips:   e.Opts.SkipOrigins,
		Live:    map[resource.Address]*resource.Live{},
		Desired: map[resource.Address]*resource.Desired{},
	}
	var perr PlanError

	supported := map[string]bool{}
	desired := p.Desired
	absents := map[string][]resource.Absent{}
	exclusive := map[string]bool{}
	var injections []modules.Injection
	mods := e.sortedModules()
	for _, m := range mods {
		ok, reason := m.Supported(rt)
		if !ok {
			n := 0
			if ds, _ := m.Desired(rt); ds != nil {
				n = len(ds.Resources)
			}
			if n > 0 || e.stateCount(m) > 0 {
				p.SkippedModules = append(p.SkippedModules, SkippedModule{Module: m.Name(), Reason: reason, Count: n})
			}
			continue
		}
		supported[m.Name()] = true
		ds, err := m.Desired(rt)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.Name(), err)
		}
		if ds == nil {
			continue
		}
		for _, d := range ds.Resources {
			if prev, ok := desired[d.Addr]; ok && !prev.Implicit {
				perr.add("%s is declared twice (%s, %s)", d.Addr, prev.Pos, d.Pos)
				continue
			}
			desired[d.Addr] = d
		}
		for _, a := range ds.Absents {
			absents[a.Module] = append(absents[a.Module], a)
		}
		for _, x := range ds.Exclusive {
			exclusive[x] = true
		}
		injections = append(injections, ds.Injections...)
	}
	managed := func(a resource.Address) bool {
		m := e.moduleFor(a.Module)
		return m != nil && supported[m.Name()]
	}

	g := graph.New()
	injected := map[resource.Address]bool{}
	for _, inj := range injections {
		if desired[inj.Addr] == nil {
			if !managed(inj.Addr) {
				perr.add("%s needs %s (%s), but %s is not available here", inj.From, inj.Addr, inj.Reason, inj.Addr.Module)
				continue
			}
			d, err := e.moduleFor(inj.Addr.Module).Inject(rt, inj.Addr)
			if err != nil {
				return nil, err
			}
			if d == nil {
				return nil, fmt.Errorf("%s: nothing to inject for %s", inj.Addr.Module, inj.Addr)
			}
			d.Implicit = true
			desired[inj.Addr] = d
			injected[inj.Addr] = true
		}
		if !inj.From.IsZero() {
			g.AddEdge(graph.Edge{From: inj.From, To: inj.Addr, Kind: graph.Hard, Reason: inj.Reason})
		}
	}

	inv := &modules.Inventory{Desired: desired, State: map[resource.Address]resource.Attrs{}}
	for _, a := range e.State.Addresses() {
		inv.State[a], _ = e.State.Get(a)
	}
	for a := range inv.Desired {
		g.AddNode(a)
	}
	for a := range inv.State {
		g.AddNode(a)
	}
	for _, m := range mods {
		if supported[m.Name()] {
			for _, ed := range m.Edges(rt, inv) {
				g.AddEdge(ed)
			}
		}
	}
	for _, d := range desired {
		for _, r := range d.Requires {
			g.AddEdge(graph.Edge{From: d.Addr, To: r, Kind: graph.Hard, Reason: "requires"})
		}
	}
	if err := addRequiresMap(g, rt, desired); err != nil {
		return nil, err
	}
	for _, m := range mods {
		if rl, ok := m.(modules.RunsLast); ok && supported[m.Name()] {
			addLastEdges(g, desired, m, rl)
		}
	}
	if err := g.FindCycle(); err != nil {
		return nil, err
	}
	p.Graph = g
	if graphOnly {
		return p, perr.orNil()
	}

	// Selection: targets match spec and state, skips win, and dependencies of desired resources are pulled in.
	skipped := e.Opts.Skips.MatchAny
	wanted := func(a resource.Address) bool {
		return !skipped(a) && (len(e.Opts.Targets) == 0 || e.Opts.Targets.MatchAny(a))
	}
	inScope := func(mod string) bool {
		return !moduleSkipped(e.Opts.Skips, mod) && (len(e.Opts.Targets) == 0 || e.Opts.Targets.MatchModule(mod))
	}
	run := map[resource.Address]bool{}
	roots := map[resource.Address]bool{}
	for _, a := range g.Nodes() {
		// Injected resources join only with a resource that needs them, so skipping that resource skips them too.
		if inv.Has(a) && managed(a) && wanted(a) && !injected[a] {
			run[a] = true
			if desired[a] != nil {
				roots[a] = true
			}
		}
	}
	depAdded := map[resource.Address]bool{}
	if !e.Opts.NoDeps {
		for a := range g.Closure(roots, func(a resource.Address) bool { return skipped(a) || desired[a] == nil }) {
			if managed(a) && !run[a] {
				depAdded[a], run[a] = true, true
			}
		}
	} else {
		for _, a := range g.Nodes() {
			if !injected[a] || run[a] || !wanted(a) || !managed(a) {
				continue
			}
			for _, ed := range g.Dependents(a) {
				if run[ed.From] {
					run[a] = true
					break
				}
			}
		}
	}
	// Hard dependencies outside the run are observed to check they are satisfied.
	check := map[resource.Address]bool{}
	for a := range run {
		if desired[a] == nil {
			continue
		}
		for _, ed := range g.Deps(a) {
			if ed.Kind == graph.Hard && !run[ed.To] {
				check[ed.To] = true
			}
		}
	}

	queries := map[modules.Module]*modules.Query{}
	query := func(mod string) *modules.Query {
		m := e.moduleFor(mod)
		if m == nil || !supported[m.Name()] {
			return nil
		}
		if queries[m] == nil {
			queries[m] = &modules.Query{}
		}
		return queries[m]
	}
	for _, set := range []map[resource.Address]bool{run, check} {
		for _, a := range sortedSet(set) {
			if q := query(a.Module); q != nil {
				q.Addrs = append(q.Addrs, a)
			}
		}
	}
	for mod, as := range absents {
		if !inScope(mod) {
			continue
		}
		if q := query(mod); q != nil {
			q.Patterns = append(q.Patterns, as...)
		}
	}
	for mod := range exclusive {
		if !inScope(mod) {
			continue
		}
		if q := query(mod); q != nil {
			q.Enumerate = true
		}
	}
	present := map[string][]resource.Address{}
	for _, m := range mods {
		q := queries[m]
		if q == nil {
			continue
		}
		e.task("observing " + m.Name())
		obs, err := m.Observe(ctx, rt, q)
		if err != nil {
			return nil, fmt.Errorf("observe %s: %w", m.Name(), err)
		}
		if obs == nil {
			continue
		}
		for a, l := range obs.Live {
			p.Live[a] = l
		}
		for _, a := range obs.Present {
			present[a.Module] = append(present[a.Module], a)
		}
	}

	// Expand remove: patterns and exclusive mode against what exists.
	absent := map[resource.Address]bool{}
	for mod, as := range absents {
		if !inScope(mod) {
			continue
		}
		for _, ab := range as {
			re, err := resource.GlobRegexp(ab.Pattern)
			if err != nil {
				return nil, err
			}
			for _, a := range present[mod] {
				if re.MatchString(a.ID) && desired[a] == nil && wanted(a) {
					absent[a] = true
				}
			}
		}
	}
	for mod := range exclusive {
		if !inScope(mod) {
			continue
		}
		for _, a := range present[mod] {
			if !inv.Has(a) && wanted(a) {
				absent[a] = true
			}
		}
	}

	// Plan each address in rank order so later modules see earlier decisions.
	byModule := map[modules.Module][]resource.Address{}
	for a := range run {
		m := e.moduleFor(a.Module)
		byModule[m] = append(byModule[m], a)
	}
	for a := range absent {
		if m := e.moduleFor(a.Module); !run[a] {
			byModule[m] = append(byModule[m], a)
		}
	}
	for _, m := range mods {
		addrs := byModule[m]
		if len(addrs) > 0 {
			e.task("planning " + m.Name())
		}
		resource.SortAddresses(addrs)
		for _, a := range addrs {
			st, inState := inv.State[a]
			live := p.Live[a]
			if live == nil {
				live = &resource.Live{}
			}
			if d := desired[a]; d != nil && d.Unknown {
				if !rt.Opts.SkipSensitive {
					perr.add("%s: unknown (a secret cannot be decrypted); provide the key or pass --skip-sensitive to skip it", a)
					continue
				}
				reason := "unknown (cannot decrypt), skipped"
				c := &resource.Change{Addr: a, Action: resource.Noop, Desired: d, Live: live, State: st, Sensitive: true, Reason: reason, Detail: reason}
				p.ByAddr[a] = c
				rt.SetPending(c)
				continue
			}
			c, err := m.Plan(ctx, rt, &modules.PlanItem{Addr: a, Desired: desired[a], State: st, InState: inState, Live: live, Absent: absent[a]})
			if err != nil {
				perr.add("%s: %v", a, err)
				continue
			}
			if c == nil {
				continue
			}
			c.Dependency = depAdded[a]
			if c.Desired != nil && c.Desired.Sensitive {
				c.Sensitive = true
			}
			p.ByAddr[a] = c
			rt.SetPending(c)
		}
	}
	e.order(p)

	e.checkDeps(p, run, &perr)
	blockBrokenRemovals(p, run)
	if len(perr.Msgs) > 0 {
		return p, &perr
	}

	pending := map[modules.Module][]*resource.Change{}
	for _, c := range p.Changes {
		if c.Action != resource.Noop && c.Blocked == "" {
			m := e.moduleFor(c.Addr.Module)
			pending[m] = append(pending[m], c)
		}
	}
	for _, m := range mods {
		if cs := pending[m]; len(cs) > 0 {
			modules.SortChanges(cs)
			e.task("checking " + m.Name())
			if err := m.Preflight(ctx, rt, cs); err != nil {
				return p, fmt.Errorf("%s: %w", m.Name(), err)
			}
		}
	}
	blockBrokenRemovals(p, run)

	changing := map[resource.Address]bool{}
	removal := map[resource.Address]bool{}
	for _, c := range p.Changes {
		if c.Action != resource.Noop && c.Blocked == "" {
			changing[c.Addr] = true
			removal[c.Addr] = c.Action.IsRemoval()
		}
	}
	waves, err := g.Waves(changing, removal, e.rank)
	if err != nil {
		return p, err
	}
	p.Waves = waves
	return p, nil
}

func (e *PlanError) orNil() error {
	if len(e.Msgs) == 0 {
		return nil
	}
	return e
}

// addRequiresMap adds the edges of the top-level requires: map from selectors to addresses.
// ReasonRunsLast marks the order edges added for RunsLast modules.
const ReasonRunsLast = "runs last"

// addLastEdges orders each resource of a RunsLast module after every other desired resource,
// except the ones that already depend on it, which would close a cycle.
func addLastEdges(g *graph.Graph, desired map[resource.Address]*resource.Desired, m modules.Module, rl modules.RunsLast) {
	owned := map[string]bool{}
	for _, o := range m.Owns() {
		owned[o] = true
	}
	for a, d := range desired {
		if !owned[a.Module] || rl.Explicit(d) {
			continue
		}
		above := map[resource.Address]bool{a: true}
		queue := []resource.Address{a}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, ed := range g.Dependents(cur) {
				if !above[ed.From] {
					above[ed.From] = true
					queue = append(queue, ed.From)
				}
			}
		}
		for b := range desired {
			if !above[b] && !owned[b.Module] {
				g.AddEdge(graph.Edge{From: a, To: b, Kind: graph.Order, Reason: ReasonRunsLast})
			}
		}
	}
}

func addRequiresMap(g *graph.Graph, rt *modules.Runtime, desired map[resource.Address]*resource.Desired) error {
	if rt.Spec == nil {
		return nil
	}
	sels := make([]string, 0, len(rt.Spec.Requires))
	for s := range rt.Spec.Requires {
		sels = append(sels, s)
	}
	sort.Strings(sels)
	for _, s := range sels {
		sel, err := resource.ParseSelector(s)
		if err != nil {
			return fmt.Errorf("requires: %w", err)
		}
		var tos []resource.Address
		for _, t := range rt.Spec.Requires[s] {
			to, err := resource.ParseAddress(t)
			if err != nil {
				return fmt.Errorf("requires %s: %w", s, err)
			}
			tos = append(tos, to)
		}
		for a := range desired {
			if sel.Match(a) {
				for _, to := range tos {
					g.AddEdge(graph.Edge{From: a, To: to, Kind: graph.Hard, Reason: "requires (" + s + ")"})
				}
			}
		}
	}
	return nil
}

// moduleSkipped reports a skip that covers every address of module mod.
func moduleSkipped(skips resource.Selectors, mod string) bool {
	for _, s := range skips {
		if s.IsModule() && resource.ModuleMatch(s.Module, mod) {
			return true
		}
	}
	return false
}

func (e *Engine) stateCount(m modules.Module) int {
	n := 0
	for _, o := range m.Owns() {
		n += len(e.State.Resources[o])
	}
	return n
}

func sortedSet(m map[resource.Address]bool) []resource.Address {
	out := make([]resource.Address, 0, len(m))
	for a := range m {
		out = append(out, a)
	}
	resource.SortAddresses(out)
	return out
}

// checkDeps verifies that every hard dependency of a desired resource is planned or present.
func (e *Engine) checkDeps(p *Plan, run map[resource.Address]bool, perr *PlanError) {
	live := func(a resource.Address) bool {
		l := p.Live[a]
		return l != nil && l.Exists
	}
	for _, c := range p.Changes {
		if p.Desired[c.Addr] == nil {
			continue
		}
		for _, ed := range p.Graph.Deps(c.Addr) {
			to := ed.To
			dc := p.ByAddr[to]
			switch {
			case ed.Kind != graph.Hard:
			case p.Desired[to] != nil:
				if !run[to] && !live(to) {
					why := "is not satisfied (--no-deps)"
					if e.Opts.Skips.MatchAny(to) {
						why = "is skipped and not installed"
					}
					perr.add("%s requires %s, which %s", c.Addr, to, why)
				}
			case dc != nil && dc.Action.IsRemoval():
				// blockBrokenRemovals keeps it.
			case live(to):
			case e.moduleFor(to.Module) == nil:
				perr.add("%s requires %s, but no module manages %s", c.Addr, to, to.Module)
			default:
				perr.add("%s requires %s, which is not in the spec and not present on this machine.\n    hint: add %s to the spec, or fix the requires", c.Addr, to, to)
			}
		}
	}
}

// blockBrokenRemovals blocks every removal that a staying resource requires; a blocked removal stays too.
func blockBrokenRemovals(p *Plan, run map[resource.Address]bool) {
	stays := func(a resource.Address) bool {
		c := p.ByAddr[a]
		return c == nil || c.Blocked != "" || !c.Action.IsRemoval() && c.Action != resource.Forget
	}
	for changed := true; changed; {
		changed = false
		for _, c := range p.Changes {
			if !c.Action.IsRemoval() || c.Blocked != "" {
				continue
			}
			for _, ed := range p.Graph.Dependents(c.Addr) {
				if ed.Kind != graph.Hard || !stays(ed.From) {
					continue
				}
				c.Blocked = fmt.Sprintf("required by %s, which stays", ed.From)
				if !run[ed.From] {
					c.Blocked += "; widen the selection to include it"
				}
				changed = true
				break
			}
		}
	}
}

// order sorts changes for display: by module rank, then address.
func (e *Engine) order(p *Plan) {
	p.Changes = p.Changes[:0]
	for _, c := range p.ByAddr {
		p.Changes = append(p.Changes, c)
	}
	sort.Slice(p.Changes, func(i, j int) bool {
		a, b := p.Changes[i].Addr, p.Changes[j].Addr
		if ri, rj := e.rank(a), e.rank(b); ri != rj {
			return ri < rj
		}
		if a.Module != b.Module {
			return a.Module < b.Module
		}
		return a.ID < b.ID
	})
}
