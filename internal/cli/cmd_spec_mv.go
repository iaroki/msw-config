package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/config"
	"msw/internal/secrets"
	"msw/internal/source"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/ytree"
)

func newSpecMvCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:     "mv [from] [to]",
		Aliases: []string{"rename"},
		Short:   "Rename a spec and its state file, and update the config entries that point at them",
		Long: "from defaults to the spec msw finds for this machine, and to to this machine's hostname, so msw then finds the spec by hostname. " +
			"The spec stays in its directory, so its includes still resolve; files tracked by git move with git mv. " +
			"name: follows when it matched the file name, and so do machines entries in msw.yaml and specs.*, state_paths.<name> and skip.<hostname> in the user config. " +
			"--dry-run lists the changes and makes none.",
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			from, err := specEditTarget(cmd, g, args[:min(len(args), 1)])
			if err != nil {
				return err
			}
			host := g.facts(cmd).Hostname
			to := host
			if len(args) == 2 {
				to = args[1]
			}
			mv, err := planSpecMove(cmd.Context(), g, from, to, host)
			if err != nil {
				return err
			}
			return mv.run(cmd, g.f.DryRun)
		},
	}
}

type moveStep struct {
	verb, done, what string
	do, undo         func() error
}

type specMove struct {
	lock  string
	steps []moveStep
	notes []string
}

func (m *specMove) add(verb, done, what string, do, undo func() error) {
	m.steps = append(m.steps, moveStep{verb: verb, done: done, what: what, do: do, undo: undo})
}

func (m *specMove) addWrite(path string, changed []string, data []byte) error {
	orig, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	m.add("update", "Updated", strings.Join(changed, ", ")+" in "+path,
		func() error { return rewrite(path, data) },
		func() error { return rewrite(path, orig) })
	return nil
}

// run applies the steps under the state lock and undoes the finished ones when a step fails.
func (m *specMove) run(cmd *cobra.Command, dryRun bool) error {
	w := cmd.OutOrStdout()
	if !dryRun && m.lock != "" {
		st := &state.Store{Path: m.lock}
		if err := st.Lock(cmd.Context()); err != nil {
			return err
		}
		defer st.Unlock()
	}
	for i, s := range m.steps {
		if dryRun {
			fmt.Fprintf(w, "Would %s %s\n", s.verb, s.what)
			continue
		}
		if err := s.do(); err != nil {
			for j := i - 1; j >= 0; j-- {
				if uerr := m.steps[j].undo(); uerr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not undo %s %s: %v\n", m.steps[j].verb, m.steps[j].what, uerr)
				}
			}
			return fmt.Errorf("%s %s: %w (earlier changes undone)", s.verb, s.what, err)
		}
		fmt.Fprintf(w, "%s %s\n", s.done, s.what)
	}
	for _, n := range m.notes {
		fmt.Fprintln(cmd.ErrOrStderr(), "note: "+n)
	}
	return nil
}

