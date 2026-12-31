package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/generation"
	"msw/internal/state"
)

func generationFlag(cmd *cobra.Command, g *globals) {
	cmd.Flags().IntVar(&g.f.Generation, "generation", 0, "plan against the spec files recorded by generation N (see msw generations)")
}

// rollbackTarget refuses to restore a generation that did not apply the whole spec, unless forced.
func rollbackTarget(s *app.Session, force bool) error {
	m := s.Generation
	if m == nil {
		return nil
	}
	switch {
	case m.Scope == generation.ScopeDestroy:
		return fmt.Errorf("generation %d is a destroy; run msw destroy instead", m.Number)
	case m.Scope == generation.ScopePartial && !force:
		hint := ""
		if ms, err := s.Generations().List(); err == nil {
			for i := len(ms) - 1; i >= 0; i-- {
				if ms[i].Number < m.Number && ms[i].Scope == generation.ScopeFull {
					hint = fmt.Sprintf("; generation %d applied the whole spec", ms[i].Number)
					break
				}
			}
		}
		return fmt.Errorf("generation %d applied only part of the spec (%s), so restoring it may not give the system it had%s; msw rollback %d --force restores it anyway",
			m.Number, strings.Join(m.Selection, ", "), hint, m.Number)
	}
	return nil
}

func rollbackHint(cmd *cobra.Command, s *app.Session) {
	if s.Generation == nil || s.Flags.DryRun {
		return
	}
	n := s.Generation.Number
	fmt.Fprintf(cmd.ErrOrStderr(), "Restored generation %d. The spec in the repo is unchanged, so the next msw apply re-applies it; msw generations export %d <dir> recovers the old files.\n", n, n)
}

func parseGen(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a generation number", s)
	}
	return n, nil
}

func (g *globals) jsonOutput() bool {
	r, err := app.UserConfig(g.f)
	return err == nil && r.Config.Output.Format == "json"
}

func (g *globals) generations(cmd *cobra.Command) (*generation.Store, string, error) {
	return app.FindGenerations(cmd.Context(), g.f, g.sys, cmd.ErrOrStderr())
}

func counts(c generation.Counts) string {
	s := fmt.Sprintf("+%d ~%d -%d", c.Create, c.Update, c.Delete)
	if c.Failed > 0 {
		s += fmt.Sprintf(" !%d", c.Failed)
	}
	return s
}

func verbOf(m *generation.Manifest) string {
	v := m.Verb
	if m.RollbackOf > 0 {
		v += fmt.Sprintf(" to %d", m.RollbackOf)
	}
	if m.Scope == generation.ScopePartial {
		v += " (partial)"
	}
	return v
}

func when(created string) string {
	t, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return created
	}
	return t.Local().Format("2006-01-02 15:04")
}

func listGenerations(w io.Writer, ms []*generation.Manifest, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if ms == nil {
			ms = []*generation.Manifest{}
		}
		return enc.Encode(ms)
	}
	if len(ms) == 0 {
		_, err := fmt.Fprintln(w, "No generations yet; msw apply records one each time it changes something.")
		return err
	}
	for _, m := range ms {
		if m.Locked {
			fmt.Fprintf(w, "%4d  (encrypted; no key)\n", m.Number)
			continue
		}
		commit := ""
		if m.Git != nil && len(m.Git.Commit) >= 8 {
			commit = m.Git.Commit[:8]
			if m.Git.Dirty {
				commit += "*"
			}
		}
		fmt.Fprintf(w, "%4d  %s  %-22s %-14s %s\n", m.Number, when(m.Created), verbOf(m), counts(m.Counts), commit)
	}
	return nil
}

