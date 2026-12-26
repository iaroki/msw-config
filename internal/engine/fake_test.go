package engine_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"msw/internal/engine"
	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/state"
)

// world is the fake live system shared by fake modules.
type world struct {
	live map[resource.Address]resource.Attrs
	log  []string
	fail map[resource.Address]bool
	// partial is the state a failing change reports for the work it did before failing.
	partial  map[resource.Address]resource.Attrs
	precheck map[resource.Address]error
	checked  []resource.Address
	queries  map[string][]modules.Query
	// onApply runs before a change applies.
	onApply func(c *resource.Change)
}

func newWorld() *world {
	return &world{live: map[resource.Address]resource.Attrs{}, fail: map[resource.Address]bool{}, partial: map[resource.Address]resource.Attrs{}, precheck: map[resource.Address]error{}, queries: map[string][]modules.Query{}}
}

// fakeMod manages addresses "<name>:<id>" whose single attribute is "v".
type fakeMod struct {
	modules.Base
	w           *world
	name        string
	rank        int
	desired     []*resource.Desired
	absents     []string
	exclusive   bool
	injections  []modules.Injection
	edges       []graph.Edge
	deferred    map[string]bool
	unsupported string
	inject      func(resource.Address) (*resource.Desired, error)
	noResult    bool
}

func (m *fakeMod) Name() string   { return m.name }
func (m *fakeMod) Owns() []string { return []string{m.name} }
func (m *fakeMod) Rank() int      { return m.rank }

func (m *fakeMod) Supported(*modules.Runtime) (bool, string) {
	return m.unsupported == "", m.unsupported
}

func (m *fakeMod) Desired(*modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{Resources: m.desired, Injections: m.injections}
	for _, p := range m.absents {
		ds.Absents = append(ds.Absents, resource.Absent{Module: m.name, Pattern: p})
	}
	if m.exclusive {
		ds.Exclusive = []string{m.name}
	}
	return ds, nil
}

func (m *fakeMod) Inject(rt *modules.Runtime, a resource.Address) (*resource.Desired, error) {
	if m.inject != nil {
		return m.inject(a)
	}
	return m.Base.Inject(rt, a)
}

func (m *fakeMod) Edges(*modules.Runtime, *modules.Inventory) []graph.Edge { return m.edges }

func (m *fakeMod) Observe(_ context.Context, _ *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	m.w.queries[m.name] = append(m.w.queries[m.name], *q)
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	for _, a := range q.Addrs {
		obs.Live[a] = m.w.liveOf(a)
	}
	if len(q.Patterns) > 0 || q.Enumerate {
		for a := range m.w.live {
			if a.Module == m.name {
				obs.Present = append(obs.Present, a)
				obs.Live[a] = m.w.liveOf(a)
			}
		}
		resource.SortAddresses(obs.Present)
	}
	return obs, nil
}

func (w *world) liveOf(a resource.Address) *resource.Live {
	attrs, ok := w.live[a]
	return &resource.Live{Exists: ok, Attrs: attrs}
}

func (m *fakeMod) Plan(_ context.Context, _ *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	equal := it.Desired != nil && it.Live.Exists && it.Live.Attrs.String("v") == it.Desired.Attrs.String("v")
	c := modules.ThreeWay(it, equal, nil)
	if c.Action == resource.Noop && it.InState {
		c.NewState = resource.Attrs{"v": it.Live.Attrs.String("v"), "seen": "live"}
	}
	if m.deferred[it.Addr.ID] && it.Desired != nil {
		c.Deferred = []string{"deferred check"}
	}
	return c, nil
}

func (m *fakeMod) Precheck(_ context.Context, _ *modules.Runtime, c *resource.Change) error {
	m.w.checked = append(m.w.checked, c.Addr)
	return m.w.precheck[c.Addr]
}

func (m *fakeMod) Apply(_ context.Context, _ *modules.Runtime, cs []*resource.Change) []resource.Result {
	var out []resource.Result
	for _, c := range cs {
		if m.w.onApply != nil {
			m.w.onApply(c)
		}
		m.w.log = append(m.w.log, string(c.Action)+" "+c.Addr.String())
		if m.noResult {
			continue
		}
		if m.w.fail[c.Addr] {
			out = append(out, resource.Result{Addr: c.Addr, Err: errors.New("boom"), State: m.w.partial[c.Addr]})
			continue
		}
		switch c.Action {
		case resource.Delete, resource.Forget:
			delete(m.w.live, c.Addr)
			out = append(out, modules.Forgotten(c))
		case resource.Remove:
			delete(m.w.live, c.Addr)
			out = append(out, resource.Result{Addr: c.Addr})
		default:
			m.w.live[c.Addr] = resource.Attrs{"v": c.Desired.Attrs.String("v")}
			out = append(out, modules.OK(c, resource.Attrs{"v": c.Desired.Attrs.String("v")}))
		}
	}
	return out
}

func addr(s string) resource.Address {
	a, err := resource.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

func want(a, v string, requires ...string) *resource.Desired {
	d := &resource.Desired{Addr: addr(a), Attrs: resource.Attrs{"v": v}}
	for _, r := range requires {
		d.Requires = append(d.Requires, addr(r))
	}
	return d
}

func sels(ss ...string) resource.Selectors {
	out := resource.Selectors{}
	for _, s := range ss {
		out = append(out, resource.MustSelector(s))
	}
	return out
}

// fixture wires fake modules "repo" (rank 1), "pkg" (rank 2) and "svc" (rank 7) to one world and one state file.
type fixture struct {
	t              *testing.T
	w              *world
	repo, pkg, svc *fakeMod
	store          *state.Store
	st             *state.State
	opts           engine.Options
	mopts          modules.Options
}

func newFixture(t *testing.T) *fixture {
	w := newWorld()
	f := &fixture{t: t, w: w,
		repo:  &fakeMod{w: w, name: "repo", rank: modules.RankRepos},
		pkg:   &fakeMod{w: w, name: "pkg", rank: modules.RankPackagesSystem},
		svc:   &fakeMod{w: w, name: "svc", rank: modules.RankServices},
		store: &state.Store{Path: filepath.Join(t.TempDir(), "x.state.yaml")},
	}
	f.reload()
	return f
}

func (f *fixture) reload() {
	f.t.Helper()
	st, err := f.store.Load("x.yaml")
	if err != nil {
		f.t.Fatal(err)
	}
	f.st = st
}

// record puts addresses into state as if an earlier apply had created them.
func (f *fixture) record(addrs ...string) {
	f.t.Helper()
	for _, a := range addrs {
		f.st.Set(addr(a), resource.Attrs{"v": "1"})
	}
	if err := f.store.Save(f.st, testTime); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) engine() *engine.Engine {
	rt := &modules.Runtime{Run: &runner.Fake{}, State: f.st, Opts: f.mopts}
	return &engine.Engine{RT: rt, Modules: []modules.Module{f.svc, f.pkg, f.repo}, State: f.st, Opts: f.opts}
}

func (f *fixture) plan() (*engine.Engine, *engine.Plan) {
	f.t.Helper()
	e := f.engine()
	p, err := e.Plan(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return e, p
}

func (f *fixture) apply(ctx context.Context) (*engine.Plan, *engine.Report, error) {
	f.t.Helper()
	e, p := f.plan()
	f.w.log = nil
	rep, err := e.Apply(ctx, p, f.store, nil, nil)
	f.reload()
	return p, rep, err
}

func (f *fixture) inState(a string) bool {
	_, ok := f.st.Get(addr(a))
	return ok
}
