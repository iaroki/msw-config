package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/config"
	"msw/internal/spec"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

func newConfigCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Show and change msw settings"}
	var origin bool
	show := &cobra.Command{
		Use:   "show",
		Short: "Effective settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := g.settings(cmd)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(yamlout.Marshal(configTree(r, origin)))
			return err
		},
	}
	show.Flags().BoolVar(&origin, "origin", false, "show the file, env or flag behind each value")
	get := &cobra.Command{
		Use:   "get <key>",
		Short: "One setting on stdout, its origin on stderr",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := g.settings(cmd)
			if err != nil {
				return err
			}
			n, o, ok := r.Get(args[0])
			if !ok {
				return fmt.Errorf("unknown setting %s (msw config show lists them)", args[0])
			}
			if n.IsScalar() {
				fmt.Fprintln(cmd.OutOrStdout(), n.Value)
			} else if _, err := cmd.OutOrStdout().Write(yamlout.Marshal(n)); err != nil {
				return err
			}
			if o != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "# %s\n", o)
			}
			return nil
		},
	}
	path := &cobra.Command{
		Use:   "path",
		Short: "Config files in use, in precedence order",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			w := cmd.OutOrStdout()
			up := config.UserConfigPath(g.f.Config, os.Getenv)
			note := ""
			if _, err := os.Stat(up); err != nil {
				note = " (missing)"
			}
			fmt.Fprintf(w, "user: %s%s\n", up, note)
			if _, err := app.SpecRef(g.f, g.facts(cmd).Hostname); err != nil {
				fmt.Fprintln(w, "repo: (no spec found)")
				return nil
			}
			s, err := g.open(cmd, false)
			if err != nil {
				return err
			}
			defer s.Close()
			repo := s.RepoConfig
			if repo == "" {
				repo = "(none)"
			}
			fmt.Fprintf(w, "repo: %s\nspec: %s\n", repo, s.SpecLoc.Display)
			return nil
		},
	}
	validate := &cobra.Command{
		Use:   "validate",
		Short: "Schema and scope check of every config file in effect",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := g.settings(cmd)
			if err != nil {
				return err
			}
			if err := r.Config.CheckBinaries(os.Getenv); err != nil {
				return err
			}
			files := append([]string{"defaults"}, r.Files...)
			fmt.Fprintf(cmd.OutOrStdout(), "config valid (%s)\n", strings.Join(files, ", "))
			return nil
		},
	}
	cmd.AddCommand(show, get, newConfigSetCmd(g), path, validate)
	return cmd
}

// configTree is the effective config; with origins, each value carries its source as a comment.
func configTree(r *config.Resolved, origins bool) *ytree.Node {
	t := r.Tree()
	if origins {
		for _, k := range config.Keys() {
			if n := t.Lookup(strings.Split(k, ".")...); n != nil {
				n.LineComment = r.Origins[k]
			}
		}
	}
	return t
}

func newConfigSetCmd(g *globals) *cobra.Command {
	var user, repo bool
	cmd := &cobra.Command{
		Use:   "set <key> <value> --user|--repo",
		Short: "Change one setting in the user config or the repo msw.yaml, keeping comments",
		Long:  "Lists take comma-separated values. Map settings take one entry per call, for example binaries.sops or specs.<hostname>. The key must be allowed in the chosen file (msw config show --origin lists the keys).",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if user == repo {
				return errors.New("pass exactly one of --user or --repo")
			}
			scope, path := config.ScopeUser, config.UserConfigPath(g.f.Config, os.Getenv)
			if repo {
				scope, path = config.ScopeRepo, repoConfigPath(g)
			}
			keyPath, val, err := config.ParseSetting(args[0], args[1])
			if err != nil {
				return err
			}
			if data, err := os.ReadFile(path); err == nil {
				if t, err := ytree.Parse(path, data); err == nil && config.IsSopsTree(t) {
					return fmt.Errorf("%s is SOPS-encrypted; change it with msw secret edit %s", path, path)
				}
			}
			if _, err := config.LoadFile(path, scope); err != nil {
				return err
			}
			doc, err := readConfigDoc(path)
			if err != nil {
				return err
			}
			setTreePath(doc.root, keyPath, val)
			if err := config.CheckTree(doc.root, scope, path); err != nil {
				return err
			}
			if err := rewrite(path, doc.marshal()); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Set %s in %s\n", args[0], path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&user, "user", false, "write the user config (~/.config/msw/config.yaml)")
	cmd.Flags().BoolVar(&repo, "repo", false, "write the repo config (msw.yaml)")
	return cmd
}

func repoConfigPath(g *globals) string {
	start := repoStartDir(g)
	if p := config.FindRepoConfig(start); p != "" {
		return p
	}
	root := gitRootOf(start)
	if root == "" {
		root = start
	}
	return filepath.Join(root, "msw.yaml")
}

func setTreePath(t *ytree.Node, path []string, v *ytree.Node) {
	cur := t
	for i, k := range path {
		e := cur.Entry(k)
		if i == len(path)-1 {
			if e != nil {
				v.HeadComment, v.LineComment = e.Value.HeadComment, e.Value.LineComment
				if v.IsSeq() && e.Value.IsSeq() {
					for _, it := range v.Items {
						for _, old := range e.Value.Items {
							if old.IsScalar() && it.IsScalar() && old.Value == it.Value {
								it.HeadComment, it.LineComment = old.HeadComment, old.LineComment
								break
							}
						}
					}
				}
				e.Value = v
				return
			}
			cur.Set(k, v)
			return
		}
		if e == nil {
			next := ytree.NewMap()
			cur.Set(k, next)
			cur = next
			continue
		}
		if !e.Value.IsMap() {
			m := ytree.NewMap()
			m.HeadComment, m.LineComment = e.Value.HeadComment, e.Value.LineComment
			e.Value = m
		}
		cur = e.Value
	}
}

type commentedDoc struct {
	pre      []string
	root     *ytree.Node
	trailing []string
}

func (d *commentedDoc) marshal() []byte {
	out := yamlout.MarshalDoc(yamlout.Doc{Pre: d.pre, Root: d.root})
	for _, l := range d.trailing {
		if l == "" {
			out = append(out, "#\n"...)
			continue
		}
		out = append(out, "# "+l+"\n"...)
	}
	return out
}

func readConfigDoc(path string) (*commentedDoc, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data = nil
	} else if err != nil {
		return nil, err
	}
	doc, err := parseCommented(path, data)
	if err != nil {
		return nil, err
	}
	if doc.root.IsNull() {
		doc.root = ytree.NewMap()
	}
	if !doc.root.IsMap() {
		return nil, fmt.Errorf("%s: expected a map at the top level", path)
	}
	if doc.root.Get("kind") == nil {
		doc.root.Set("kind", ytree.NewString(spec.KindConfig))
		doc.root.Set("version", ytree.NewInt(1))
		moveFirst(doc.root, "kind", "version")
	}
	return doc, nil
}

