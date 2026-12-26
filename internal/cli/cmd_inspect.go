package cli

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/modules"
	"msw/internal/schema"
	"msw/internal/spec"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

func newFactsCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "facts",
		Short: "Show detected facts about this machine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := app.UserConfig(g.f)
			if err != nil {
				return err
			}
			f := g.facts(cmd)
			if r.Config.Output.Format == "json" {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(f)
			}
			_, err = cmd.OutOrStdout().Write(yamlout.Encode(f))
			return err
		},
	}
}

func newValidateCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "validate",
		Short: "Check the spec: schema, merge conflicts, dependency graph, unknown dconf keys and style",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.open(cmd, false)
			if err != nil {
				return err
			}
			defer s.Close()
			issues := s.Issues
			if _, err := s.Engine.Graph(cmd.Context()); err != nil {
				issues = append(issues, spec.Issue{Level: spec.Error, Msg: err.Error()})
			}
			for _, m := range s.Engine.Modules {
				v, ok := m.(interface {
					Validate(rt *modules.Runtime) []error
				})
				if !ok {
					continue
				}
				if ok, _ := m.Supported(s.Runtime); !ok {
					continue
				}
				for _, err := range v.Validate(s.Runtime) {
					issues = append(issues, spec.Issue{Level: spec.Error, Msg: err.Error()})
				}
			}
			issues = append(issues, s.Lint(cmd.Context())...)
			issues = append(issues, s.FmtIssues()...)
			w := cmd.OutOrStdout()
			for _, i := range issues {
				fmt.Fprintln(w, i.String())
			}
			if issues.HasErrors() {
				return fmt.Errorf("%s is invalid", s.SpecLoc.Display)
			}
			fmt.Fprintf(w, "%s is valid (%d files)\n", s.SpecLoc.Display, len(s.Spec.Loaded))
			return nil
		},
	}
}

func newRenderCmd(g *globals) *cobra.Command {
	var explain, decrypt bool
	var out string
	cmd := &cobra.Command{
		Use:   "render",
		Short: "Print the merged spec; secrets show as (sensitive) unless --decrypt",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.open(cmd, false)
			if err != nil {
				return err
			}
			defer s.Close()
			if decrypt {
				if err := s.Spec.RequireDecrypted(); err != nil {
					return err
				}
			}
			t := s.Spec.Tree.Clone()
			t.Walk(func(_ []string, n *ytree.Node) bool {
				if n.IsScalar() && n.Sensitive && !decrypt {
					n.Value = "(sensitive)"
				}
				if explain && n.IsScalar() && !n.Pos.IsZero() {
					n.LineComment = n.Pos.String()
				}
				return true
			})
			t.Set("kind", ytree.NewString(spec.KindSpec))
			t.Set("version", ytree.NewInt(spec.SupportedVersion))
			moveFirst(t, "kind", "version")
			return writeOutput(cmd, out, yamlout.Marshal(t), decrypt && t.AnySensitive())
		},
	}
	cmd.Flags().BoolVar(&explain, "explain", false, "annotate every value with the file:line it came from")
	cmd.Flags().BoolVar(&decrypt, "decrypt", false, "show decrypted secrets")
	cmd.Flags().StringVarP(&out, "out", "o", "", "write to a file (0600 when it holds decrypted secrets)")
	return cmd
}

func moveFirst(t *ytree.Node, keys ...string) {
	var head []*ytree.Entry
	for _, k := range keys {
		if e := t.Entry(k); e != nil {
			head = append(head, e)
		}
	}
	rest := slices.DeleteFunc(slices.Clone(t.Entries), func(e *ytree.Entry) bool { return slices.Contains(keys, e.Key) })
	t.Entries = append(head, rest...)
}

func newSchemaCmd() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "schema",
		Short: "Print the JSON Schema for specs and layers (yaml-language-server)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := schema.Generate()
			if err != nil {
				return err
			}
			return writeOutput(cmd, out, append(b, '\n'), false)
		},
	}
	cmd.Flags().StringVarP(&out, "out", "o", "", "write to a file")
	return cmd
}
