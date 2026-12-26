package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"msw/internal/ui"
)

func newDestroyCmd(g *globals) *cobra.Command {
	var confirm string
	cmd := &cobra.Command{
		Use:   "destroy [selectors]",
		Short: "Remove or forget every resource in state (or those matching selectors), per the removal policy",
		Long:  "Plans as if the spec were empty, so every state resource matching the selectors is removed or forgotten per the removal policy. Interactive runs ask twice: yes/no, then the hostname (skipped when --confirm names it). Auto mode needs both -y and --confirm <hostname>.",
		Args:  selectorArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true, args...)
			if err != nil {
				return err
			}
			defer s.Close()
			s.ClearSpec()
			p, err := plan(cmd, s)
			if err != nil {
				return err
			}
			p.Header = append(p.Header, "mode: destroy (empty spec; removal policy applies)")
			if err := render(cmd, s, p); err != nil {
				return err
			}
			if n := len(p.Blocked()); n > 0 {
				return blocked(n)
			}
			pending := p.Pending()
			if len(pending) == 0 {
				fmt.Fprintln(resultOut(cmd, s), "Nothing to destroy.")
				return nil
			}
			host := s.Facts.Hostname
			if s.Prompt != nil {
				ok, err := confirmDestroy(s.Prompt, len(pending), host, confirm)
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintln(cmd.ErrOrStderr(), "Destroy cancelled.")
					return nil
				}
				if ok, err := confirmRisky(s, p, nil); err != nil || !ok {
					return err
				}
			} else {
				if !g.f.AutoApprove || confirm == "" {
					return fmt.Errorf("destroy in auto mode needs both -y and --confirm %s", host)
				}
				if confirm != host {
					return fmt.Errorf("--confirm %q does not match this machine's hostname %q", confirm, host)
				}
			}
			return applyPlan(cmd, s, p, nil, "Destroy")
		},
	}
	cmd.Flags().StringVar(&confirm, "confirm", "", "this machine's hostname; required with -y")
	return cmd
}

func confirmDestroy(pr *ui.Prompter, n int, host, confirm string) (bool, error) {
	if ok, err := pr.Confirm(fmt.Sprintf("Destroy %d resources on %s?", n, host), false); err != nil || !ok {
		return false, err
	}
	if confirm == host {
		return true, nil
	}
	typed, err := pr.Input(fmt.Sprintf("Type the hostname (%s) to confirm: ", host))
	if err != nil {
		return false, err
	}
	if typed != host {
		return false, errors.New("hostname does not match; nothing destroyed")
	}
	return true, nil
}
