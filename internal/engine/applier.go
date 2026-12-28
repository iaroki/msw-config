package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/state"
)

// Report is the outcome of an apply.
type Report struct {
	Results []resource.Result
	Applied int
	Failed  int
	Skipped int
	Notices []string
}

func (r *Report) Err() error {
	if r.Failed == 0 {
		return nil
	}
	var msgs []string
	for _, res := range r.Results {
		if res.Err != nil {
			msgs = append(msgs, fmt.Sprintf("%s: %v", res.Addr, res.Err))
		}
	}
	return fmt.Errorf("%d change(s) failed:\n  %s", r.Failed, strings.Join(msgs, "\n  "))
}

// Progress receives apply events for the UI.
type Progress interface {
	Start(c *resource.Change)
	Done(c *resource.Change, r resource.Result)
}

// Apply executes a plan wave by wave and writes state after each wave.
// only, when set, limits the run to those addresses.
func (e *Engine) Apply(ctx context.Context, p *Plan, store *state.Store, prog Progress, only map[resource.Address]bool) (*Report, error) {
	rt := e.RT
	rep := &Report{}
	in := func(a resource.Address) bool { return only == nil || only[a] }
	var blocked []string
	for _, c := range p.Blocked() {
		if in(c.Addr) {
			blocked = append(blocked, fmt.Sprintf("%s: %s", c.Addr, c.Blocked))
		}
	}
	if len(blocked) > 0 {
		return rep, fmt.Errorf("%w:\n  %s", ErrBlocked, strings.Join(blocked, "\n  "))
	}
	save := func() error {
		if store == nil {
			return nil
		}
		if err := store.Save(e.State, time.Now()); err != nil {
			return fmt.Errorf("write state: %w", err)
		}
		return nil
	}
	if rt.Spec != nil && p.HasChanges() {
		for _, h := range rt.Spec.Hooks.PreApply {
			e.task("pre_apply: " + h)
			if _, err := rt.Run.Run(ctx, runner.Cmd{Argv: []string{"sh", "-c", h}, Mutates: true, Stream: true}); err != nil {
				return rep, fmt.Errorf("pre_apply hook: %w", err)
			}
		}
	}
	failed := map[resource.Address]bool{}
	for _, wave := range p.Waves {
		e.runWave(ctx, p, wave, in, failed, rep, prog)
		if err := save(); err != nil {
			return rep, err
		}
	}
	// No-op changes may still refresh recorded attributes such as versions.
	if !rt.Opts.DryRun {
		for _, c := range p.Changes {
			if c.Action == resource.Noop && c.NewState != nil && in(c.Addr) {
				if _, ok := e.State.Get(c.Addr); ok {
					e.State.Set(c.Addr, c.NewState)
				}
			}
		}
	}
	if err := save(); err != nil {
		return rep, err
	}
	if err := ctx.Err(); err != nil {
		return rep, fmt.Errorf("apply interrupted: %w", err)
	}
	if rt.Spec != nil && rep.Applied > 0 {
		for _, h := range rt.Spec.Hooks.PostApply {
			e.task("post_apply: " + h)
			if _, err := rt.Run.Run(ctx, runner.Cmd{Argv: []string{"sh", "-c", h}, Mutates: true, Stream: true}); err != nil {
				rep.Notices = append(rep.Notices, fmt.Sprintf("post_apply hook failed: %v", err))
			}
		}
	}
	rep.Notices = append(rep.Notices, rt.Notices()...)
	return rep, nil
}

// runWave applies one wave in batches of one module and direction, then runs queued handlers.
func (e *Engine) runWave(ctx context.Context, p *Plan, wave []resource.Address, in func(resource.Address) bool, failed map[resource.Address]bool, rep *Report, prog Progress) {
	var batches [][]*resource.Change
	for _, a := range wave {
		c := p.ByAddr[a]
		if c == nil || !in(a) {
			continue
		}
		if n := len(batches); n > 0 && e.sameBatch(batches[n-1][0], c) {
			batches[n-1] = append(batches[n-1], c)
		} else {
			batches = append(batches, []*resource.Change{c})
		}
	}
	for _, batch := range batches {
		halt := e.halted(ctx, rep)
		var ready []*resource.Change
		for _, c := range batch {
			why := halt
			if why == "" {
				if dep := failedDep(p.Graph, c, failed); dep != "" {
					why = "dependency failed (" + dep + ")"
				}
			}
			if why != "" {
				e.record(c, resource.Result{Addr: c.Addr, Skipped: why}, failed, rep, prog)
				continue
			}
			ready = append(ready, c)
		}
		e.runBatch(ctx, e.moduleFor(batch[0].Addr.Module), ready, failed, rep, prog)
	}
	if ctx.Err() != nil {
		return
	}
	for _, h := range e.RT.TakeHandlers() {
		if failed[h.Source] {
			continue
		}
		e.task("on_change: " + h.Cmd)
		if _, err := e.RT.Run.Run(ctx, runner.Cmd{Argv: []string{"sh", "-c", h.Cmd}, Sudo: h.Sudo, Mutates: true}); err != nil {
			rep.Results = append(rep.Results, resource.Result{Addr: h.Source, Err: fmt.Errorf("on_change %q: %w", h.Cmd, err)})
			rep.Failed++
			failed[h.Source] = true
		}
	}
}

