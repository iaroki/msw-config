package cli

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/yamlout"
)

func newFmtCmd(g *globals) *cobra.Command {
	var check, noSort bool
	cmd := &cobra.Command{
		Use:   "fmt [files|dirs]",
		Short: "Rewrite specs and layers in the canonical style, keeping comments",
		Long:  "Formats the given files and the YAML files under the given directories (state files excluded), or every local file of the spec closure. SOPS files only get style changes, so their MAC stays valid. Remote specs cannot be formatted.",
		RunE: func(cmd *cobra.Command, args []string) error {
			files, err := yamlFiles(args)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				s, err := g.open(cmd, false)
				if err != nil {
					return fmt.Errorf("%w\nhint: pass the files to format", err)
				}
				s.Close()
				if s.SpecLoc.Remote != nil {
					return fmt.Errorf("%s is remote; msw fmt only formats local files", s.SpecLoc.Display)
				}
				for _, f := range s.LocalFiles() {
					files = append(files, f.Loc.Path)
				}
			}
			var changed, failed []string
			for _, f := range files {
				data, err := os.ReadFile(f)
				if err != nil {
					return err
				}
				out, err := yamlout.Format(data, app.FmtOptionsFor(data, !noSort))
				if err != nil {
					failed = append(failed, fmt.Sprintf("%s: %v", f, err))
					continue
				}
				if bytes.Equal(out, data) {
					continue
				}
				changed = append(changed, f)
				if !check {
					if err := rewrite(f, out); err != nil {
						return err
					}
				}
			}
			w := cmd.OutOrStdout()
			for _, f := range changed {
				if r, err := filepath.Rel(".", f); err == nil && !strings.HasPrefix(r, "..") {
					f = r
				}
				if check {
					fmt.Fprintf(w, "would reformat %s\n", f)
				} else {
					fmt.Fprintf(w, "formatted %s\n", f)
				}
			}
			if len(failed) > 0 {
				return fmt.Errorf("cannot format:\n  %s", strings.Join(failed, "\n  "))
			}
			if check && len(changed) > 0 {
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "exit 1 when a file would change")
	cmd.Flags().BoolVar(&noSort, "no-sort", false, "keep list order")
	return cmd
}

// yamlFiles expands directories to the YAML files under them, leaving out state files.
func yamlFiles(args []string) ([]string, error) {
	var files []string
	for _, a := range args {
		info, err := os.Stat(a)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, a)
			continue
		}
		err = filepath.WalkDir(a, func(p string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && p != a && strings.HasPrefix(d.Name(), "."):
				return filepath.SkipDir
			case !d.IsDir() && (strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")) && !strings.HasSuffix(p, ".state.yaml"):
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}
