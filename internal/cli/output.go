package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/engine"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/ui"
)

func styleFor(s *app.Session, w io.Writer) ui.Style {
	c := s.Config.Config.Output
	color := c.Color == "always" || c.Color == "auto" && ui.IsTerminal(w) && os.Getenv("NO_COLOR") == ""
	return ui.Style{Color: color, ShowUnchanged: c.ShowUnchanged, ShowSensitive: s.Flags.ShowSensitive, ModuleLabel: func(m string) string {
		if m == "packages.system" && s.Facts.SystemPM != "" {
			return m + " (" + s.Facts.SystemPM + ")"
		}
		return m
	}}
}

// render prints a plan on stdout as text or, with output.format json, as JSON.
func render(cmd *cobra.Command, s *app.Session, p *engine.Plan) error {
	w := cmd.OutOrStdout()
	if s.Config.Config.Output.Format == "json" {
		return ui.RenderJSON(w, p, styleFor(s, w))
	}
	ui.RenderPlan(w, p, styleFor(s, w))
	return nil
}

// resultOut is where summaries after a rendered plan go: stdout, or stderr when stdout carries JSON.
func resultOut(cmd *cobra.Command, s *app.Session) io.Writer {
	if s.Config.Config.Output.Format == "json" {
		return cmd.ErrOrStderr()
	}
	return cmd.OutOrStdout()
}

func progress(cmd *cobra.Command, s *app.Session) *ui.Progress {
	c := s.Config.Config.Output
	w := cmd.ErrOrStderr()
	return &ui.Progress{W: s.Status.Writer(w), Style: styleFor(s, w), Quiet: c.Level == "warn" || c.Level == "error", Timestamps: c.Timestamps}
}

func blocked(n int) error {
	return fmt.Errorf("%w: %d change(s); see above", engine.ErrBlocked, n)
}

// writeOutput writes data to path, or to stdout when path is empty. Sensitive output is written 0600
// and prints a warning before it reaches a terminal.
func writeOutput(cmd *cobra.Command, path string, data []byte, sensitive bool) error {
	if path != "" {
		mode := os.FileMode(0o644)
		if sensitive {
			mode = 0o600
		}
		return state.WriteAtomic(path, data, mode)
	}
	if sensitive && ui.IsTerminal(cmd.OutOrStdout()) {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: writing decrypted content to the terminal")
	}
	_, err := cmd.OutOrStdout().Write(data)
	return err
}

// rewrite replaces a file atomically, keeping its permissions and any symlink pointing at it.
func rewrite(path string, data []byte) error {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	return state.WriteAtomic(path, data, mode)
}

// selectorArgs rejects files passed where selectors belong, as in "msw plan debian.yaml".
func selectorArgs(_ *cobra.Command, args []string) error {
	for _, a := range args {
		kind, ok := yamlKind(a)
		if !ok {
			continue
		}
		switch kind {
		case spec.KindPlan:
			return fmt.Errorf("%s is a saved plan; apply it on its own: msw apply %s", a, a)
		case spec.KindLayer:
			return fmt.Errorf("%s: layers cannot be applied; apply a spec that includes it", a)
		case spec.KindSpec:
			return fmt.Errorf("%s is a spec, not a selector; pass it with -s %s", a, a)
		}
		return fmt.Errorf("%s is a file, not a selector; pass the spec with -s", a)
	}
	return nil
}

// yamlKind reads the kind of a YAML file argument; ok is false when arg is not a readable YAML file.
func yamlKind(arg string) (kind string, ok bool) {
	if !strings.HasSuffix(arg, ".yaml") && !strings.HasSuffix(arg, ".yml") {
		return "", false
	}
	data, err := os.ReadFile(arg)
	if err != nil {
		return "", false
	}
	kind, _, _, _ = state.Header(data)
	return kind, true
}
