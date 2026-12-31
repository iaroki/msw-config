package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"msw/internal/modules/files"
	"msw/internal/secrets"
	"msw/internal/spec"
)

func newFilesCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "files", Short: "Compare managed files with their sources"}
	var detailed bool
	diff := &cobra.Command{
		Use:   "diff <dest>",
		Short: "Unified diff from the live file to the desired content; sensitive values are masked unless --show-sensitive",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true)
			if err != nil {
				return err
			}
			defer s.Close()
			d, err := files.Diff(cmd.Context(), s.Runtime, args[0])
			if err != nil {
				return err
			}
			if d == "" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s matches its source\n", args[0])
				return nil
			}
			fmt.Fprint(cmd.OutOrStdout(), d)
			if detailed {
				return &ExitError{Code: 2}
			}
			return nil
		},
	}
	diff.Flags().BoolVar(&detailed, "detailed-exitcode", false, "exit 2 when the file differs")
	pull := &cobra.Command{
		Use:   "pull <dest>",
		Short: "Copy the live file back over its source in the repo",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true)
			if err != nil {
				return err
			}
			defer s.Close()
			src, err := files.Pull(cmd.Context(), s.Runtime, args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Copied %s to %s\n", args[0], src)
			return nil
		},
	}
	cmd.AddCommand(diff, pull, newFilesAddCmd(g))
	return cmd
}

func newFilesAddCmd(g *globals) *cobra.Command {
	var req files.AddRequest
	var to string
	cmd := &cobra.Command{
		Use:   "add <path>...",
		Short: "Copy live files into the repo and add files entries that manage them",
		Long: "Copies each path under files/ next to the root spec and adds a files entry to the spec (or to the layer named by --to).\n" +
			"A path under your home is user scope; anything else is system scope. The next msw plan adopts the files.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if req.As != "" && len(args) > 1 {
				return fmt.Errorf("--as names one source; add one path at a time")
			}
			s, err := g.openWith(cmd, false, false)
			if err != nil {
				return err
			}
			defer s.Close()
			if s.SpecLoc.Remote != nil {
				return fmt.Errorf("the spec %s is remote; clone its repository and run msw files add there", s.SpecLoc.Display)
			}
			root := filepath.Dir(s.SpecPath)
			target, err := addTarget(s.Spec, s.SpecPath, to)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(target)
			if err != nil {
				return err
			}
			if secrets.IsSopsFile(target, data) {
				return fmt.Errorf("%s is SOPS-encrypted and changing it would break its MAC; pass --to with a plain spec or layer", target)
			}
			doc, err := parseCommented(target, data)
			if err != nil {
				return err
			}
			if needsSudoRead(s.Facts.Home, args) {
				release, err := s.AcquireFor(cmd.Context(), nil, true)
				if err != nil {
					return err
				}
				defer release()
			}
			var tool *sopsTool
			adder := &files.Adder{RT: s.Runtime, RootDir: root, TargetDir: filepath.Dir(target), Encrypt: func(ctx context.Context, name string, plain []byte) ([]byte, error) {
				if tool == nil {
					if tool, err = sopsCLI(g, root); err != nil {
						return nil, err
					}
				}
				return tool.EncryptData(ctx, name, plain)
			}}
			out := cmd.OutOrStdout()
			var added []*files.Added
			for _, p := range args {
				r := req
				r.Path = p
				res, err := adder.Add(cmd.Context(), r)
				if err != nil {
					return err
				}
				setTreePath(doc.root, []string{"files", res.Scope, res.Key}, res.Entry)
				added = append(added, res)
			}
			if err := rewrite(target, doc.marshal()); err != nil {
				return err
			}
			name, _ := filepath.Rel(root, target)
			for _, res := range added {
				for _, w := range res.Warnings {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
				}
				next := "msw plan adopts it"
				if res.Method == files.MethodSymlink {
					next = "msw apply replaces it with a link and keeps the original as " + res.Dest + ".msw-orig"
				}
				fmt.Fprintf(out, "Added %s as %s (%s) in %s; %s.\n", res.Dest, res.Rel, res.Method, name, next)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&to, "to", "", "spec or layer file that gets the entry (default: the root spec)")
	f.StringVar(&req.As, "as", "", "source path relative to the root spec directory (default: files/<path>)")
	f.StringVar(&req.Method, "method", files.MethodCopy, "copy, symlink or template")
	f.BoolVar(&req.Encrypt, "encrypt", false, "store the source SOPS-encrypted as <source>.sops")
	f.StringArrayVar(&req.Ignore, "ignore", nil, "glob to skip when adding a directory (repeatable)")
	f.BoolVar(&req.Force, "force", false, "overwrite an existing source")
	return cmd
}

// addTarget resolves --to against the working directory, then the root spec directory; it must be a local file of the spec.
func addTarget(s *spec.Spec, root, to string) (string, error) {
	if to == "" {
		return root, nil
	}
	cands := []string{to}
	if !filepath.IsAbs(to) {
		cands = append(cands, filepath.Join(filepath.Dir(root), to))
	}
	for _, c := range cands {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		for _, f := range s.Loaded {
			if f.Loc.Remote == nil && sameFile(f.Loc.Path, abs) {
				return abs, nil
			}
		}
	}
	return "", fmt.Errorf("%s is not a local file of the spec; --to takes the root spec or one of its included layers", to)
}

func sameFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

func needsSudoRead(home string, paths []string) bool {
	for _, p := range paths {
		if strings.HasPrefix(p, "~/") || home != "" && strings.HasPrefix(p, home+"/") {
			continue
		}
		if f, err := os.Open(p); err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return true
			}
		} else {
			f.Close() //nolint:errcheck
		}
	}
	return false
}