func parseCommented(name string, data []byte) (*commentedDoc, error) {
	t, err := ytree.Parse(name, data)
	if err != nil {
		return nil, err
	}
	doc := &commentedDoc{root: t}
	f, err := parser.ParseBytes(data, parser.ParseComments, parser.AllowDuplicateMapKey())
	if err != nil {
		return doc, nil
	}
	c := &commentAttacher{}
	body := false
	for _, d := range f.Docs {
		if d == nil || d.Body == nil {
			continue
		}
		if cg, ok := d.Body.(*ast.CommentGroupNode); ok {
			if !body {
				doc.pre = append(doc.pre, commentLines(cg)...)
			} else {
				c.pending = append(c.pending, commentLines(cg)...)
			}
			continue
		}
		body = true
		c.node(d.Body, t)
	}
	doc.trailing = c.pending
	return doc, nil
}

func commentLines(cg *ast.CommentGroupNode) []string {
	if cg == nil {
		return nil
	}
	var out []string
	for _, cm := range cg.Comments {
		if cm == nil || cm.Token == nil {
			continue
		}
		out = append(out, strings.TrimRight(strings.TrimPrefix(cm.Token.Value, " "), " \t"))
	}
	return out
}

// Foot comments become head comments of whatever follows them.
type commentAttacher struct {
	pending []string
}

func (c *commentAttacher) head(n *ytree.Node, lines []string) {
	if len(c.pending) == 0 && len(lines) == 0 {
		return
	}
	n.HeadComment = append(append(append([]string(nil), c.pending...), lines...), n.HeadComment...)
	c.pending = nil
}

func (c *commentAttacher) foot(cg *ast.CommentGroupNode) {
	c.pending = append(c.pending, commentLines(cg)...)
}

func lineOf(cg *ast.CommentGroupNode) string {
	return strings.Join(commentLines(cg), " ")
}

func (c *commentAttacher) node(an ast.Node, n *ytree.Node) {
	if an == nil || n == nil {
		return
	}
	switch v := an.(type) {
	case *ast.DocumentNode:
		c.node(v.Body, n)
	case *ast.AnchorNode:
		c.node(v.Value, n)
	case *ast.TagNode:
		c.node(v.Value, n)
	case *ast.MappingValueNode:
		if n.IsMap() && len(n.Entries) == 1 {
			c.entry(v, n.Entries[0])
		}
	case *ast.MappingNode:
		if !n.IsMap() {
			return
		}
		if v.IsFlowStyle {
			n.LineComment = lineOf(v.GetComment())
			return
		}
		c.foot(v.GetComment())
		for i, mv := range v.Values {
			if i >= len(n.Entries) {
				break
			}
			c.entry(mv, n.Entries[i])
		}
		c.foot(v.FootComment)
	case *ast.SequenceNode:
		if !n.IsSeq() {
			return
		}
		if v.IsFlowStyle {
			n.LineComment = lineOf(v.GetComment())
			return
		}
		for i, it := range v.Values {
			if i >= len(n.Items) {
				break
			}
			var lines []string
			if i == 0 {
				lines = commentLines(v.GetComment())
			}
			if i < len(v.ValueHeadComments) {
				lines = append(lines, commentLines(v.ValueHeadComments[i])...)
			}
			item := n.Items[i]
			c.head(item, lines)
			c.node(it, item)
			if item.IsMap() && len(item.Entries) > 0 {
				first := item.Entries[0].Value
				item.HeadComment = append(item.HeadComment, first.HeadComment...)
				first.HeadComment = nil
			}
		}
		c.foot(v.FootComment)
	default:
		if l := lineOf(an.GetComment()); l != "" {
			n.LineComment = l
		}
	}
}

func (c *commentAttacher) entry(mv *ast.MappingValueNode, e *ytree.Entry) {
	c.head(e.Value, commentLines(mv.GetComment()))
	if k := lineOf(mv.Key.GetComment()); k != "" {
		e.Value.LineComment = k
	}
	c.node(mv.Value, e.Value)
	c.foot(mv.FootComment)
}
