package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"msw/internal/app"
	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
)

// ExitError carries a process exit code: 1 error, 2 changes or drift, 3 blocked by a safety rail.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// ExitCode maps an error to the documented exit codes.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	if errors.Is(err, engine.ErrBlocked) {
		return 3
	}
	return 1
}

// Execute runs one msw invocation against this machine and returns its exit code.
func Execute(ctx context.Context, args []string) int {
	return execute(ctx, app.System{}, args, os.Stdin, os.Stdout, os.Stderr)
}

func execute(ctx context.Context, sys app.System, args []string, in io.Reader, out, errw io.Writer) int {
	g := &globals{sys: sys}
	root := newRootCmd(g)
	root.SetArgs(args)
	root.SetIn(in)
	root.SetOut(out)
	root.SetErr(errw)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Err != nil {
		msg := err.Error()
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			msg = "interrupted"
		}
		fmt.Fprintln(errw, "Error: "+g.redact(msg))
	}
	return ExitCode(err)
}

type globals struct {
	f   app.Flags
	sys app.System
	// hooks are the latest secret and source wiring, kept to redact the final error.
	hooks *app.Hooks
}

// open loads the spec; with state it also reads pass and passage secrets, which plan, apply and their kin need.
func (g *globals) open(cmd *cobra.Command, withState bool, targets ...string) (*app.Session, error) {
	return g.openWith(cmd, withState, withState, targets...)
}

func (g *globals) openWith(cmd *cobra.Command, withState, resolveSecrets bool, targets ...string) (*app.Session, error) {
	s, err := app.Open(cmd.Context(), app.Options{
		Flags: g.f, System: g.sys, Targets: targets, WithState: withState, ResolveSecrets: resolveSecrets,
		In: cmd.InOrStdin(), Out: cmd.OutOrStdout(), Err: cmd.ErrOrStderr(),
	})
	if err != nil {
		return nil, err
	}
	g.hooks = s.Hooks
	return s, nil
}

// hooksFor wires secrets and remote sources from the user config, for commands without a spec.
func (g *globals) hooksFor(cmd *cobra.Command) (*app.Hooks, *config.Resolved, error) {
	h, r, err := app.HooksFor(g.f, cmd.ErrOrStderr())
	if err != nil {
		return nil, nil, err
	}
	g.hooks = h
	return h, r, nil
}

func (g *globals) facts(cmd *cobra.Command) facts.Facts { return g.sys.DetectFacts(cmd.Context()) }

// settings resolves msw's configuration with the spec's repo config and settings when a spec is found,
// and from the user config alone when there is none.
func (g *globals) settings(cmd *cobra.Command) (*config.Resolved, error) {
	if _, err := app.SpecRef(g.f, g.facts(cmd).Hostname); err != nil {
		return app.UserConfig(g.f)
	}
	s, err := g.open(cmd, false)
	if err != nil {
		return nil, err
	}
	s.Close()
	return s.Config, nil
}

func (g *globals) redact(s string) string {
	if g.hooks == nil {
		return s
	}
	return g.hooks.Redact(s)
}

func newRootCmd(g *globals) *cobra.Command {
	root := &cobra.Command{
		Use:   "msw",
		Short: "Declarative workstation configuration",
		Long: `msw reads YAML specs composed from layers and converges a workstation like Terraform: plan, apply, state, targeting.

Selectors: a module (packages, packages.brew), an address (services:keyd) or a glob ("dconf:/org/gnome/*").
Exit codes: 0 success, 1 error, 2 changes or drift, 3 blocked by a safety rail.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetGlobalNormalizationFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "exclude" {
			name = "skip"
		}
		return pflag.NormalizedName(name)
	})
	pf := root.PersistentFlags()
	pf.StringVarP(&g.f.Spec, "spec", "s", "", "spec path or URL (default: MSW_SPEC, specs.<hostname> in the user config, <repo>/<hostname>.yaml)")
	pf.StringVar(&g.f.State, "state", "", "state file (default: next to the spec)")
	pf.StringVar(&g.f.Config, "config", "", "user config file (default: MSW_CONFIG or ~/.config/msw/config.yaml)")
	pf.StringArrayVarP(&g.f.Skips, "skip", "x", nil, "skip a module, address or glob; repeatable, alias --exclude")
	pf.BoolVar(&g.f.NoDeps, "no-deps", false, "do not pull in dependencies of selected resources")
	pf.StringArrayVar(&g.f.Vars, "var", nil, "set a spec variable (k=v, repeatable)")
	pf.BoolVar(&g.f.Refresh, "refresh", false, "re-resolve branch refs of remote sources")
	pf.BoolVar(&g.f.Offline, "offline", false, "use cached remote snapshots only")
	pf.StringVar(&g.f.Identity, "identity", "", "age identity file for SOPS decryption")
	pf.BoolVar(&g.f.SkipSensitive, "skip-sensitive", false, "skip resources that cannot be decrypted")
	pf.BoolVar(&g.f.ShowSensitive, "show-sensitive", false, "reveal sensitive values in plans and diffs")
	pf.BoolVar(&g.f.Diff, "diff", false, "show file content diffs in plans, with sensitive values masked")
	pf.BoolVarP(&g.f.AutoApprove, "auto-approve", "y", false, "auto mode: no prompts (also MSW_AUTO=1)")
	pf.BoolVar(&g.f.DryRun, "dry-run", false, "log the commands that would change the system instead of running them")
	pf.BoolVar(&g.f.FailFast, "fail-fast", false, "stop at the first failure")
	pf.StringVar(&g.f.OnConflict, "on-conflict", "", "file conflicts in auto mode: fail, overwrite or keep")
	pf.BoolVar(&g.f.AllowCollateral, "allow-collateral", false, "allow removals that take other packages with them")
	pf.BoolVar(&g.f.AllowDowngrade, "allow-downgrade", false, "allow package downgrades to reach a pin")
	pf.BoolVar(&g.f.AllowRoot, "allow-root", false, "allow running as root (containers); user-scope modules are skipped")
	pf.BoolVarP(&g.f.Quiet, "quiet", "q", false, "only warnings and errors")
	pf.CountVarP(&g.f.Verbose, "verbose", "v", "more output (-v debug, -vv trace)")
	pf.StringVar(&g.f.OutputLevel, "output-level", "", "error, warn, info, debug or trace")
	pf.StringVar(&g.f.Output, "output", "", "text or json")
	pf.StringVar(&g.f.Color, "color", "", "auto, always or never")

	root.AddCommand(
		newInitCmd(g),
		newFactsCmd(g),
		newValidateCmd(g),
		newRenderCmd(g),
		newPlanCmd(g),
		newApplyCmd(g),
		newCheckCmd(g),
		newRefreshCmd(g),
		newUpdateCmd(g),
		newGraphCmd(g),
		newImportCmd(g),
		newRecordCmd(g),
		newBootstrapCmd(g),
		newStateCmd(g),
		newConfigCmd(g),
		newDecryptCmd(g),
		newSecretCmd(g),
		newCacheCmd(g),
		newFilesCmd(g),
		newSpecCmd(g),
		newFmtCmd(g),
		newDoctorCmd(g),
		newDestroyCmd(g),
		newGenerationsCmd(g),
		newRollbackCmd(g),
		newSchemaCmd(),
		newVersionCmd(),
	)
	return root
}
