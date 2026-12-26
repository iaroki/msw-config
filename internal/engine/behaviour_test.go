package engine_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"msw/internal/engine"
	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
)

var testTime = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

var ctx = context.Background()

func results(rep *engine.Report) map[string]string {
	out := map[string]string{}
	for _, r := range rep.Results {
		switch {
		case r.Err != nil:
			out[r.Addr.String()] = "error: " + r.Err.Error()
		case r.Skipped != "":
			out[r.Addr.String()] = "skipped: " + r.Skipped
		default:
			out[r.Addr.String()] = "ok"
		}
	}
	return out
}

func planErr(t *testing.T, f *fixture) (*engine.Plan, error) {
	t.Helper()
	p, err := f.engine().Plan(ctx)
	if err == nil {
		t.Fatalf("plan succeeded: %s", summary(p))
	}
	return p, err
}

func TestHardFailureSkipsDependentsOrderDoesNot(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a"), want("svc:y", "1"), want("svc:z", "1", "svc:x")}
	f.svc.edges = []graph.Edge{{From: addr("svc:y"), To: addr("pkg:a"), Kind: graph.Order}}
	f.w.fail[addr("pkg:a")] = true
	_, rep, err := f.apply(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := results(rep)
	if got["svc:x"] != "skipped: dependency failed (pkg:a)" || got["svc:z"] != "skipped: dependency failed (svc:x)" || got["svc:y"] != "ok" {
		t.Fatalf("results: %v", got)
	}
	if rep.Applied != 1 || rep.Failed != 1 || rep.Skipped != 2 || !strings.Contains(rep.Err().Error(), "pkg:a: boom") {
		t.Fatalf("report: %+v", rep)
	}
	if !slices.Equal(f.w.log, []string{"create pkg:a", "create svc:y"}) {
		t.Fatalf("ran: %v", f.w.log)
	}
	if f.inState("pkg:a") || f.inState("svc:x") || !f.inState("svc:y") {
		t.Fatalf("state: %v", f.st.Addresses())
	}
	if _, p := f.plan(); summary(p) != "create pkg:a; create svc:x; create svc:z" {
		t.Fatalf("re-plan: %s", summary(p))
	}
}

func TestFailedChangeRecordsPartialState(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	f.w.fail[addr("pkg:a")] = true
	f.w.partial[addr("pkg:a")] = resource.Attrs{"previous": "0"}
	_, rep, err := f.apply(ctx)
	if err != nil || rep.Failed != 1 || results(rep)["svc:x"] != "skipped: dependency failed (pkg:a)" {
		t.Fatalf("apply: %v %v", err, results(rep))
	}
	if a, ok := f.st.Get(addr("pkg:a")); !ok || a.String("previous") != "0" {
		t.Fatalf("partial state: %v %v", a, ok)
	}
}

func TestRemoveListDropsStateEntry(t *testing.T) {
	f := newFixture(t)
	f.record("pkg:old")
	f.w.live[addr("pkg:old")] = resource.Attrs{"v": "1"}
	f.pkg.absents = []string{"old"}
	p, rep, err := f.apply(ctx)
	if err != nil || rep.Err() != nil || summary(p) != "remove pkg:old" {
		t.Fatalf("apply: %v %v %s", err, rep.Err(), summary(p))
	}
	if f.inState("pkg:old") {
		t.Fatal("removed address still in state")
	}
}

func TestRemovalFailureKeepsHardDependency(t *testing.T) {
	f := newFixture(t)
	f.record("svc:x", "pkg:a", "pkg:b")
	for _, a := range []string{"svc:x", "pkg:a", "pkg:b"} {
		f.w.live[addr(a)] = resource.Attrs{"v": "1"}
	}
	f.svc.edges = []graph.Edge{{From: addr("svc:x"), To: addr("pkg:a"), Kind: graph.Hard}, {From: addr("svc:x"), To: addr("pkg:b"), Kind: graph.Order}}
	f.w.fail[addr("svc:x")] = true
	p, rep, err := f.apply(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Waves) != 2 || p.Waves[0][0] != addr("svc:x") {
		t.Fatalf("waves: %v", p.Waves)
	}
	if got := results(rep); got["pkg:a"] != "skipped: dependency failed (svc:x)" || got["pkg:b"] != "ok" {
		t.Fatalf("results: %v", got)
	}
	if !f.inState("svc:x") || !f.inState("pkg:a") || f.inState("pkg:b") {
		t.Fatalf("state: %v", f.st.Addresses())
	}
}

func TestDeferredPrecheck(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a"), want("svc:z", "1", "svc:x")}
	f.svc.deferred = map[string]bool{"x": true}
	f.w.precheck[addr("svc:x")] = errors.New("unit x still does not exist")
	_, rep, err := f.apply(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := results(rep)
	if got["svc:x"] != "error: unit x still does not exist" || got["svc:z"] != "skipped: dependency failed (svc:x)" {
		t.Fatalf("results: %v", got)
	}
	if !slices.Equal(f.w.checked, []resource.Address{addr("svc:x")}) || !slices.Equal(f.w.log, []string{"create pkg:a"}) {
		t.Fatalf("checked %v, ran %v", f.w.checked, f.w.log)
	}
}

func TestDryRunSkipsPrechecksAndState(t *testing.T) {
	f := newFixture(t)
	f.record("pkg:old")
	f.w.live[addr("pkg:old")] = resource.Attrs{"v": "1"}
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1"), want("pkg:old", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	f.svc.deferred = map[string]bool{"x": true}
	f.mopts.DryRun = true
	e, p := f.plan()
	before := f.st.Marshal()
	rep, err := e.Apply(ctx, p, nil, nil, nil)
	if err != nil || rep.Err() != nil {
		t.Fatal(err, rep.Err())
	}
	if len(f.w.checked) != 0 {
		t.Fatalf("prechecks ran in a dry run: %v", f.w.checked)
	}
	if string(f.st.Marshal()) != string(before) {
		t.Fatalf("dry run changed state:\n%s", f.st.Marshal())
	}
}

func TestTargetPullsInDesiredDependenciesOnly(t *testing.T) {
	f := newFixture(t)
	f.record("repo:old")
	f.w.live[addr("repo:old")] = resource.Attrs{"v": "1"}
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1", "repo:old"), want("pkg:b", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	f.opts.Targets = sels("svc:x")
	_, p := f.plan()
	if got := summary(p); got != "create pkg:a; create svc:x" {
		t.Fatalf("plan: %s", got)
	}
	if !p.ByAddr[addr("pkg:a")].Dependency || p.ByAddr[addr("svc:x")].Dependency {
		t.Fatal("dependency marks")
	}
}

func TestTargetedRemovalDoesNotPullDependencies(t *testing.T) {
	f := newFixture(t)
	f.record("pkg:gone", "repo:r")
	f.w.live[addr("pkg:gone")] = resource.Attrs{"v": "1"}
	f.w.live[addr("repo:r")] = resource.Attrs{"v": "1"}
	f.repo.desired = []*resource.Desired{want("repo:r", "2")}
	f.pkg.edges = []graph.Edge{{From: addr("pkg:gone"), To: addr("repo:r"), Kind: graph.Hard}}
	f.opts.Targets = sels("pkg:gone")
	if _, p := f.plan(); summary(p) != "delete pkg:gone" {
		t.Fatalf("plan: %s", summary(p))
	}
}

func TestSkippedDependency(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.pkg.absents = []string{"*"}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	f.opts.Skips = sels("pkg")
	f.w.live[addr("pkg:a")] = resource.Attrs{"v": "1"}
	if _, p := f.plan(); summary(p) != "create svc:x" {
		t.Fatalf("plan: %s", summary(p))
	}
	for _, q := range f.w.queries["pkg"] {
		if len(q.Patterns) > 0 || !slices.Equal(q.Addrs, []resource.Address{addr("pkg:a")}) {
			t.Fatalf("skipped module observed beyond the dependency: %+v", q)
		}
	}
	delete(f.w.live, addr("pkg:a"))
	if _, err := planErr(t, f); !strings.Contains(err.Error(), "svc:x requires pkg:a, which is skipped and not installed") {
		t.Fatalf("error: %v", err)
	}
}

func TestNoDeps(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	f.opts = engine.Options{Targets: sels("svc:x"), NoDeps: true}
	if _, err := planErr(t, f); !strings.Contains(err.Error(), "svc:x requires pkg:a, which is not satisfied (--no-deps)") {
		t.Fatalf("error: %v", err)
	}
	f.w.live[addr("pkg:a")] = resource.Attrs{"v": "1"}
	if _, p := f.plan(); summary(p) != "create svc:x" {
		t.Fatalf("plan: %s", summary(p))
	}
}

func TestRemovalBlockedByStayingResource(t *testing.T) {
	f := newFixture(t)
	f.record("pkg:a", "repo:r")
	for _, a := range []string{"pkg:a", "repo:r", "svc:x"} {
		f.w.live[addr(a)] = resource.Attrs{"v": "1"}
	}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	f.pkg.edges = []graph.Edge{{From: addr("pkg:a"), To: addr("repo:r"), Kind: graph.Hard}}
	_, p := f.plan()
	if b := p.ByAddr[addr("pkg:a")].Blocked; b != "required by svc:x, which stays" {
		t.Fatalf("pkg:a: %q", b)
	}
	if b := p.ByAddr[addr("repo:r")].Blocked; b != "required by pkg:a, which stays" {
		t.Fatalf("blocked removal does not cascade: %q", b)
	}
	if len(p.Waves) != 1 || !slices.Equal(p.Waves[0], []resource.Address{addr("svc:x")}) {
		t.Fatalf("blocked changes scheduled: %v", p.Waves)
	}
}

func TestTargetedRemovalBlockedByUnselectedDependent(t *testing.T) {
	f := newFixture(t)
	f.record("svc:x", "pkg:a")
	f.w.live[addr("svc:x")] = resource.Attrs{"v": "1"}
	f.w.live[addr("pkg:a")] = resource.Attrs{"v": "1"}
	f.svc.edges = []graph.Edge{{From: addr("svc:x"), To: addr("pkg:a"), Kind: graph.Hard}}
	f.opts.Targets = sels("pkg")
	_, p := f.plan()
	if b := p.ByAddr[addr("pkg:a")].Blocked; b != "required by svc:x, which stays; widen the selection to include it" {
		t.Fatalf("pkg:a: %q", b)
	}
	f.opts.Targets = nil
	if _, p := f.plan(); summary(p) != "delete pkg:a; delete svc:x" {
		t.Fatalf("untargeted: %s", summary(p))
	}
	delete(f.w.live, addr("svc:x"))
	if _, p := f.plan(); summary(p) != "delete pkg:a; forget svc:x" {
		t.Fatalf("forgotten dependent: %s", summary(p))
	}
}

func TestRemovePatternsFollowTargetsAndSkips(t *testing.T) {
	for _, c := range []struct {
		targets, skips []string
		want           string
		observed       bool
	}{
		{want: "remove pkg:evince; remove pkg:evolution", observed: true},
		{targets: []string{"pkg:evolution"}, want: "remove pkg:evolution", observed: true},
		{targets: []string{"pkg:ev*"}, want: "remove pkg:evince; remove pkg:evolution", observed: true},
		{targets: []string{"pkg:evo*"}, want: "remove pkg:evolution", observed: true},
		{targets: []string{"svc"}},
		{skips: []string{"pkg:evince"}, want: "remove pkg:evolution", observed: true},
		{skips: []string{"pkg"}},
	} {
		f := newFixture(t)
		f.pkg.absents = []string{"evo*", "evince"}
		for _, a := range []string{"pkg:evolution", "pkg:evince", "pkg:vim"} {
			f.w.live[addr(a)] = resource.Attrs{"v": "1"}
		}
		f.opts = engine.Options{Targets: sels(c.targets...), Skips: sels(c.skips...)}
		if _, p := f.plan(); summary(p) != c.want {
			t.Errorf("targets %v skips %v: %q, want %q", c.targets, c.skips, summary(p), c.want)
		}
		if observed := len(f.w.queries["pkg"]) > 0; observed != c.observed {
			t.Errorf("targets %v skips %v: observed %v", c.targets, c.skips, f.w.queries["pkg"])
		}
	}
}

func TestExclusive(t *testing.T) {
	f := newFixture(t)
	f.pkg.exclusive = true
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.w.live[addr("pkg:a")] = resource.Attrs{"v": "1"}
	f.w.live[addr("pkg:b")] = resource.Attrs{"v": "1"}
	if _, p := f.plan(); summary(p) != "adopt pkg:a; remove pkg:b" {
		t.Fatalf("plan: %s", summary(p))
	}
	f.opts.Targets = sels("pkg:a")
	if _, p := f.plan(); summary(p) != "adopt pkg:a" {
		t.Fatalf("targeted: %s", summary(p))
	}
}

func TestPlanErrorKeepsOrderedChanges(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:missing", "other:y")}
	p, err := planErr(t, f)
	var perr *engine.PlanError
	if !errors.As(err, &perr) || len(perr.Msgs) != 2 ||
		!strings.Contains(err.Error(), "svc:x requires pkg:missing, which is not in the spec and not present on this machine") ||
		!strings.Contains(err.Error(), "svc:x requires other:y, but no module manages other") {
		t.Fatalf("error: %v", err)
	}
	if p == nil || summary(p) != "create pkg:a; create svc:x" {
		t.Fatalf("plan with the error: %v", p)
	}
}

func TestDeclarationsAndInjections(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1"), want("pkg:a", "2")}
	if _, err := planErr(t, f); !strings.Contains(err.Error(), "pkg:a is declared twice") {
		t.Fatalf("error: %v", err)
	}

	f = newFixture(t)
	f.svc.desired = []*resource.Desired{want("svc:x", "1")}
	f.svc.injections = []modules.Injection{{Addr: addr("pkg:tool"), Reason: "rule: tool", From: addr("svc:x")}}
	f.pkg.inject = func(a resource.Address) (*resource.Desired, error) { return want(a.String(), "1"), nil }
	_, p := f.plan()
	if summary(p) != "create pkg:tool; create svc:x" || !p.Desired[addr("pkg:tool")].Implicit || len(p.Waves) != 2 {
		t.Fatalf("injection: %s %v", summary(p), p.Waves)
	}
	f.pkg.inject = func(resource.Address) (*resource.Desired, error) { return nil, nil }
	if _, err := f.engine().Plan(ctx); err == nil {
		t.Fatal("empty injection accepted")
	}
	f.pkg.unsupported = "no package manager"
	if _, err := planErr(t, f); !strings.Contains(err.Error(), "svc:x needs pkg:tool (rule: tool), but pkg is not available here") {
		t.Fatalf("error: %v", err)
	}
}

func TestCycle(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1", "svc:x")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	var cerr *graph.CycleError
	if _, err := f.engine().Plan(ctx); !errors.As(err, &cerr) {
		t.Fatalf("error: %v", err)
	}
}

func TestCancelStopsBetweenWavesAndKeepsState(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	f.w.onApply = func(c *resource.Change) {
		if c.Addr == addr("pkg:a") {
			cancel()
		}
	}
	_, rep, err := f.apply(cctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error: %v", err)
	}
	if !slices.Equal(f.w.log, []string{"create pkg:a"}) || !f.inState("pkg:a") || f.inState("svc:x") {
		t.Fatalf("ran %v, state %v", f.w.log, f.st.Addresses())
	}
	if got := results(rep)["svc:x"]; got != "skipped: not run: apply interrupted" {
		t.Fatalf("svc:x: %s", got)
	}
}

func TestFailFast(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1"), want("pkg:b", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1"), want("svc:y", "1", "pkg:b")}
	f.w.fail[addr("pkg:a")] = true
	f.mopts.FailFast = true
	_, rep, err := f.apply(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.w.log, []string{"create pkg:a", "create pkg:b"}) || !f.inState("pkg:b") {
		t.Fatalf("ran %v, state %v", f.w.log, f.st.Addresses())
	}
	got := results(rep)
	if rep.Skipped != 2 || got["svc:x"] != "skipped: not run: stopped at the first failure (--fail-fast)" || got["svc:y"] != got["svc:x"] {
		t.Fatalf("results: %v", got)
	}
}