func (e *Engine) sameBatch(a, b *resource.Change) bool {
	return e.moduleFor(a.Addr.Module) == e.moduleFor(b.Addr.Module) && a.Action.IsRemoval() == b.Action.IsRemoval()
}

// halted says why the apply stops before the next batch, if it does.
func (e *Engine) halted(ctx context.Context, rep *Report) string {
	switch {
	case ctx.Err() != nil:
		return "not run: apply interrupted"
	case e.RT.Opts.FailFast && rep.Failed > 0:
		return "not run: stopped at the first failure (--fail-fast)"
	}
	return ""
}

// failedDep names a hard dependency that failed or was skipped; a removal waits on its dependents instead.
func failedDep(g *graph.Graph, c *resource.Change, failed map[resource.Address]bool) string {
	if c.Action.IsRemoval() {
		for _, ed := range g.Dependents(c.Addr) {
			if ed.Kind == graph.Hard && failed[ed.From] {
				return ed.From.String()
			}
		}
		return ""
	}
	for _, ed := range g.Deps(c.Addr) {
		if ed.Kind == graph.Hard && failed[ed.To] {
			return ed.To.String()
		}
	}
	return ""
}

func (e *Engine) runBatch(ctx context.Context, m modules.Module, batch []*resource.Change, failed map[resource.Address]bool, rep *Report, prog Progress) {
	rt := e.RT
	var ready []*resource.Change
	for _, c := range batch {
		// A dry run installs nothing, so checks deferred until dependencies exist cannot pass.
		if len(c.Deferred) > 0 && !rt.Opts.DryRun {
			if err := m.Precheck(ctx, rt, c); err != nil {
				e.record(c, resource.Result{Addr: c.Addr, Err: err}, failed, rep, prog)
				continue
			}
		}
		if prog != nil {
			prog.Start(c)
		}
		ready = append(ready, c)
	}
	if len(ready) == 0 {
		return
	}
	e.task(batchTask(ready))
	byAddr := map[resource.Address]resource.Result{}
	for _, r := range m.Apply(ctx, rt, ready) {
		byAddr[r.Addr] = r
	}
	for _, c := range ready {
		r, ok := byAddr[c.Addr]
		if !ok {
			r = resource.Result{Addr: c.Addr, Err: fmt.Errorf("module %s returned no result", m.Name())}
		}
		e.record(c, r, failed, rep, prog)
	}
}

// record counts a result and updates state; failed and skipped changes propagate to their dependents.
// A failed change still records the State its module returned, so work done before the failure stays tracked.
func (e *Engine) record(c *resource.Change, r resource.Result, failed map[resource.Address]bool, rep *Report, prog Progress) {
	rep.Results = append(rep.Results, r)
	switch {
	case r.Err != nil:
		failed[c.Addr] = true
		rep.Failed++
	case r.Skipped != "":
		failed[c.Addr] = true
		rep.Skipped++
	default:
		rep.Applied++
	}
	if !e.RT.Opts.DryRun && r.Skipped == "" {
		switch {
		case r.Forget || r.Err == nil && (c.Action.IsRemoval() || c.Action == resource.Forget):
			e.State.Delete(c.Addr)
		case r.State != nil:
			e.State.Set(c.Addr, r.State)
		}
	}
	if prog != nil {
		prog.Done(c, r)
	}
}

// batchTask names a batch for the progress line: "packages.system: install git, htop, vim +2".
func batchTask(cs []*resource.Change) string {
	label := func(c *resource.Change) string {
		if c.Label != "" {
			return c.Label
		}
		return string(c.Action)
	}
	out := cs[0].Addr.Module + ": "
	if !slices.ContainsFunc(cs, func(c *resource.Change) bool { return label(c) != label(cs[0]) }) {
		out += label(cs[0]) + " "
	}
	ids := make([]string, 0, 3)
	for _, c := range cs[:min(len(cs), 3)] {
		ids = append(ids, c.Addr.ID)
	}
	out += strings.Join(ids, ", ")
	if len(cs) > 3 {
		out += fmt.Sprintf(" +%d", len(cs)-3)
	}
	return out
}
