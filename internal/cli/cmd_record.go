package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/modules"
	"msw/internal/modules/dconf"
	"msw/internal/runner"
	"msw/internal/secrets"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/ytree"
)

func newRecordCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "record", Short: "Record settings you change in desktop apps as spec entries"}
	var out, into string
	var dur time.Duration
	var all, force bool
	d := &cobra.Command{
		Use:   "dconf [dir]",
		Short: "Watch dconf while you change GNOME settings, then write the changes as a layer",
		Long: "Dumps dconf, watches it until Ctrl-C, --duration or dconf watch exits, dumps again and writes what changed.\n" +
			"Keys that record window state or history (dconf.ignore) are left out unless --all. Without -o or --into the layer goes to stdout.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if out != "" && into != "" {
				return fmt.Errorf("pass -o or --into, not both")
			}
			if out != "" && !force {
				if _, err := os.Lstat(out); err == nil {
					return fmt.Errorf("%s exists; pass --force to overwrite", out)
				}
			}
			dir := "/"
			if len(args) == 1 {
				dir = args[0]
			}
			var doc *commentedDoc
			cfgDir, _ := os.Getwd()
			if into != "" {
				data, err := os.ReadFile(into)
				if err != nil {
					return err
				}
				if secrets.IsSopsFile(into, data) {
					return fmt.Errorf("%s is SOPS-encrypted and changing it would break its MAC; record into a plain spec or layer", into)
				}
				if doc, err = parseCommented(into, data); err != nil {
					return err
				}
				if !doc.root.IsMap() {
					return fmt.Errorf("%s: expected a map at the top level", into)
				}
				cfgDir = filepath.Dir(into)
			}
			r, err := app.ConfigAt(g.f, cfgDir)
			if err != nil {
				return err
			}
			c := r.Config
			rt := &modules.Runtime{Facts: g.sys.DetectFacts(cmd.Context()), Config: &c, Run: &runner.Local{}, Binary: func(name string) (string, error) {
				b, err := c.ResolveBinary(name, os.Getenv)
				return b.Path, err
			}}
			m := dconf.New()
			if ok, why := m.Supported(rt); !ok {
				return fmt.Errorf("cannot record dconf: %s", why)
			}
			ctx := cmd.Context()
			until := "press Ctrl-C when done"
			if dur > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, dur)
				defer cancel()
				until = "recording stops after " + dur.String() + " or on Ctrl-C"
			}
			errw := cmd.ErrOrStderr()
			fmt.Fprintf(errw, "Recording %s: change settings now; %s.\n", dir, until)
			rec, err := m.Record(ctx, rt, dconf.RecordOptions{Dir: dir, All: all, Echo: func(p, v string) {
				if v == "" {
					v = "reset"
				}
				fmt.Fprintf(errw, "recorded %s: %s\n", p, v)
			}})
			if err != nil {
				return err
			}
			section := m.Layer(rt, rec)
			if rec.Ignored > 0 {
				fmt.Fprintf(errw, "Left out %d changes to window state or history (dconf.ignore); --all keeps them.\n", rec.Ignored)
			}
			if doc != nil {
				return recordInto(cmd, into, doc, section, rec)
			}
			layer := ytree.NewMap()
			layer.Set("kind", ytree.NewString(spec.KindLayer))
			layer.Set("version", ytree.NewInt(spec.SupportedVersion))
			if len(section.Entries) > 0 {
				layer.Set("dconf", section)
			}
			nd := &commentedDoc{root: layer}
			if len(rec.Reset) > 0 {
				nd.trailing = append(nd.trailing, "Reset to their defaults while recording; remove them from your spec:")
				for _, k := range rec.Reset {
					nd.trailing = append(nd.trailing, "  "+k)
				}
			}
			data := nd.marshal()
			if out == "" {
				_, err := cmd.OutOrStdout().Write(data)
				return err
			}
			if err := state.WriteAtomic(out, data, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(errw, "Wrote %s. Review it, then include it from a spec.\n", out)
			return nil
		},
	}
	f := d.Flags()
	f.StringVarP(&out, "out", "o", "", "write a new layer file")
	f.StringVar(&into, "into", "", "merge the changes into an existing spec or layer, keeping its comments")
	f.DurationVar(&dur, "duration", 0, "stop after this long (default: until Ctrl-C)")
	f.BoolVar(&all, "all", false, "keep keys the ignore list leaves out")
	f.BoolVar(&force, "force", false, "overwrite -o")
	cmd.AddCommand(d)
	return cmd
}

func recordInto(cmd *cobra.Command, path string, doc *commentedDoc, section *ytree.Node, rec *dconf.Recording) error {
	set := 0
	for _, de := range section.Entries {
		for _, ke := range de.Value.Entries {
			setTreePath(doc.root, []string{"dconf", de.Key, ke.Key}, ke.Value)
			set++
		}
	}
	removed := 0
	if dc := doc.root.Get("dconf"); dc.IsMap() {
		for _, k := range rec.Reset {
			i := len(k) - 1
			for i >= 0 && k[i] != '/' {
				i--
			}
			dir, key := k[:i], k[i+1:]
			if dir == "" {
				dir = "/"
			}
			if kv := dc.Get(dir); kv.IsMap() && kv.Get(key) != nil {
				kv.Delete(key)
				removed++
				if len(kv.Entries) == 0 {
					dc.Delete(dir)
				}
			}
		}
	}
	if set+removed == 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), "Nothing changed.")
		return nil
	}
	if err := rewrite(path, doc.marshal()); err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Updated %s: %d set, %d removed.\n", path, set, removed)
	return nil
}
