package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/config"
	"msw/internal/facts"
	"msw/internal/secrets"
	"msw/internal/source"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

func localSpecArg(g *globals) string {
	ref := g.f.Spec
	if ref == "" {
		ref = os.Getenv("MSW_SPEC")
	}
	if ref == "" {
		return ""
	}
	if p, err := source.ParseRef(ref); err != nil || p.IsRemote() {
		return ""
	}
	return config.ExpandPath(ref)
}

func repoStartDir(g *globals) string {
	if ref := localSpecArg(g); ref != "" {
		if abs, err := filepath.Abs(ref); err == nil {
			return filepath.Dir(abs)
		}
	}
	if r, err := app.UserConfig(g.f); err == nil && r.Config.Repo != "" {
		if abs, err := filepath.Abs(config.ExpandPath(r.Config.Repo)); err == nil {
			return abs
		}
	}
	wd, _ := os.Getwd()
	return wd
}

func gitRootOf(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}

func describeCondition(n *ytree.Node) string {
	if !n.IsMap() || len(n.Entries) == 0 {
		return "(any)"
	}
	parts := make([]string, 0, len(n.Entries))
	for _, e := range n.Entries {
		if e.Value.IsSeq() {
			vs := make([]string, 0, len(e.Value.Items))
			for _, it := range e.Value.Items {
				vs = append(vs, it.Value)
			}
			parts = append(parts, e.Key+"="+strings.Join(vs, "|"))
			continue
		}
		parts = append(parts, e.Key+"="+e.Value.Value)
	}
	return strings.Join(parts, ", ")
}

func specScaffold(name string, f facts.Facts, includes ...string) *ytree.Node {
	t := ytree.NewMap()
	t.Set("kind", ytree.NewString(spec.KindSpec))
	t.Set("version", ytree.NewInt(spec.SupportedVersion))
	t.Set("name", ytree.NewString(name))
	m := ytree.NewMap()
	if f.OS != "" {
		m.Set("os", ytree.NewString(f.OS))
	}
	if f.Distro != "" {
		m.Set("distro", ytree.NewString(f.Distro))
	}
	if len(m.Entries) > 0 {
		t.Set("match", m)
	}
	inc := ytree.NewStrings(includes...)
	if len(includes) == 0 {
		inc = ytree.NewSeq()
		inc.HeadComment = []string{"Layers merged before this file, for example:", `  - "layers/base.yaml"`}
	}
	t.Set("include", inc)
	return t
}

func schemaModeline(rel string) []string {
	return []string{"yaml-language-server: $schema=" + rel}
}

func schemaRelFrom(dir string) string {
	root := gitRootOf(dir)
	for d := dir; ; d = filepath.Dir(d) {
		p := filepath.Join(d, "msw.schema.json")
		if _, err := os.Stat(p); err == nil {
			if rel, err := filepath.Rel(dir, p); err == nil {
				return filepath.ToSlash(rel)
			}
		}
		if d == root || filepath.Dir(d) == d {
			return "msw.schema.json"
		}
	}
}

func newSpecCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "spec", Short: "List, create, edit and inspect specs"}
	list := &cobra.Command{
		Use:   "list",
		Short: "Specs in the repo directory and whether this machine matches them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSpecList(g, cmd)
		},
	}
	newc := &cobra.Command{
		Use:   "new <name>",
		Short: "Create <name>.yaml with a match for this machine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := args[0]
			if !strings.HasSuffix(path, ".yaml") {
				path += ".yaml"
			}
			path = config.ExpandPath(path)
			if !filepath.IsAbs(path) {
				path = filepath.Join(repoStartDir(g), path)
			}
			if _, err := os.Stat(path); err == nil {
				return fmt.Errorf("%s already exists", path)
			}
			name := strings.TrimSuffix(filepath.Base(path), ".yaml")
			t := specScaffold(name, g.facts(cmd))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			data := yamlout.MarshalDoc(yamlout.Doc{Pre: schemaModeline(schemaRelFrom(filepath.Dir(path))), Root: t})
			if err := state.WriteAtomic(path, data, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Created %s\n", path)
			return nil
		},
	}
	edit := &cobra.Command{
		Use:   "edit [name]",
		Short: "Open a spec in $VISUAL or $EDITOR (SOPS files through sops edit)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := specEditTarget(cmd, g, args)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if secrets.IsSopsFile(path, data) {
				c, err := sopsCLI(g, filepath.Dir(path))
				if err != nil {
					return err
				}
				c.Stdin, c.Stdout, c.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
				if err := c.Edit(cmd.Context(), path); err != nil {
					return err
				}
				return c.style(cmd, path)
			}
			editor := os.Getenv("VISUAL")
			if editor == "" {
				editor = os.Getenv("EDITOR")
			}
			if editor == "" {
				editor = "vi"
			}
			argv := strings.Fields(editor)
			ed := exec.CommandContext(cmd.Context(), argv[0], append(argv[1:], path)...)
			ed.Stdin, ed.Stdout, ed.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
			if err := ed.Run(); err != nil {
				return fmt.Errorf("%s: %w", editor, err)
			}
			return nil
		},
	}
	tree := &cobra.Command{
		Use:   "tree",
		Short: "Include tree with when conditions, skipped includes and diamonds",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.open(cmd, false)
			if err != nil {
				return err
			}
			defer s.Close()
			printIncludeTree(cmd, s)
			return nil
		},
	}
	cmd.AddCommand(list, newc, edit, tree, newSpecMvCmd(g))
	return cmd
}

func specEditTarget(cmd *cobra.Command, g *globals, args []string) (string, error) {
	var ref string
	if len(args) == 1 {
		ref = config.ExpandPath(args[0])
		if _, err := os.Stat(ref); err != nil {
			dir := repoStartDir(g)
			ref = filepath.Join(dir, args[0]+".yaml")
			if _, err := os.Stat(ref); err != nil {
				if alt := filepath.Join(dir, args[0]+".sops.yaml"); regularFileExists(alt) {
					ref = alt
				}
			}
		}
	} else {
		var err error
		if ref, err = app.SpecRef(g.f, g.facts(cmd).Hostname); err != nil {
			return "", err
		}
	}
	if p, err := source.ParseRef(ref); err == nil && p.IsRemote() {
		return "", fmt.Errorf("%s is remote; msw spec edit only edits local files", ref)
	}
	if !regularFileExists(ref) {
		return "", fmt.Errorf("%s: no such spec", ref)
	}
	return ref, nil
}

func regularFileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func runSpecList(g *globals, cmd *cobra.Command) error {
	dir := repoStartDir(g)
	var files []string
	for _, pat := range []string{"*.yaml", "*.yml"} {
		m, err := filepath.Glob(filepath.Join(dir, pat))
		if err != nil {
			return err
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	f := g.facts(cmd)
	h, _, err := g.hooksFor(cmd)
	if err != nil {
		return err
	}
	current := ""
	if ref, err := app.SpecRef(g.f, f.Hostname); err == nil {
		current, _ = filepath.Abs(ref)
	}
	w := cmd.OutOrStdout()
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	n := 0
	for _, p := range files {
		base := filepath.Base(p)
		if strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".state.yaml") || base == "msw.yaml" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		t, err := ytree.Parse(base, data)
		if err != nil || !t.IsMap() {
			continue
		}
		if spec.IsSopsTree(t) {
			if k := t.Get("kind"); k == nil || strings.HasPrefix(k.Value, "ENC[") {
				plain, err := h.Decryptor.Decrypt(p, data)
				if err != nil {
					if n == 0 {
						fmt.Fprintln(tw, "\tFILE\tNAME\tMATCH\tTHIS MACHINE")
					}
					n++
					fmt.Fprintf(tw, "\t%s\t?\t?\tcannot decrypt\n", base)
					continue
				}
				if t, err = ytree.Parse(base, plain); err != nil {
					continue
				}
			}
		}
		if k := t.Get("kind"); k == nil || k.Value != spec.KindSpec {
			continue
		}
		name := strings.TrimSuffix(strings.TrimSuffix(base, ".yaml"), ".sops")
		if v := t.Get("name"); v.IsScalar() && v.Value != "" {
			name = v.Value
		}
		match := t.Get("match")
		verdict := "yes"
		if ok, err := spec.EvalWhen(match, spec.Cond{Facts: f}); err != nil {
			verdict = "error: " + err.Error()
		} else if !ok {
			verdict = "no"
		}
		mark := ""
		if abs, _ := filepath.Abs(p); abs == current {
			mark = "*"
		}
		if n == 0 {
			fmt.Fprintln(tw, "\tFILE\tNAME\tMATCH\tTHIS MACHINE")
		}
		n++
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", mark, base, name, describeCondition(match), verdict)
	}
	if n == 0 {
		fmt.Fprintf(w, "No specs in %s.\n", dir)
		return nil
	}
	return tw.Flush()
}

type includeLine struct {
	text  string
	child *spec.File
	skip  bool
}

func printIncludeTree(cmd *cobra.Command, s *app.Session) {
	w := cmd.OutOrStdout()
	byPath := map[string]*spec.File{}
	var collect func(f *spec.File)
	collect = func(f *spec.File) {
		if f == nil || byPath[f.Loc.Path] != nil {
			return
		}
		byPath[f.Loc.Path] = f
		for _, c := range f.Includes {
			collect(c)
		}
	}
	root := s.Spec.Root
	collect(root)
	for _, f := range s.Spec.Loaded {
		collect(f)
	}
	head := root.Loc.Display
	if m := root.Tree.Get("match"); m != nil {
		head += "  [match: " + describeCondition(m) + "]"
	}
	fmt.Fprintln(w, head)
	printed := map[string]bool{root.Loc.Path: true}
	var walk func(f *spec.File, prefix string)
	walk = func(f *spec.File, prefix string) {
		var lines []includeLine
		if inc := f.Tree.Get("include"); inc.IsSeq() {
			for _, it := range inc.Items {
				ref, when := includeRef(it)
				if ref == "" {
					continue
				}
				cond := ""
				if when != nil {
					cond = "  [when: " + describeCondition(when) + "]"
				}
				if ok, err := spec.EvalWhen(when, s.Spec.Cond); err != nil || !ok {
					lines = append(lines, includeLine{text: ref + cond + "  (skipped)", skip: true})
					continue
				}
				locs, err := s.Hooks.Resolver.Resolve(cmd.Context(), &f.Loc, ref)
				if err != nil {
					lines = append(lines, includeLine{text: ref + cond + "  (error: " + err.Error() + ")"})
					continue
				}
				from := ""
				if strings.ContainsAny(ref, "*?[") {
					from = "  (from " + ref + ")"
					if len(locs) == 0 {
						lines = append(lines, includeLine{text: ref + cond + "  (no matches)"})
					}
				}
				for _, loc := range locs {
					if strings.HasSuffix(loc.Path, ".state.yaml") {
						continue
					}
					lines = append(lines, includeLine{text: loc.Display + cond + from, child: byPath[loc.Path]})
				}
			}
		}
		for i, l := range lines {
			branch, next := "├── ", "│   "
			if i == len(lines)-1 {
				branch, next = "└── ", "    "
			}
			text, descend := l.text, l.child != nil && !l.skip
			if l.child != nil {
				if lw := l.child.Tree.Get("when"); lw != nil {
					text += "  [layer when: " + describeCondition(lw) + "]"
					if ok, err := spec.EvalWhen(lw, s.Spec.Cond); err != nil || !ok {
						text += "  (skipped)"
						descend = false
					}
				}
				if printed[l.child.Loc.Path] {
					text += "  (diamond: already included above)"
					descend = false
				}
				printed[l.child.Loc.Path] = true
			}
			fmt.Fprintln(w, prefix+branch+text)
			if descend {
				walk(l.child, prefix+next)
			}
		}
	}
	walk(root, "")
}

func includeRef(it *ytree.Node) (string, *ytree.Node) {
	switch {
	case it.IsScalar():
		return it.Value, nil
	case it.IsMap():
		ref := ""
		if p := it.Get("path"); p.IsScalar() {
			ref = p.Value
		}
		return ref, it.Get("when")
	}
	return "", nil
}
