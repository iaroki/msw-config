package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/engine"
	"msw/internal/graph"
	"msw/internal/modules/system"
	"msw/internal/planfile"
	"msw/internal/resource"
	"msw/internal/source"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/ui"
)

// plan runs the planner; on a planning error it shows the partial plan before returning the error.
func plan(cmd *cobra.Command, s *app.Session) (*engine.Plan, error) {
	s.Status.Begin()
	p, err := s.Plan(cmd.Context())
	s.Status.End()
	if err != nil {
		if p != nil && s.Config.Config.Output.Format != "json" {
			ui.RenderPartial(cmd.OutOrStdout(), p, styleFor(s, cmd.OutOrStdout()))
		}
		return nil, err
	}
	return p, nil
}

func newPlanCmd(g *globals) *cobra.Command {
	var out string
	var detailed bool
	cmd := &cobra.Command{
		Use:   "plan [selectors]",
		Short: "Show what apply would change",
		Long:  "Compares the spec, the state and the live system. Exits 3 when a change is blocked by a safety rail; with --detailed-exitcode, 2 when there are changes.",
		Args:  selectorArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true, args...)
			if err != nil {
				return err
			}
			defer s.Close()
			p, err := plan(cmd, s)
			if err != nil {
				return err
			}
			if err := render(cmd, s, p); err != nil {
				return err
			}
			if out != "" {
				if err := savePlan(cmd, s, p, out); err != nil {
					return err
				}
			}
			if n := len(p.Blocked()); n > 0 {
				return blocked(n)
			}
			if detailed && p.HasChanges() {
				return &ExitError{Code: 2}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "save the plan to a file for msw apply <file>")
	cmd.Flags().BoolVar(&detailed, "detailed-exitcode", false, "exit 2 when there are changes")
	generationFlag(cmd, g)
	return cmd
}

