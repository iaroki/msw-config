package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/engine"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

type importer interface {
	Import(ctx context.Context, rt *modules.Runtime) (*ytree.Node, error)
}

// managerModules maps update.managers entries to modules.
var managerModules = map[string]string{
	"system": "packages.system", "apt": "packages.system", "dnf": "packages.system", "brew": "packages.brew", "flatpak": "packages.flatpak",
	"packages.system": "packages.system", "packages.brew": "packages.brew", "packages.flatpak": "packages.flatpak",
	"downloads": "downloads", "git": "git",
}

func newUpdateCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "update [selectors]",
		Short: "Upgrade packages (pins and holds respected), then refresh recorded versions",
		Long:  "Upgrades every package manager in update.managers (default: all supported) that the selectors name, then records the new versions in state and prints them. Address selectors such as packages.system:vim upgrade only those packages. Pins and holds are kept.",
		Args:  selectorArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true, args...)
			if err != nil {
				return err
			}
			defer s.Close()
			return runUpdate(cmd, s)
		},
	}
}

func versions(p *engine.Plan) map[resource.Address]string {
	out := map[resource.Address]string{}
	for a, l := range p.Live {
		if l != nil && l.Exists {
			if v := l.Attrs.String("version"); v != "" {
				out[a] = v
			}
		}
	}
	return out
}

// upgrade is one module to upgrade: only the named packages, or all of them when names is nil.
type upgrade struct {
	mod   modules.Upgrader
	name  string
	names []string
}

func (u upgrade) String() string {
	if u.names == nil {
		return u.name
	}
	return u.name + " (" + strings.Join(u.names, ", ") + ")"
}

// runUpdate upgrades every selected manager and refreshes recorded versions. Module selectors upgrade
// everything a manager has; address selectors only the installed packages they match.
func runUpdate(cmd *cobra.Command, s *app.Session) error {
	ctx := cmd.Context()
	want := map[string]bool{}
	if s.Spec.Update != nil {
		for _, m := range s.Spec.Update.Managers {
			mod, ok := managerModules[m]
			if !ok {
				return fmt.Errorf("update.managers: unknown manager %q (system, brew, flatpak, downloads, git)", m)
			}
			want[mod] = true
		}
	}
	var mods []modules.Module
	for _, m := range s.Engine.Modules {
		name := m.Name()
		if _, ok := m.(modules.Upgrader); !ok || len(want) > 0 && !want[name] || len(s.Targets) > 0 && !s.Targets.MatchModule(name) || skipped(s, name) {
			continue
		}
		if ok, _ := m.Supported(s.Runtime); ok {
			mods = append(mods, m)
		}
	}
	if len(mods) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "Nothing to update: no supported package manager selected.")
		return nil
	}
	before, err := s.Plan(ctx)
	if err != nil {
		return err
	}
	var jobs []upgrade
	for _, m := range mods {
		u := upgrade{mod: m.(modules.Upgrader), name: m.Name()}
		if !wholeModule(s.Targets, u.name) {
			u.names = []string{}
			for a, l := range before.Live {
				if a.Module == u.name && l != nil && l.Exists && s.Targets.MatchAny(a) {
					u.names = append(u.names, a.ID)
				}
			}
			if len(u.names) == 0 {
				continue
			}
			sort.Strings(u.names)
		}
		jobs = append(jobs, u)
	}
	if len(jobs) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "Nothing to update: the selected packages are not installed.")
		return nil
	}
	var names []string
	for _, u := range jobs {
		names = append(names, u.name)
	}
	if s.Prompt != nil {
		desc := make([]string, len(jobs))
		for i, u := range jobs {
			desc[i] = u.String()
		}
		if ok, err := s.Prompt.Confirm("Upgrade "+strings.Join(desc, ", ")+"?", false); err != nil || !ok {
			if err == nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "Update cancelled.")
			}
			return err
		}
	}
	priv := false
	for _, u := range jobs {
		if pu, ok := u.mod.(modules.PrivilegedUpgrader); ok && pu.UpgradeNeedsPrivilege(s.Runtime, u.names) {
			priv = true
		}
	}
	release, err := s.AcquireFor(ctx, names, priv)
	if err != nil {
		return err
	}
	defer release()
	for _, u := range jobs {
		fmt.Fprintf(cmd.ErrOrStderr(), "updating %s\n", u)
		if err := u.mod.Upgrade(ctx, s.Runtime, u.names); err != nil {
			return fmt.Errorf("update %s: %w", u.name, err)
		}
	}
	s.RefreshEngine()
	after, err := s.Plan(ctx)
	if err != nil {
		return err
	}
	old := versions(before)
	var changed []string
	for a, v := range versions(after) {
		if o, ok := old[a]; ok && o != v {
			changed = append(changed, fmt.Sprintf("  %s  %s -> %s", a, o, v))
		}
	}
	sort.Strings(changed)
	for _, c := range after.Changes {
		if c.Action == resource.Noop && c.NewState != nil {
			if _, ok := s.State.Get(c.Addr); ok {
				s.State.Set(c.Addr, c.NewState)
			}
		}
	}
	if !s.Flags.DryRun {
		if err := s.Store.Save(s.State, time.Now()); err != nil {
			return err
		}
	}
	if len(changed) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "Everything is up to date.")
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "Upgraded %d package(s):\n%s\n", len(changed), strings.Join(changed, "\n"))
	}
	return nil
}

