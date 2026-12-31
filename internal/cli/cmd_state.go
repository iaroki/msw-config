package cli

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"msw/internal/resource"
	"msw/internal/state"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

func newStateCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "state", Short: "Inspect and edit the state file"}
	var to string
	export := &cobra.Command{
		Use:   "export",
		Short: "Print the state as plaintext YAML, or copy the state file with --to",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.openWith(cmd, true, false)
			if err != nil {
				return err
			}
			defer s.Close()
			if to == "" {
				return writeOutput(cmd, "", s.State.Marshal(), s.Store.WasEncrypted())
			}
			if !s.State.Exists() {
				return fmt.Errorf("no state file at %s", s.Store.Path)
			}
			data, err := os.ReadFile(s.Store.Path)
			if err != nil {
				return err
			}
			if err := state.WriteAtomic(to, data, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Copied %s to %s\n", s.Store.Path, to)
			return nil
		},
	}
	export.Flags().StringVar(&to, "to", "", "copy the state file, as stored, to this path")
	cmd.AddCommand(
		&cobra.Command{
			Use:   "list [selectors]",
			Short: "Addresses in state",
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := g.openWith(cmd, true, false)
				if err != nil {
					return err
				}
				defer s.Close()
				sels, err := resource.ParseSelectors(args)
				if err != nil {
					return err
				}
				for _, a := range s.State.Filter(func(a resource.Address) bool { return len(sels) == 0 || sels.MatchAny(a) }) {
					fmt.Fprintln(cmd.OutOrStdout(), a.String())
				}
				return nil
			},
		},
		&cobra.Command{
			Use:   "show <address>",
			Short: "Recorded attributes of one resource",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				a, err := resource.ParseAddress(args[0])
				if err != nil {
					return err
				}
				s, err := g.openWith(cmd, true, false)
				if err != nil {
					return err
				}
				defer s.Close()
				attrs, ok := s.State.Get(a)
				if !ok {
					return fmt.Errorf("%s is not in state", a)
				}
				t := ytree.NewMap()
				t.Set(a.String(), ytree.FromValue(map[string]any(attrs)))
				_, err = cmd.OutOrStdout().Write(yamlout.Marshal(t))
				return err
			},
		},
		&cobra.Command{
			Use:   "rm <selectors...>",
			Short: "Forget resources without touching the system",
			Args:  cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				sels, err := resource.ParseSelectors(args)
				if err != nil {
					return err
				}
				s, err := g.openWith(cmd, true, false)
				if err != nil {
					return err
				}
				defer s.Close()
				addrs := s.State.Filter(sels.MatchAny)
				if len(addrs) == 0 {
					return fmt.Errorf("nothing in state matches %v", args)
				}
				if s.Prompt != nil && len(addrs) > 1 {
					for _, a := range addrs {
						fmt.Fprintln(cmd.ErrOrStderr(), "  - "+a.String())
					}
					if ok, err := s.Prompt.Confirm(fmt.Sprintf("Forget %d resources?", len(addrs)), false); err != nil || !ok {
						return err
					}
				}
				for _, a := range addrs {
					s.State.Delete(a)
					fmt.Fprintf(cmd.OutOrStdout(), "Forgot %s\n", a)
				}
				return s.Store.Save(s.State, time.Now())
			},
		},
		&cobra.Command{
			Use:   "mv <from> <to>",
			Short: "Rename an address in state",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				from, err := resource.ParseAddress(args[0])
				if err != nil {
					return err
				}
				to, err := resource.ParseAddress(args[1])
				if err != nil {
					return err
				}
				if from.Module != to.Module {
					return fmt.Errorf("cannot move %s to another module (%s)", from, to.Module)
				}
				s, err := g.openWith(cmd, true, false)
				if err != nil {
					return err
				}
				defer s.Close()
				attrs, ok := s.State.Get(from)
				if !ok {
					return fmt.Errorf("%s is not in state", from)
				}
				if _, exists := s.State.Get(to); exists {
					return fmt.Errorf("%s is already in state", to)
				}
				s.State.Delete(from)
				s.State.Set(to, attrs)
				fmt.Fprintf(cmd.OutOrStdout(), "Moved %s to %s\n", from, to)
				return s.Store.Save(s.State, time.Now())
			},
		},
		&cobra.Command{
			Use:   "import <address>",
			Short: "Adopt an existing resource into state without changing it",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				a, err := resource.ParseAddress(args[0])
				if err != nil {
					return err
				}
				g.f.NoDeps = true
				s, err := g.openWith(cmd, true, false, a.String())
				if err != nil {
					return err
				}
				defer s.Close()
				if _, ok := s.State.Get(a); ok {
					return fmt.Errorf("%s is already in state", a)
				}
				p, err := plan(cmd, s)
				if err != nil {
					return err
				}
				c := p.ByAddr[a]
				switch {
				case c == nil:
					return fmt.Errorf("%s is not in the spec; add it first", a)
				case c.Action == resource.Create:
					return fmt.Errorf("%s is not present on the system; nothing to import", a)
				case c.Action != resource.Adopt || c.NewState == nil:
					return fmt.Errorf("%s cannot be imported (planned action: %s)", a, c.Action)
				}
				s.State.Set(a, c.NewState)
				w := cmd.OutOrStdout()
				if len(c.Diff) > 0 {
					fmt.Fprintf(w, "Imported %s; it differs from the spec (%s), msw apply will update it\n", a, styleFor(s, w).Detail(c))
				} else {
					fmt.Fprintf(w, "Imported %s\n", a)
				}
				return s.Store.Save(s.State, time.Now())
			},
		},
		export,
		stateCrypt(g, "encrypt", "Encrypt the state file with SOPS now", "encrypted"),
		stateCrypt(g, "decrypt", "Store the state file as plaintext now", "decrypted"),
		stateCrypt(g, "rotate", "Re-encrypt the state file with a fresh data key", "re-encrypted with a fresh data key"),
	)
	return cmd
}

func stateCrypt(g *globals, mode, short, done string) *cobra.Command {
	return &cobra.Command{
		Use:   mode,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.openWith(cmd, true, false)
			if err != nil {
				return err
			}
			defer s.Close()
			if !s.State.Exists() {
				return fmt.Errorf("no state file at %s", s.Store.Path)
			}
			switch mode {
			case "encrypt":
				s.Store.Encrypt = true
			case "decrypt":
				s.Store.Encrypt = false
			case "rotate":
				if !s.Store.WasEncrypted() {
					return errors.New(s.Store.Path + " is not encrypted")
				}
				s.Store.Encrypt = true
				s.SetRotate()
			}
			s.Store.Force = true
			if err := s.Store.Save(s.State, time.Now()); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", s.Store.Path, done)
			if c := s.Config.Config.State.Encrypt; mode != "rotate" && c != s.Store.Encrypt {
				fmt.Fprintf(cmd.ErrOrStderr(), "note: state.encrypt is %v (%s); the next apply converts the file back unless you change it\n", c, s.Config.Origins["state.encrypt"])
			}
			return nil
		},
	}
}