func TestMissingResult(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.pkg.noResult = true
	_, rep, err := f.apply(ctx)
	if err != nil || rep.Err() == nil || !strings.Contains(rep.Err().Error(), "module pkg returned no result") {
		t.Fatalf("apply: %v %v", err, rep.Err())
	}
}

func TestOnlyAndBlocked(t *testing.T) {
	f := newFixture(t)
	f.record("pkg:a")
	f.w.live[addr("pkg:a")] = resource.Attrs{"v": "1"}
	f.w.live[addr("svc:x")] = resource.Attrs{"v": "1"}
	f.pkg.desired = []*resource.Desired{want("pkg:new", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "pkg:a")}
	e, p := f.plan()
	if _, err := e.Apply(ctx, p, f.store, nil, nil); !errors.Is(err, engine.ErrBlocked) || len(f.w.log) != 0 {
		t.Fatalf("blocked plan applied: %v %v", err, f.w.log)
	}
	rep, err := e.Apply(ctx, p, f.store, nil, map[resource.Address]bool{addr("pkg:new"): true})
	if err != nil || rep.Applied != 1 || !slices.Equal(f.w.log, []string{"create pkg:new"}) {
		t.Fatalf("only: %v %+v %v", err, rep, f.w.log)
	}
}

func TestNoopRefreshesRecordedAttributes(t *testing.T) {
	f := newFixture(t)
	f.record("pkg:a")
	f.w.live[addr("pkg:a")] = resource.Attrs{"v": "1"}
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	p, _, err := f.apply(ctx)
	if err != nil || p.HasChanges() {
		t.Fatalf("apply: %v %s", err, summary(p))
	}
	if a, _ := f.st.Get(addr("pkg:a")); a.String("seen") != "live" {
		t.Fatalf("state: %v", a)
	}
}

func TestEmptyPlan(t *testing.T) {
	f := newFixture(t)
	p, rep, err := f.apply(ctx)
	if err != nil || p.HasChanges() || len(p.Waves) != 0 || rep.Applied+rep.Failed+rep.Skipped != 0 {
		t.Fatalf("empty: %v %+v", err, rep)
	}
}