// wholeModule reports whether no targets are set or a module selector names module.
func wholeModule(ts resource.Selectors, module string) bool {
	return len(ts) == 0 || slices.ContainsFunc(ts, func(t resource.Selector) bool {
		return t.IsModule() && resource.ModuleMatch(t.Module, module)
	})
}

// skipped reports whether a whole module is skipped (a module selector, not an address or glob).
func skipped(s *app.Session, module string) bool {
	return slices.ContainsFunc(s.Skips, func(sk engine.Skip) bool {
		return !strings.Contains(sk.Selector, ":") && resource.ModuleMatch(sk.Selector, module)
	})
}

func newBootstrapCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "bootstrap",
		Short: "Install package managers and remotes only (brew, flatpak), with what they need",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.open(cmd, true)
			if err != nil {
				return err
			}
			defer s.Close()
			gp, err := s.Engine.Graph(cmd.Context())
			if err != nil {
				return err
			}
			var targets []string
			for a := range gp.Desired {
				if a.String() == "packages.brew:@bootstrap" || a.Module == "packages.flatpak.remote" {
					targets = append(targets, a.String())
				}
			}
			if len(targets) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "Nothing to bootstrap: the spec sets neither packages.brew.init nor flatpak remotes.")
				return nil
			}
			sort.Strings(targets)
			if err := s.SetTargets(targets); err != nil {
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
			return applyPlan(cmd, s, p, only, "Bootstrap")
		},
	}
}

func newImportCmd(g *globals) *cobra.Command {
	var mods []string
	var out string
	var force bool
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Write the packages you installed and the GNOME settings you changed as a layer (onboarding)",
		Long: "Lists what you installed yourself (not dependencies or base packages) for each package manager, and the dconf keys you set " +
			"(not window state, history or schema defaults), as a layer to include from a spec. Then msw plan should show adopt only.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if out != "" && !force {
				if _, err := os.Lstat(out); err == nil {
					return fmt.Errorf("%s exists; pass --force to overwrite", out)
				}
			}
			s, err := g.open(cmd, false)
			if err != nil {
				return err
			}
			defer s.Close()
			doc := ytree.NewMap()
			doc.Set("kind", ytree.NewString(spec.KindLayer))
			doc.Set("version", ytree.NewInt(spec.SupportedVersion))
			for _, m := range s.Engine.Modules {
				im, ok := m.(importer)
				if !ok || len(mods) > 0 && !slices.ContainsFunc(mods, func(p string) bool { return resource.ModuleMatch(p, m.Name()) }) {
					continue
				}
				if ok, why := m.Supported(s.Runtime); !ok {
					fmt.Fprintf(cmd.ErrOrStderr(), "skipped %s: %s\n", m.Name(), why)
					continue
				}
				frag, err := im.Import(cmd.Context(), s.Runtime)
				if err != nil {
					return fmt.Errorf("import %s: %w", m.Name(), err)
				}
				if frag != nil {
					mergeInto(doc, frag)
				}
			}
			for _, n := range s.Runtime.Notices() {
				fmt.Fprintln(cmd.ErrOrStderr(), "note: "+n)
			}
			data := yamlout.Marshal(doc)
			if out == "" {
				_, err = cmd.OutOrStdout().Write(data)
				return err
			}
			if err := state.WriteAtomic(out, data, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Wrote %s. Review it, then include it from a spec.\n", out)
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&mods, "modules", nil, "modules to import (default: all that support it)")
	cmd.Flags().StringVarP(&out, "out", "o", "", "write to a file")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite --out")
	return cmd
}

func mergeInto(dst, src *ytree.Node) {
	for _, e := range src.Entries {
		cur := dst.Get(e.Key)
		if cur != nil && cur.IsMap() && e.Value.IsMap() {
			mergeInto(cur, e.Value)
			continue
		}
		dst.Set(e.Key, e.Value)
	}
}