func planSpecMove(ctx context.Context, g *globals, from, to, host string) (*specMove, error) {
	from, err := filepath.Abs(from)
	if err != nil {
		return nil, err
	}
	dir, base := filepath.Dir(from), filepath.Base(from)
	oldStem, suffix := splitSpecFile(base)
	if suffix == "" {
		return nil, fmt.Errorf("%s: a spec file name ends in .yaml", from)
	}
	to, _ = splitSpecFile(to)
	if err := checkSpecName(to); err != nil {
		return nil, err
	}
	if to == oldStem {
		return nil, fmt.Errorf("%s is already named %s", from, to)
	}
	newBase := to + suffix
	toPath := filepath.Join(dir, newBase)
	if _, err := os.Lstat(toPath); err == nil {
		return nil, fmt.Errorf("%s already exists", toPath)
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return nil, err
	}
	t, err := ytree.Parse(from, data)
	if err != nil {
		return nil, err
	}
	if k := t.Get("kind"); !k.IsScalar() || (k.Value != spec.KindSpec && !strings.HasPrefix(k.Value, "ENC[")) {
		return nil, fmt.Errorf("%s is not a spec", from)
	}
	r, err := app.UserConfig(g.f)
	if err != nil {
		return nil, err
	}
	c := r.Config
	m := &specMove{}

	specGit := gitFor(ctx, c, from)
	m.add("rename", "Renamed", from+" to "+newBase+viaGit(specGit),
		func() error { return moveFile(ctx, specGit, from, toPath) },
		func() error { return moveFile(ctx, specGit, toPath, from) })

	oldName, newName := oldStem, to
	if e := t.Entry("name"); e != nil && e.Value.IsScalar() && e.Value.Value != "" {
		oldName, newName = e.Value.Value, e.Value.Value
		line := e.KeyPos.Line
		_, rewritable := replaceSpecName(data, line, to)
		switch {
		case oldName != oldStem:
		case secrets.IsSopsFile(from, data):
			m.notes = append(m.notes, fmt.Sprintf("name: stays %q because %s is SOPS-encrypted; change it with msw spec edit %s", oldName, base, toPath))
		case !rewritable:
			m.notes = append(m.notes, fmt.Sprintf("name: stays %q; set it to %q in %s by hand", oldName, to, toPath))
		default:
			newName = to
			m.add("set", "Set", fmt.Sprintf("name: %q in %s", to, newBase),
				func() error { return setSpecName(toPath, line, to) },
				func() error { return setSpecName(toPath, line, oldName) })
		}
	}

	if p, ok := c.StatePaths[oldName]; ok {
		m.lock = config.ExpandPath(p)
	} else {
		oldState, newState := state.PathFor(from), state.PathFor(toPath)
		m.lock = oldState
		if _, err := os.Lstat(newState); err == nil {
			return nil, fmt.Errorf("%s already exists", newState)
		}
		if regularFileExists(oldState) {
			stateGit := gitFor(ctx, c, oldState)
			backups := filepath.Join(config.StateDir(os.Getenv), "backups")
			move := func(a, b string) error {
				if err := moveFile(ctx, stateGit, a, b); err != nil {
					return err
				}
				_, err := state.MoveBackups(backups, a, b)
				return err
			}
			m.add("rename", "Renamed", oldState+" to "+filepath.Base(newState)+viaGit(stateGit),
				func() error { return move(oldState, newState) },
				func() error { return move(newState, oldState) })
		}
	}

	if err := m.planRepoConfigs(g, c, from, to, newBase, dir); err != nil {
		return nil, err
	}
	if err := m.planUserConfig(g, c, from, oldStem, to, newBase, oldName, newName, host); err != nil {
		return nil, err
	}
	if v := os.Getenv("MSW_SPEC"); v != "" && samePath(config.ExpandPath(v), from) {
		m.notes = append(m.notes, "MSW_SPEC still points at "+from)
	}
	return m, nil
}

// planRepoConfigs points the machines entries naming the spec at its new file: a key that is the
// default <name>.yaml is renamed, an explicit spec: is rewritten.
func (m *specMove) planRepoConfigs(g *globals, c config.Config, from, to, newBase, dir string) error {
	cfgs := app.DiscoveryRepoConfigs(c)
	if p := config.FindRepoConfig(dir); p != "" && !slices.Contains(cfgs, p) {
		cfgs = append(cfgs, p)
	}
	for _, p := range cfgs {
		src, err := app.LoadRepoConfig(g.f, p)
		if err != nil {
			return err
		}
		if src == nil {
			continue
		}
		rc, err := config.Resolve([]config.Source{*src}, os.Getenv, nil, nil)
		if err != nil {
			return err
		}
		var hits []string
		for name, mc := range rc.Config.Machines {
			if samePath(app.MachineSpecPath(p, name, mc), from) {
				hits = append(hits, name)
			}
		}
		if len(hits) == 0 {
			continue
		}
		sort.Strings(hits)
		if src.Encrypted {
			var edits []string
			for _, name := range hits {
				if sv := rc.Config.Machines[name].Spec; sv != "" {
					edits = append(edits, fmt.Sprintf("set machines.%s.spec to %q", name, renamedRef(ytree.NewString(sv), newBase).Value))
				} else {
					edits = append(edits, fmt.Sprintf("rename machines.%s to machines.%s", name, to))
				}
			}
			m.notes = append(m.notes, fmt.Sprintf("%s is SOPS-encrypted and msw does not edit it: %s with msw secret edit %s", p, strings.Join(edits, ", "), p))
			continue
		}
		doc, err := readConfigDoc(p)
		if err != nil {
			return err
		}
		ms := doc.root.Get("machines")
		var changed []string
		for _, name := range hits {
			e := ms.Entry(name)
			if sv := e.Value.Entry("spec"); sv != nil {
				sv.Value = renamedRef(sv.Value, newBase)
				changed = append(changed, "machines."+name+".spec")
				continue
			}
			if ms.Entry(to) != nil {
				return fmt.Errorf("%s: machines.%s already exists", p, to)
			}
			e.Key = to
			changed = append(changed, "machines."+name+" (now machines."+to+")")
		}
		if err := config.CheckTree(doc.root, config.ScopeRepo, p); err != nil {
			return err
		}
		if err := m.addWrite(p, changed, doc.marshal()); err != nil {
			return err
		}
	}
	return nil
}