func showGeneration(w io.Writer, m *generation.Manifest) {
	fmt.Fprintf(w, "Generation %d: %s on %s\n", m.Number, verbOf(m), when(m.Created))
	fmt.Fprintf(w, "  spec:    %s\n", m.Spec.Path)
	fmt.Fprintf(w, "  state:   %s (serial %d)\n", m.State.Path, m.State.Serial)
	if m.Git != nil {
		dirty := ""
		if m.Git.Dirty {
			dirty = " with uncommitted changes"
		}
		fmt.Fprintf(w, "  commit:  %s%s\n", m.Git.Commit, dirty)
	}
	for _, r := range m.Remotes {
		fmt.Fprintf(w, "  remote:  %s@%s %s\n", r.URL, r.Ref, r.Commit)
	}
	if len(m.Selection) > 0 {
		fmt.Fprintf(w, "  partial: %s\n", strings.Join(m.Selection, ", "))
	}
	if len(m.Vars) > 0 {
		fmt.Fprintf(w, "  vars:    %s (give them again to restore it)\n", strings.Join(m.Vars, ", "))
	}
	if !m.Reproducible {
		fmt.Fprintln(w, "  note:    an input was not recorded exactly, so this generation cannot be restored")
	}
	fmt.Fprintf(w, "  changes: %s\n", counts(m.Counts))
	for _, c := range m.Changes {
		mark := ""
		if c.Result != "ok" {
			mark = " (" + c.Result + ")"
		}
		fmt.Fprintf(w, "    %-7s %s %s%s\n", c.Action, c.Addr, c.Label, mark)
	}
	fmt.Fprintf(w, "  inputs:  %d files\n", len(m.Inputs))
	for _, in := range m.Inputs {
		fmt.Fprintf(w, "    %s %s\n", in.Mode, in.Path)
	}
}

func newGenerationsCmd(g *globals) *cobra.Command {
	list := func(cmd *cobra.Command, _ []string) error {
		store, _, err := g.generations(cmd)
		if err != nil {
			return err
		}
		ms, err := store.List()
		if err != nil {
			return err
		}
		return listGenerations(cmd.OutOrStdout(), ms, g.jsonOutput())
	}
	cmd := &cobra.Command{
		Use:   "generations",
		Short: "History of applies: list, show, diff, export and prune generations",
		Long:  "Each apply that changes something records a generation: every spec, layer and source file plus the state it produced. msw rollback N applies one again.",
		Args:  cobra.NoArgs,
		RunE:  list,
	}
	cmd.AddCommand(&cobra.Command{Use: "list", Short: "List generations, oldest first", Args: cobra.NoArgs, RunE: list})
	cmd.AddCommand(&cobra.Command{
		Use:   "show <n>",
		Short: "Show what a generation applied and the files it recorded",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := parseGen(args[0])
			if err != nil {
				return err
			}
			store, _, err := g.generations(cmd)
			if err != nil {
				return err
			}
			m, err := store.Load(n)
			if err != nil {
				return err
			}
			if m.Locked {
				return fmt.Errorf("generation %d is encrypted and no key can decrypt it", n)
			}
			if g.jsonOutput() {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(m)
			}
			showGeneration(cmd.OutOrStdout(), m)
			return nil
		},
	})
	var inputsOnly, resourcesOnly bool
	diff := &cobra.Command{
		Use:   "diff <a> [b]",
		Short: "Compare two generations, or one with the current state",
		Long:  "Shows resources added, removed and changed, then unified diffs of the spec and source files. Without b, resources are compared with the current state and files with the latest generation.",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, statePath, err := g.generations(cmd)
			if err != nil {
				return err
			}
			na, err := parseGen(args[0])
			if err != nil {
				return err
			}
			a, err := store.Load(na)
			if err != nil {
				return err
			}
			var b *generation.Manifest
			if len(args) == 2 {
				nb, err := parseGen(args[1])
				if err != nil {
					return err
				}
				if b, err = store.Load(nb); err != nil {
					return err
				}
			} else if nums, err := store.Numbers(); err == nil && len(nums) > 0 {
				if b, err = store.Load(nums[len(nums)-1]); err != nil {
					return err
				}
			}
			if a.Locked || b != nil && b.Locked {
				return fmt.Errorf("a generation is encrypted and no key can decrypt it")
			}
			w := cmd.OutOrStdout()
			if !inputsOnly {
				sa, err := store.StateOf(a)
				if err != nil {
					return err
				}
				var sb *state.State
				label := "the current state"
				if len(args) == 2 {
					label = fmt.Sprintf("generation %d", b.Number)
					if sb, err = store.StateOf(b); err != nil {
						return err
					}
				} else {
					st := &state.Store{Path: statePath, Codec: store.Codec}
					if sb, err = st.Load(filepath.Base(statePath)); err != nil {
						return err
					}
				}
				lines := generation.DiffResources(sa, sb)
				fmt.Fprintf(w, "Resources, generation %d -> %s:\n", a.Number, label)
				if len(lines) == 0 {
					fmt.Fprintln(w, "  no differences")
				}
				for _, l := range lines {
					fmt.Fprintln(w, "  "+l)
				}
			}
			if !resourcesOnly && b != nil {
				d, err := generation.DiffInputs(store, a, b)
				if err != nil {
					return err
				}
				fmt.Fprintf(w, "Files, generation %d -> %d:\n", a.Number, b.Number)
				if d == "" {
					fmt.Fprintln(w, "  no differences")
				}
				fmt.Fprint(w, d)
			}
			return nil
		},
	}
	diff.Flags().BoolVar(&inputsOnly, "inputs-only", false, "only compare the files")
	diff.Flags().BoolVar(&resourcesOnly, "resources-only", false, "only compare the resources")
	diff.MarkFlagsMutuallyExclusive("inputs-only", "resources-only")
	cmd.AddCommand(diff)
	cmd.AddCommand(&cobra.Command{
		Use:   "export <n> <dir>",
		Short: "Write the spec and source files a generation recorded into a directory",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := parseGen(args[0])
			if err != nil {
				return err
			}
			store, _, err := g.generations(cmd)
			if err != nil {
				return err
			}
			m, err := store.Load(n)
			if err != nil {
				return err
			}
			if m.Locked {
				return fmt.Errorf("generation %d is encrypted and no key can decrypt it", n)
			}
			root, err := store.Export(m, args[1])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Exported %d files of generation %d; the root spec is %s\n", len(m.Inputs), n, root)
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "rm <n>...",
		Short: "Delete generations",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var ns []int
			for _, a := range args {
				n, err := parseGen(a)
				if err != nil {
					return err
				}
				ns = append(ns, n)
			}
			store, statePath, err := g.generations(cmd)
			if err != nil {
				return err
			}
			lock := &state.Store{Path: statePath}
			if err := lock.Lock(cmd.Context()); err != nil {
				return err
			}
			defer lock.Unlock()
			if err := store.Remove(ns...); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Deleted %d generation(s).\n", len(ns))
			return nil
		},
	})
	var keep int
	prune := &cobra.Command{
		Use:   "prune",
		Short: "Keep only the newest generations (default: generations.keep)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, statePath, err := g.generations(cmd)
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("keep") {
				r, err := app.UserConfig(g.f)
				if err != nil {
					return err
				}
				keep = r.Config.Generations.Keep
			}
			if keep < 1 {
				return fmt.Errorf("--keep must be at least 1")
			}
			lock := &state.Store{Path: statePath}
			if err := lock.Lock(cmd.Context()); err != nil {
				return err
			}
			defer lock.Unlock()
			removed, err := store.Prune(keep)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Deleted %d generation(s); kept the newest %d.\n", len(removed), keep)
			return nil
		},
	}
	prune.Flags().IntVar(&keep, "keep", 0, "number of generations to keep")
	cmd.AddCommand(prune)
	return cmd
}