// savePlan writes the pending changes 0600; with state encryption on, it is encrypted for the state's recipients.
func savePlan(cmd *cobra.Command, s *app.Session, p *engine.Plan, out string) error {
	in := planfile.File{Spec: s.SpecLoc.Path, SpecHash: s.SpecHash(), Source: s.State.Source, Vars: planfile.VarNames(s.Flags.Vars), NoDeps: s.Flags.NoDeps, SkipSensitive: s.Flags.SkipSensitive, Generation: s.Flags.Generation}
	if s.OrigSpecPath != "" {
		in.Spec = s.OrigSpecPath
	}
	if s.SpecLoc.Remote != nil {
		in.Spec = s.Ref
	}
	var err error
	if in.State, err = filepath.Abs(s.Store.Path); err != nil {
		return err
	}
	for _, t := range s.Targets {
		in.Targets = append(in.Targets, t.Raw)
	}
	for _, sk := range s.Skips {
		in.Skips = append(in.Skips, sk.Selector)
	}
	data := planfile.FromPlan(p, s.State, in).Marshal()
	if s.Store.Encrypt {
		if data, err = s.Hooks.StateCodec.Encrypt(data, nil, s.Store.Path); err != nil {
			return fmt.Errorf("encrypt plan: %w", err)
		}
	}
	if err := state.WriteAtomic(out, data, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Saved the plan to %s. Apply it with: msw apply %s\n", out, out)
	return nil
}

func newApplyCmd(g *globals) *cobra.Command {
	var update bool
	cmd := &cobra.Command{
		Use:   "apply [selectors|plan.yaml]",
		Short: "Converge the system to the spec",
		Long: `Plans, asks "Apply N changes? [y/N/s]" in interactive mode (s picks changes; their dependencies are added back), then applies.
A saved plan (msw plan --out) applies without asking, and only if the spec, state and system have not moved since.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if kind, _ := yamlKind(args[0]); kind == spec.KindPlan {
					return nil
				}
			}
			return selectorArgs(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			saved, err := g.savedPlan(cmd, args)
			if err != nil {
				return err
			}
			if saved != nil {
				if update {
					return errors.New("--update cannot be combined with a saved plan")
				}
				args = saved.Targets
			}
			s, err := g.open(cmd, true, args...)
			if err != nil {
				return err
			}
			defer s.Close()
			if err := rollbackTarget(s, false); err != nil {
				return err
			}
			if saved == nil && (update || s.Config.Config.Apply.Update) && s.Generation == nil {
				if err := runUpdate(cmd, s); err != nil {
					return err
				}
				s.RefreshEngine()
			}
			p, err := plan(cmd, s)
			if err != nil {
				return err
			}
			var only map[resource.Address]bool
			if saved != nil {
				if err := saved.Check(p, s.SpecHash(), s.State.Source, s.State); err != nil {
					return err
				}
				only = saved.Only()
			}
			if err := render(cmd, s, p); err != nil {
				return err
			}
			if n := len(p.Blocked()); n > 0 {
				return blocked(n)
			}
			ok := true
			switch {
			case saved == nil:
				only, ok, err = approve(cmd, s, p)
			case s.Prompt != nil:
				ok, err = confirmRisky(s, p, only)
			}
			if err != nil || !ok {
				return err
			}
			if err := applyPlan(cmd, s, p, only, "Apply"); err != nil {
				return err
			}
			rollbackHint(cmd, s)
			return nil
		},
	}
	cmd.Flags().BoolVar(&update, "update", false, "run msw update first (also apply.update in the config)")
	generationFlag(cmd, g)
	return cmd
}

// savedPlan loads args[0] when it is a saved plan and points the flags at the spec, state, source commit and selection it records.
func (g *globals) savedPlan(cmd *cobra.Command, args []string) (*planfile.File, error) {
	if len(args) != 1 {
		return nil, nil
	}
	if kind, _ := yamlKind(args[0]); kind != spec.KindPlan {
		return nil, nil
	}
	for _, name := range []string{"spec", "state", "skip", "no-deps", "skip-sensitive", "generation"} {
		if cmd.Flags().Changed(name) {
			return nil, fmt.Errorf("a saved plan records --%s; drop it", name)
		}
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return nil, err
	}
	if state.IsEncrypted(data) {
		h, _, err := g.hooksFor(cmd)
		if err != nil {
			return nil, err
		}
		if data, err = h.StateCodec.Decrypt(data, args[0]); err != nil {
			return nil, fmt.Errorf("%s: %w", args[0], err)
		}
	}
	f, err := planfile.Parse(args[0], data)
	if err != nil {
		return nil, err
	}
	if err := f.CheckVars(g.f.Vars); err != nil {
		return nil, err
	}
	g.f.Spec, g.f.Skips, g.f.NoDeps, g.f.SkipSensitive, g.f.Generation = f.Spec, f.Skips, f.NoDeps, f.SkipSensitive, f.Generation
	if f.State != "" {
		g.f.State = f.State
	}
	if f.Source != nil {
		g.f.Pins = source.PinsFor([]spec.RemoteInfo{*f.Source})
	}
	return f, nil
}

// approve asks "Apply N changes? [y/N/s]" in interactive mode and returns the approved changes (nil: all).
// ok is false when the user declined; auto mode approves everything.
func approve(cmd *cobra.Command, s *app.Session, p *engine.Plan) (only map[resource.Address]bool, ok bool, err error) {
	pending := p.Pending()
	if s.Prompt == nil || len(pending) == 0 {
		return nil, true, nil
	}
	ans, err := s.Prompt.Approve(len(pending))
	if err != nil {
		return nil, false, err
	}
	switch ans {
	case ui.ApproveNo:
		fmt.Fprintln(cmd.ErrOrStderr(), "Apply cancelled.")
		return nil, false, nil
	case ui.ApproveSelect:
		items := make([]string, len(pending))
		for i, c := range pending {
			items[i] = strings.TrimSpace(fmt.Sprintf("%s %s %s", ui.Symbol(c), c.Addr, c.Label))
		}
		idx, err := s.Prompt.Select(items)
		if err != nil {
			return nil, false, err
		}
		if only = withDependencies(p, pending, idx); len(only) == 0 {
			fmt.Fprintln(cmd.ErrOrStderr(), "Nothing selected.")
			return nil, false, nil
		}
	}
	if ok, err := confirmRisky(s, p, only); err != nil || !ok {
		return nil, false, err
	}
	return only, true, nil
}

// confirmRisky asks about collateral removals and downgrades, which auto mode blocks unless
// --allow-collateral or --allow-downgrade is given. It prints the cancellation when one is declined.
func confirmRisky(s *app.Session, p *engine.Plan, only map[resource.Address]bool) (bool, error) {
	c := s.Config.Config.Apply
	collateral := map[string][]string{}
	for _, ch := range p.Pending() {
		if ch.Action.IsRemoval() {
			collateral[ch.Addr.Module] = append(collateral[ch.Addr.Module], ch.Collateral...)
		}
	}
	asked := map[string]bool{}
	for _, ch := range p.Pending() {
		if only != nil && !only[ch.Addr] {
			continue
		}
		var q string
		switch m := ch.Addr.Module; {
		case ch.Action.IsRemoval() && len(collateral[m]) > 0 && !c.AllowCollateral && !asked[m]:
			asked[m] = true
			q = fmt.Sprintf("The %s removals also remove %s. Continue?", m, strings.Join(collateral[m], ", "))
		case !ch.Action.IsRemoval() && len(ch.Collateral) > 0 && !c.AllowCollateral:
			q = fmt.Sprintf("%s %s also removes %s. Continue?", ch.Label, ch.Addr, strings.Join(ch.Collateral, ", "))
		case ch.Downgrade && !c.AllowDowngrade:
			q = fmt.Sprintf("Downgrade %s (%s)?", ch.Addr, ch.Detail)
		default:
			continue
		}
		if ok, err := s.Prompt.Confirm(q, false); err != nil || !ok {
			if err == nil {
				fmt.Fprintln(s.Prompt.Out, "Cancelled.")
			}
			return false, err
		}
	}
	return true, nil
}

// withDependencies re-adds pending changes the chosen ones depend on (or that must go first for removals).
func withDependencies(p *engine.Plan, pending []*resource.Change, idx []int) map[resource.Address]bool {
	isPending := map[resource.Address]bool{}
	for _, c := range pending {
		isPending[c.Addr] = true
	}
	only := map[resource.Address]bool{}
	var visit func(a resource.Address)
	visit = func(a resource.Address) {
		if only[a] || !isPending[a] {
			return
		}
		only[a] = true
		if c := p.ByAddr[a]; c != nil && c.Action.IsRemoval() {
			for _, e := range p.Graph.Dependents(a) {
				if d := p.ByAddr[e.From]; d != nil && d.Action.IsRemoval() {
					visit(e.From)
				}
			}
			return
		}
		for _, e := range p.Graph.Deps(a) {
			visit(e.To)
		}
	}
	for _, i := range idx {
		visit(pending[i].Addr)
	}
	return only
}

// applyPlan acquires privilege when needed, applies the approved changes (nil: all) and prints the outcome.
// It also runs with nothing pending, so recorded versions of unchanged resources are refreshed.
func applyPlan(cmd *cobra.Command, s *app.Session, p *engine.Plan, only map[resource.Address]bool, verb string) error {
	ctx := cmd.Context()
	release, err := s.AcquirePrivilege(ctx, p, only)
	if err != nil {
		return err
	}
	defer release()
	store := s.Store
	if s.Flags.DryRun {
		store = nil
	}
	start := time.Now()
	s.Status.Begin()
	inputs := s.GenerationInputs()
	rep, err := s.Engine.Apply(ctx, p, store, progress(cmd, s), only)
	s.Status.End()
	if gm, gerr := s.RecordGeneration(inputs, verb, p, rep, only); gerr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: generation history: %v\n", gerr)
	} else if gm != nil && s.Log != nil {
		s.Log.Debug("recorded generation", "number", gm.Number)
	}
	took := ui.FormatDuration(time.Since(start))
	if err != nil {
		return err
	}
	for _, n := range rep.Notices {
		fmt.Fprintln(cmd.ErrOrStderr(), "note: "+n)
	}
	if err := rep.Err(); err != nil {
		return err
	}
	switch {
	case !p.HasChanges():
	case s.Flags.DryRun:
		fmt.Fprintf(resultOut(cmd, s), "Dry run complete: %d change(s) shown, nothing changed.\n", rep.Applied)
	default:
		fmt.Fprintf(resultOut(cmd, s), "%s complete: %d applied, %d failed, %d skipped in %s.\n", verb, rep.Applied, rep.Failed, rep.Skipped, took)
		hostnameHint(cmd, s, rep)
	}
	return nil
}

// hostnameHint tells how to keep the spec discoverable after an applied hostname change.
func hostnameHint(cmd *cobra.Command, s *app.Session, rep *engine.Report) {
	if s.Spec.System == nil || s.Spec.System.Hostname == "" || s.SpecLoc.Remote != nil {
		return
	}
	host := s.Spec.System.Hostname
	if !slices.ContainsFunc(rep.Results, func(r resource.Result) bool {
		return r.Addr.Module == system.Module && r.Addr.ID == system.Hostname && r.Err == nil && r.Skipped == ""
	}) {
		return
	}
	f := s.Flags
	f.Spec = ""
	if _, err := app.SpecRef(f, host); err == nil {
		return
	}
	w := cmd.ErrOrStderr()
	if s.RepoConfig != "" {
		for name, m := range s.Config.Config.Machines {
			if samePath(app.MachineSpecPath(s.RepoConfig, name, m), s.SpecPath) {
				fmt.Fprintf(w, "note: the hostname is now %s; set machines.%s.hostname to %q in %s so msw finds this spec\n", host, name, host, s.RepoConfig)
				return
			}
		}
	}
	fmt.Fprintf(w, "note: the hostname is now %s and msw finds specs by hostname; rename the spec with \"msw spec mv %s %s\" or map it under machines in msw.yaml\n", host, s.SpecPath, host)
}

func newCheckCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check [selectors]",
		Short: "Drift check; exit 2 if anything differs",
		Args:  selectorArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true, args...)
			if err != nil {
				return err
			}
			defer s.Close()
			p, err := plan(cmd, s)
			if err != nil {
				return err
			}
			if err := render(cmd, s, p); err != nil {
				return err
			}
			if p.HasChanges() {
				return &ExitError{Code: 2}
			}
			return nil
		},
	}
	generationFlag(cmd, g)
	return cmd
}

func newRefreshCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "refresh [selectors]",
		Short: "Sync state with the live system; no system changes",
		Args:  selectorArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true, args...)
			if err != nil {
				return err
			}
			defer s.Close()
			p, err := plan(cmd, s)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			updated, forgotten, drift := 0, 0, 0
			for _, c := range p.Changes {
				switch {
				case c.Action == resource.Forget && c.Blocked == "":
					s.State.Delete(c.Addr)
					forgotten++
				case c.Action == resource.Noop && c.NewState != nil:
					if old, ok := s.State.Get(c.Addr); ok && fmt.Sprint(old) != fmt.Sprint(c.NewState) {
						s.State.Set(c.Addr, c.NewState)
						updated++
					}
				case c.Action == resource.Adopt && len(c.Diff) == 0 && c.NewState != nil && c.Blocked == "":
					s.State.Set(c.Addr, c.NewState)
					updated++
				case c.Drift:
					drift++
					fmt.Fprintf(w, "drift: %s %s\n", c.Addr, styleFor(s, w).Detail(c))
				}
			}
			if !s.Flags.DryRun {
				if err := s.Store.Save(s.State, time.Now()); err != nil {
					return err
				}
			}
			fmt.Fprintf(w, "Refreshed %d resource(s), forgot %d gone from the spec and the system; %d with drift (run msw plan to see the repairs).\n", updated, forgotten, drift)
			return nil
		},
	}
}

func newGraphCmd(g *globals) *cobra.Command {
	var dot bool
	cmd := &cobra.Command{
		Use:   "graph [selectors]",
		Short: "Dependency graph as a text tree or Graphviz",
		Args:  selectorArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, false, args...)
			if err != nil {
				return err
			}
			defer s.Close()
			p, err := s.Engine.Graph(cmd.Context())
			if p == nil || p.Graph == nil {
				return err
			}
			nodes := p.Graph.Nodes()
			if len(s.Targets) > 0 {
				keep := map[resource.Address]bool{}
				for _, n := range nodes {
					if s.Targets.MatchAny(n) {
						keep[n] = true
					}
				}
				for a := range p.Graph.Closure(keep, nil) {
					keep[a] = true
				}
				nodes = nodes[:0]
				for a := range keep {
					nodes = append(nodes, a)
				}
				resource.SortAddresses(nodes)
			}
			w := cmd.OutOrStdout()
			if dot {
				fmt.Fprintln(w, "digraph msw {")
				fmt.Fprintln(w, "  rankdir=LR;")
				in := map[resource.Address]bool{}
				for _, n := range nodes {
					in[n] = true
					fmt.Fprintf(w, "  %q;\n", n.String())
				}
				for _, e := range p.Graph.Edges() {
					if in[e.From] && in[e.To] && e.Reason != engine.ReasonRunsLast {
						style := ""
						if e.Kind == graph.Order {
							style = " [style=dashed]"
						}
						fmt.Fprintf(w, "  %q -> %q%s;\n", e.From.String(), e.To.String(), style)
					}
				}
				fmt.Fprintln(w, "}")
				return err
			}
			for _, n := range nodes {
				fmt.Fprintln(w, n.String())
				var deps []graph.Edge
				last := false
				for _, e := range p.Graph.Deps(n) {
					if e.Reason == engine.ReasonRunsLast {
						last = true
						continue
					}
					deps = append(deps, e)
				}
				sort.Slice(deps, func(i, j int) bool { return deps[i].To.String() < deps[j].To.String() })
				if last {
					deps = append(deps, graph.Edge{To: resource.Address{Module: "*", ID: "*"}, Reason: "runs after everything else"})
				}
				for i, e := range deps {
					branch := "├─"
					if i == len(deps)-1 {
						branch = "└─"
					}
					fmt.Fprintf(w, "  %s %s  (%s)\n", branch, e.To, e.Reason)
				}
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&dot, "dot", false, "Graphviz output")
	return cmd
}