func (m *specMove) planUserConfig(g *globals, c config.Config, from, oldStem, to, newBase, oldName, newName, host string) error {
	path := config.UserConfigPath(g.f.Config, os.Getenv)
	if !regularFileExists(path) {
		return nil
	}
	doc, err := readConfigDoc(path)
	if err != nil {
		return err
	}
	var changed []string
	if sp := doc.root.Get("specs"); sp.IsMap() {
		for _, e := range sp.Entries {
			if e.Value.IsScalar() && samePath(userSpecPath(c, e.Value.Value), from) {
				e.Value = renamedRef(e.Value, newBase)
				changed = append(changed, "specs."+e.Key)
			}
		}
	}
	if newName != oldName {
		ok, err := renameEntry(doc.root.Get("state_paths"), oldName, newName)
		if err != nil {
			return fmt.Errorf("%s: state_paths.%w", path, err)
		}
		if ok {
			changed = append(changed, "state_paths."+oldName+" (now state_paths."+newName+")")
		}
	}
	if sk := doc.root.Get("skip"); sk.Entry(oldStem) != nil {
		switch {
		case to != host:
			m.notes = append(m.notes, fmt.Sprintf("skip.%s in %s stays: it is keyed by hostname; rename it when this machine's hostname is %s", oldStem, path, to))
		case sk.Entry(to) != nil:
			m.notes = append(m.notes, fmt.Sprintf("skip.%s in %s stays: skip.%s exists", oldStem, path, to))
		default:
			sk.Entry(oldStem).Key = to
			changed = append(changed, "skip."+oldStem+" (now skip."+to+")")
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := config.CheckTree(doc.root, config.ScopeUser, path); err != nil {
		return err
	}
	return m.addWrite(path, changed, doc.marshal())
}

// userSpecPath resolves a specs.<hostname> value the way spec discovery does.
func userSpecPath(c config.Config, v string) string {
	if p, err := source.ParseRef(v); err != nil || p.IsRemote() {
		return ""
	}
	p := config.ExpandPath(v)
	if !filepath.IsAbs(p) && c.Repo != "" {
		p = filepath.Join(config.ExpandPath(c.Repo), p)
	}
	return p
}

// renamedRef replaces the file name of a path value, keeping its directory part as written.
func renamedRef(n *ytree.Node, base string) *ytree.Node {
	v := n.Value
	out := ytree.NewString(v[:strings.LastIndex(v, "/")+1] + base)
	out.HeadComment, out.LineComment = n.HeadComment, n.LineComment
	return out
}

func renameEntry(n *ytree.Node, from, to string) (bool, error) {
	e := n.Entry(from)
	if e == nil {
		return false, nil
	}
	if n.Entry(to) != nil {
		return false, fmt.Errorf("%s already exists", to)
	}
	e.Key = to
	return true, nil
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ea, errA := filepath.EvalSymlinks(a)
	eb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil {
		return ea == eb
	}
	aa, _ := filepath.Abs(a)
	ab, _ := filepath.Abs(b)
	return aa == ab
}

var specSuffixes = []string{".sops.yaml", ".sops.yml", ".yaml", ".yml"}

func splitSpecFile(base string) (stem, suffix string) {
	for _, s := range specSuffixes {
		if st, ok := strings.CutSuffix(base, s); ok && st != "" {
			return st, s
		}
	}
	return base, ""
}

func checkSpecName(name string) error {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("%q is not a spec name: give a file name without a directory", name)
	}
	return nil
}

var specNameLine = regexp.MustCompile(`^(name:[ \t]*)("(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[^\s#"'][^#]*?)([ \t]*(?:#.*)?\r?)$`)

func replaceSpecName(data []byte, line int, name string) ([]byte, bool) {
	lines := strings.Split(string(data), "\n")
	if line < 1 || line > len(lines) {
		return nil, false
	}
	l := lines[line-1]
	loc := specNameLine.FindStringSubmatchIndex(l)
	if loc == nil {
		return nil, false
	}
	lines[line-1] = l[:loc[4]] + strconv.Quote(name) + l[loc[5]:]
	return []byte(strings.Join(lines, "\n")), true
}

func setSpecName(path string, line int, name string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out, ok := replaceSpecName(data, line, name)
	if !ok {
		return fmt.Errorf("%s:%d: not a name: line", path, line)
	}
	return rewrite(path, out)
}

// gitFor returns the git binary when git tracks path, else "".
func gitFor(ctx context.Context, c config.Config, path string) string {
	if gitRootOf(filepath.Dir(path)) == "" {
		return ""
	}
	b, err := c.ResolveBinary("git", os.Getenv)
	if err != nil {
		return ""
	}
	if exec.CommandContext(ctx, b.Path, "-C", filepath.Dir(path), "ls-files", "--error-unmatch", "--", filepath.Base(path)).Run() != nil {
		return ""
	}
	return b.Path
}

func viaGit(git string) string {
	if git == "" {
		return ""
	}
	return " (git mv)"
}

func moveFile(ctx context.Context, git, from, to string) error {
	if git == "" {
		return os.Rename(from, to)
	}
	out, err := exec.CommandContext(ctx, git, "-C", filepath.Dir(from), "mv", "--", filepath.Base(from), filepath.Base(to)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("git mv: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
