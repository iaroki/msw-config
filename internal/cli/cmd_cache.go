package cli

import (
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/source"
)

func newCacheCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "cache", Short: "Manage cached remote source snapshots"}
	list := &cobra.Command{
		Use:   "list",
		Short: "Cached snapshots, their size and last use",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := app.UserConfig(g.f)
			if err != nil {
				return err
			}
			dir := app.CacheDir(r)
			entries, err := source.ListCache(dir)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if len(entries) == 0 {
				fmt.Fprintf(w, "No cached snapshots in %s.\n", dir)
				return nil
			}
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "SOURCE\tCOMMIT\tSIZE\tLAST USED")
			var total int64
			for _, e := range entries {
				commit := e.Commit
				if len(commit) > 12 {
					commit = commit[:12]
				}
				if commit == "" {
					commit = "(files)"
				}
				total += e.Size
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Key, commit, humanSize(e.Size), humanAge(time.Since(e.ModTime)))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(w, "%d snapshot(s), %s in %s\n", len(entries), humanSize(total), dir)
			return nil
		},
	}
	var olderThan time.Duration
	clean := &cobra.Command{
		Use:   "clean",
		Short: "Remove snapshots not used recently",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if olderThan < 0 {
				return fmt.Errorf("--older-than must not be negative")
			}
			r, err := app.UserConfig(g.f)
			if err != nil {
				return err
			}
			dir := app.CacheDir(r)
			removed, err := source.CleanCache(dir, olderThan)
			w := cmd.OutOrStdout()
			var total int64
			for _, e := range removed {
				total += e.Size
				label := e.Key
				if e.Commit != "" {
					label += "@" + e.Commit[:min(12, len(e.Commit))]
				}
				fmt.Fprintf(w, "removed %s (%s)\n", label, humanSize(e.Size))
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "Removed %d snapshot(s), freed %s.\n", len(removed), humanSize(total))
			return nil
		},
	}
	clean.Flags().DurationVar(&olderThan, "older-than", 720*time.Hour, "remove snapshots unused for this long (0 removes all)") // 30d
	cmd.AddCommand(list, clean)
	return cmd
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour: // 2d
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}