func newRollbackCmd(g *globals) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "rollback [n]",
		Short: "Apply the spec files recorded by an earlier generation (default: the one before the latest)",
		Long: "Plans against the files generation n recorded, asks for approval and applies. Downloads that follow latest and git clones that follow a branch go back to the version and commit it recorded.\n" +
			"The repo is not changed: the next msw apply converges to the current spec again.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, _, err := g.generations(cmd)
			if err != nil {
				return err
			}
			var n int
			if len(args) == 1 {
				if n, err = parseGen(args[0]); err != nil {
					return err
				}
			} else {
				nums, err := store.Numbers()
				if err != nil {
					return err
				}
				if len(nums) < 2 {
					return fmt.Errorf("there is no earlier generation to roll back to; msw generations lists them")
				}
				n = nums[len(nums)-2]
			}
			g.f.Generation = n
			s, err := g.open(cmd, true)
			if err != nil {
				return err
			}
			defer s.Close()
			if err := rollbackTarget(s, force); err != nil {
				return err
			}
			p, err := plan(cmd, s)
			if err != nil {
				return err
			}
			if err := render(cmd, s, p); err != nil {
				return err
			}
			if n := len(p.Blocked()); n > 0 {
				return blocked(n)
			}
			only, ok, err := approve(cmd, s, p)
			if err != nil || !ok {
				return err
			}
			if err := applyPlan(cmd, s, p, only, "Rollback"); err != nil {
				return err
			}
			rollbackHint(cmd, s)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "restore a generation that applied only part of the spec")
	return cmd
}
